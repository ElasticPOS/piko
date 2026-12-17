package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/andydunstall/piko/pkg/auth"
	"github.com/andydunstall/piko/pkg/log"
	"github.com/andydunstall/piko/pkg/websocket"
	"github.com/andydunstall/piko/server/config"
	"github.com/andydunstall/piko/server/upstream"
)

type fakeManager struct {
	handler func(endpointID string, group string, allowForward bool) (upstream.Upstream, bool)
	groups  func(endpointID string) []string
}

func (m *fakeManager) Groups(endpointID string) []string {
	return m.groups(endpointID)
}

func (m *fakeManager) Select(
	endpointID string,
	group string,
	allowForward bool,
) (upstream.Upstream, bool) {
	return m.handler(endpointID, group, allowForward)
}

func (m *fakeManager) AddConn(_ upstream.Upstream) {
}

func (m *fakeManager) RemoveConn(_ upstream.Upstream) {
}

type tcpUpstream struct {
	addr    string
	forward bool
}

func (u *tcpUpstream) Dial() (net.Conn, error) {
	return net.Dial("tcp", u.addr)
}

func (u *tcpUpstream) EndpointID() string {
	return "my-endpoint"
}

func (u *tcpUpstream) Group() string {
	return ""
}

func (u *tcpUpstream) Forward() bool {
	return u.forward
}

func echoListener(ln net.Listener) {
	conn, err := ln.Accept()
	if err != nil {
		panic("accept: " + err.Error())
	}

	buf := make([]byte, 512)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			panic("read: " + err.Error())
		}
		if _, err := conn.Write(buf[:n]); err != nil {
			panic("write: " + err.Error())
		}
	}
}

type fakeVerifier struct {
	handler func(token string) (*auth.Token, error)
}

func (v *fakeVerifier) Verify(token string) (*auth.Token, error) {
	return v.handler(token)
}

var _ auth.Verifier = &fakeVerifier{}

// TestServer_HTTP tests proxying HTTP traffic to upstreams.
func TestServer_HTTP(t *testing.T) {
	// Tests proxying a request to the upstream.
	t.Run("ok", func(t *testing.T) {
		// Add an upstream HTTP server.
		upstreamServer := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/foo/bar", r.URL.Path)
				assert.Equal(t, "a=b", r.URL.RawQuery)

				buf := new(strings.Builder)
				// nolint
				io.Copy(buf, r.Body)
				assert.Equal(t, "foo", buf.String())

				// nolint
				w.Write([]byte("bar"))
			},
		))
		defer upstreamServer.Close()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		s := NewServer(
			&fakeManager{
				handler: func(endpointID string, _ string, allowForward bool) (upstream.Upstream, bool) {
					assert.Equal(t, "my-endpoint", endpointID)
					assert.True(t, allowForward)
					return &tcpUpstream{
						addr: upstreamServer.Listener.Addr().String(),
					}, true
				},
			},
			config.Default().Proxy,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)
		go func() {
			require.NoError(t, s.Serve(ln))
		}()
		defer s.Shutdown(context.TODO())

		b := bytes.NewReader([]byte("foo"))
		url := fmt.Sprintf("http://%s/foo/bar?a=b", ln.Addr().String())
		req, _ := http.NewRequest(http.MethodGet, url, b)
		req.Header.Add("x-piko-endpoint", "my-endpoint")

		client := &http.Client{}
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		buf := new(strings.Builder)
		// nolint
		io.Copy(buf, resp.Body)
		assert.Equal(t, "bar", buf.String())
	})

	// Tests a request addressed to a group selects an upstream from that
	// group, and the group prefix is stripped before the request is proxied.
	t.Run("group", func(t *testing.T) {
		upstreamServer := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/foo/bar", r.URL.Path)
				assert.Equal(t, "a=b", r.URL.RawQuery)

				// nolint
				w.Write([]byte("bar"))
			},
		))
		defer upstreamServer.Close()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		s := NewServer(
			&fakeManager{
				handler: func(endpointID string, group string, _ bool) (upstream.Upstream, bool) {
					assert.Equal(t, "my-endpoint", endpointID)
					assert.Equal(t, "branch-1", group)
					return &tcpUpstream{
						addr: upstreamServer.Listener.Addr().String(),
					}, true
				},
			},
			config.Default().Proxy,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)
		go func() {
			require.NoError(t, s.Serve(ln))
		}()
		defer s.Shutdown(context.TODO())

		url := fmt.Sprintf("http://%s/_g/branch-1/foo/bar?a=b", ln.Addr().String())
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Add("x-piko-endpoint", "my-endpoint")

		client := &http.Client{}
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		buf := new(strings.Builder)
		// nolint
		io.Copy(buf, resp.Body)
		assert.Equal(t, "bar", buf.String())
	})

	// Tests a request forwarded to another node keeps the group prefix, as
	// that node selects the upstream itself.
	t.Run("group forward", func(t *testing.T) {
		remoteNode := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/_g/branch-1/foo/bar", r.URL.Path)
				assert.Equal(t, "true", r.Header.Get("x-piko-forward"))

				// nolint
				w.Write([]byte("bar"))
			},
		))
		defer remoteNode.Close()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		s := NewServer(
			&fakeManager{
				handler: func(_ string, group string, allowForward bool) (upstream.Upstream, bool) {
					assert.Equal(t, "branch-1", group)
					assert.True(t, allowForward)
					return &tcpUpstream{
						addr:    remoteNode.Listener.Addr().String(),
						forward: true,
					}, true
				},
			},
			config.Default().Proxy,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)
		go func() {
			require.NoError(t, s.Serve(ln))
		}()
		defer s.Shutdown(context.TODO())

		url := fmt.Sprintf("http://%s/_g/branch-1/foo/bar", ln.Addr().String())
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Add("x-piko-endpoint", "my-endpoint")

		client := &http.Client{}
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	// Tests a request times out when upstream doesn't respond.
	t.Run("timeout", func(t *testing.T) {
		blockCh := make(chan struct{})
		upstreamServer := httptest.NewServer(http.HandlerFunc(
			func(_ http.ResponseWriter, _ *http.Request) {
				<-blockCh
			},
		))
		defer upstreamServer.Close()
		defer close(blockCh)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		conf := config.Default().Proxy
		conf.Timeout = time.Millisecond
		s := NewServer(
			&fakeManager{
				handler: func(endpointID string, _ string, allowForward bool) (upstream.Upstream, bool) {
					assert.Equal(t, "my-endpoint", endpointID)
					assert.True(t, allowForward)
					return &tcpUpstream{
						addr: upstreamServer.Listener.Addr().String(),
					}, true
				},
			},
			conf,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)
		go func() {
			require.NoError(t, s.Serve(ln))
		}()
		defer s.Shutdown(context.TODO())

		url := fmt.Sprintf("http://%s/", ln.Addr().String())
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Add("x-piko-endpoint", "my-endpoint")

		client := &http.Client{}
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusGatewayTimeout, resp.StatusCode)

		m := errorMessage{}
		assert.NoError(t, json.NewDecoder(resp.Body).Decode(&m))
		assert.Equal(t, "upstream timeout", m.Error)
	})

	// Tests a request returns an error when the upstream is unreachable.
	t.Run("upstream unreachable", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		s := NewServer(
			&fakeManager{
				handler: func(endpointID string, _ string, allowForward bool) (upstream.Upstream, bool) {
					assert.Equal(t, "my-endpoint", endpointID)
					assert.True(t, allowForward)
					return &tcpUpstream{
						// Unreachable address.
						addr: "localhost:55555",
					}, true
				},
			},
			config.Default().Proxy,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)
		go func() {
			require.NoError(t, s.Serve(ln))
		}()
		defer s.Shutdown(context.TODO())

		url := fmt.Sprintf("http://%s/", ln.Addr().String())
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Add("x-piko-endpoint", "my-endpoint")

		client := &http.Client{}
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusBadGateway, resp.StatusCode)

		m := errorMessage{}
		assert.NoError(t, json.NewDecoder(resp.Body).Decode(&m))
		assert.Equal(t, "upstream unreachable", m.Error)
	})

	// Tests the server returns an error if there are no upstreams for the
	// requested endpoint.
	t.Run("no available upstreams", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		s := NewServer(
			&fakeManager{
				handler: func(endpointID string, _ string, allowForward bool) (upstream.Upstream, bool) {
					assert.Equal(t, "my-endpoint", endpointID)
					assert.True(t, allowForward)
					return nil, false
				},
			},
			config.Default().Proxy,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)
		go func() {
			require.NoError(t, s.Serve(ln))
		}()
		defer s.Shutdown(context.TODO())

		url := fmt.Sprintf("http://%s/", ln.Addr().String())
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Add("x-piko-endpoint", "my-endpoint")

		client := &http.Client{}
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusBadGateway, resp.StatusCode)

		m := errorMessage{}
		assert.NoError(t, json.NewDecoder(resp.Body).Decode(&m))
		assert.Equal(t, "no available upstreams", m.Error)
	})

	// Tests the server returns an error if the request is missing an endpoint
	// ID.
	t.Run("missing endpoint id", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		s := NewServer(
			nil,
			config.Default().Proxy,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)
		go func() {
			require.NoError(t, s.Serve(ln))
		}()
		defer s.Shutdown(context.TODO())

		url := fmt.Sprintf("http://%s/", ln.Addr().String())
		req, _ := http.NewRequest(http.MethodGet, url, nil)

		client := &http.Client{}
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

		m := errorMessage{}
		assert.NoError(t, json.NewDecoder(resp.Body).Decode(&m))
		assert.Equal(t, "missing endpoint id", m.Error)
	})
}

// TestServer_TCP tests proxying TCP traffic to upstreams.
func TestServer_TCP(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		echoLn, err := net.Listen("tcp", "127.0.0.1:0")
		assert.NoError(t, err)
		defer echoLn.Close()

		go echoListener(echoLn)

		server := NewServer(
			&fakeManager{
				handler: func(endpointID string, _ string, allowForward bool) (upstream.Upstream, bool) {
					assert.Equal(t, "my-endpoint", endpointID)
					assert.True(t, allowForward)
					return &tcpUpstream{
						addr: echoLn.Addr().String(),
					}, true
				},
			},
			config.Default().Proxy,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		assert.NoError(t, err)
		defer ln.Close()

		// nolint
		go server.Serve(ln)

		conn, err := websocket.Dial(
			context.TODO(),
			"ws://"+ln.Addr().String()+"/_piko/v1/tcp/my-endpoint",
		)
		assert.NoError(t, err)

		// Test writing bytes to the upstream and waiting for them to be
		// echoed back.

		buf := make([]byte, 512)
		for i := 0; i != 10; i++ {
			_, err = conn.Write([]byte("foo"))
			assert.NoError(t, err)

			n, err := conn.Read(buf)
			assert.NoError(t, err)
			assert.Equal(t, 3, n)
		}
	})

	// Tests a connection addressed to a group selects an upstream from that
	// group.
	t.Run("group", func(t *testing.T) {
		echoLn, err := net.Listen("tcp", "127.0.0.1:0")
		assert.NoError(t, err)
		defer echoLn.Close()

		go echoListener(echoLn)

		server := NewServer(
			&fakeManager{
				handler: func(endpointID string, group string, _ bool) (upstream.Upstream, bool) {
					assert.Equal(t, "my-endpoint", endpointID)
					assert.Equal(t, "branch-1", group)
					return &tcpUpstream{
						addr: echoLn.Addr().String(),
					}, true
				},
			},
			config.Default().Proxy,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		assert.NoError(t, err)
		defer ln.Close()

		// nolint
		go server.Serve(ln)

		conn, err := websocket.Dial(
			context.TODO(),
			"ws://"+ln.Addr().String()+"/_piko/v1/tcp/my-endpoint?group=branch-1",
		)
		assert.NoError(t, err)

		_, err = conn.Write([]byte("foo"))
		assert.NoError(t, err)

		buf := make([]byte, 512)
		n, err := conn.Read(buf)
		assert.NoError(t, err)
		assert.Equal(t, 3, n)
	})

	// Tests a connection addressed to an invalid group is rejected rather
	// than looked up.
	t.Run("invalid group", func(t *testing.T) {
		server := NewServer(
			&fakeManager{
				handler: func(string, string, bool) (upstream.Upstream, bool) {
					t.Fatal("unexpected select")
					return nil, false
				},
			},
			config.Default().Proxy,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		assert.NoError(t, err)
		defer ln.Close()

		// nolint
		go server.Serve(ln)

		_, err = websocket.Dial(
			context.TODO(),
			"ws://"+ln.Addr().String()+"/_piko/v1/tcp/my-endpoint?group=branch%201",
		)
		assert.ErrorContains(t, err, "400: invalid group")
	})

	// Tests a connection forwarded to another node keeps the group, as that
	// node selects the upstream itself.
	t.Run("group forward", func(t *testing.T) {
		// The remote node doesn't upgrade the connection, so the request it
		// received is inspected here rather than in the handler.
		forwardedCh := make(chan string, 1)
		remoteNode := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "true", r.Header.Get("x-piko-forward"))
				forwardedCh <- r.URL.String()

				w.WriteHeader(http.StatusOK)
			},
		))
		defer remoteNode.Close()

		server := NewServer(
			&fakeManager{
				handler: func(_ string, group string, allowForward bool) (upstream.Upstream, bool) {
					assert.Equal(t, "branch-1", group)
					assert.True(t, allowForward)
					return &tcpUpstream{
						addr:    remoteNode.Listener.Addr().String(),
						forward: true,
					}, true
				},
			},
			config.Default().Proxy,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		assert.NoError(t, err)
		defer ln.Close()

		// nolint
		go server.Serve(ln)

		// nolint
		websocket.Dial(
			context.TODO(),
			"ws://"+ln.Addr().String()+"/_piko/v1/tcp/my-endpoint?group=branch-1",
		)

		select {
		case url := <-forwardedCh:
			assert.Equal(t, "/_piko/v1/tcp/my-endpoint?group=branch-1", url)
		case <-time.After(time.Second * 5):
			t.Fatal("connection not forwarded")
		}
	})

	t.Run("upstream unreachable", func(t *testing.T) {
		server := NewServer(
			&fakeManager{
				handler: func(endpointID string, _ string, allowForward bool) (upstream.Upstream, bool) {
					assert.Equal(t, "my-endpoint", endpointID)
					assert.True(t, allowForward)
					return &tcpUpstream{
						// Unreachable address.
						addr: "localhost:55555",
					}, true
				},
			},
			config.Default().Proxy,
			nil,
			nil,
			nil,
			log.NewNopLogger(),
		)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		assert.NoError(t, err)
		defer ln.Close()

		// nolint
		go server.Serve(ln)

		_, err = websocket.Dial(
			context.TODO(),
			"ws://"+ln.Addr().String()+"/_piko/v1/tcp/my-endpoint",
		)
		assert.ErrorContains(t, err, "502: upstream unreachable")
	})
}

func TestServer_Authentication(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		// Add an upstream HTTP server.
		upstreamServer := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/foo/bar", r.URL.Path)
				assert.Equal(t, "a=b", r.URL.RawQuery)

				buf := new(strings.Builder)
				// nolint
				io.Copy(buf, r.Body)
				assert.Equal(t, "foo", buf.String())

				// nolint
				w.Write([]byte("bar"))
			},
		))
		defer upstreamServer.Close()

		verifier := auth.NewMultiTenantVerifier(&fakeVerifier{
			handler: func(token string) (*auth.Token, error) {
				assert.Equal(t, "123", token)
				return &auth.Token{
					Expiry:    time.Now().Add(time.Hour),
					Endpoints: []string{"my-endpoint"},
				}, nil
			},
		}, nil)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		s := NewServer(
			&fakeManager{
				handler: func(endpointID string, _ string, allowForward bool) (upstream.Upstream, bool) {
					assert.Equal(t, "my-endpoint", endpointID)
					assert.True(t, allowForward)
					return &tcpUpstream{
						addr: upstreamServer.Listener.Addr().String(),
					}, true
				},
			},
			config.Default().Proxy,
			nil,
			verifier,
			nil,
			log.NewNopLogger(),
		)
		go func() {
			require.NoError(t, s.Serve(ln))
		}()
		defer s.Shutdown(context.TODO())

		b := bytes.NewReader([]byte("foo"))
		url := fmt.Sprintf("http://%s/foo/bar?a=b", ln.Addr().String())
		req, _ := http.NewRequest(http.MethodGet, url, b)
		req.Header.Add("x-piko-endpoint", "my-endpoint")
		req.Header.Add("Authorization", "Bearer 123")

		client := &http.Client{}
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		buf := new(strings.Builder)
		// nolint
		io.Copy(buf, resp.Body)
		assert.Equal(t, "bar", buf.String())
	})

	t.Run("endpoint not permitted", func(t *testing.T) {
		verifier := auth.NewMultiTenantVerifier(&fakeVerifier{
			handler: func(token string) (*auth.Token, error) {
				assert.Equal(t, "123", token)
				return &auth.Token{
					Expiry:    time.Now().Add(time.Hour),
					Endpoints: []string{"my-endpoint"},
				}, nil
			},
		}, nil)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		s := NewServer(
			nil,
			config.Default().Proxy,
			nil,
			verifier,
			nil,
			log.NewNopLogger(),
		)
		go func() {
			require.NoError(t, s.Serve(ln))
		}()
		defer s.Shutdown(context.TODO())

		url := fmt.Sprintf("http://%s/foo", ln.Addr().String())
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		// Add an unauthorized endpoint ID.
		req.Header.Add("x-piko-endpoint", "unauthorized-endpoint")
		req.Header.Add("Authorization", "Bearer 123")

		client := &http.Client{}
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})

	// Tests authenticating with a token that doesn't contain any endpoints
	// (meaning the client can access ALL endpoints).
	t.Run("token missing endpoints", func(t *testing.T) {
		// Add an upstream HTTP server.
		upstreamServer := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/foo/bar", r.URL.Path)
				assert.Equal(t, "a=b", r.URL.RawQuery)

				buf := new(strings.Builder)
				// nolint
				io.Copy(buf, r.Body)
				assert.Equal(t, "foo", buf.String())

				// nolint
				w.Write([]byte("bar"))
			},
		))
		defer upstreamServer.Close()

		verifier := auth.NewMultiTenantVerifier(&fakeVerifier{
			handler: func(token string) (*auth.Token, error) {
				assert.Equal(t, "123", token)
				return &auth.Token{
					Expiry: time.Now().Add(time.Hour),
				}, nil
			},
		}, nil)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		s := NewServer(
			&fakeManager{
				handler: func(endpointID string, _ string, allowForward bool) (upstream.Upstream, bool) {
					assert.Equal(t, "my-endpoint", endpointID)
					assert.True(t, allowForward)
					return &tcpUpstream{
						addr: upstreamServer.Listener.Addr().String(),
					}, true
				},
			},
			config.Default().Proxy,
			nil,
			verifier,
			nil,
			log.NewNopLogger(),
		)
		go func() {
			require.NoError(t, s.Serve(ln))
		}()
		defer s.Shutdown(context.TODO())

		b := bytes.NewReader([]byte("foo"))
		url := fmt.Sprintf("http://%s/foo/bar?a=b", ln.Addr().String())
		req, _ := http.NewRequest(http.MethodGet, url, b)
		req.Header.Add("x-piko-endpoint", "my-endpoint")
		req.Header.Add("Authorization", "Bearer 123")

		client := &http.Client{}
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		buf := new(strings.Builder)
		// nolint
		io.Copy(buf, resp.Body)
		assert.Equal(t, "bar", buf.String())
	})

	t.Run("unauthenticated", func(t *testing.T) {
		verifier := auth.NewMultiTenantVerifier(&fakeVerifier{
			handler: func(token string) (*auth.Token, error) {
				assert.Equal(t, "123", token)
				return nil, auth.ErrInvalidToken
			},
		}, nil)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		s := NewServer(
			nil,
			config.Default().Proxy,
			nil,
			verifier,
			nil,
			log.NewNopLogger(),
		)
		go func() {
			require.NoError(t, s.Serve(ln))
		}()
		defer s.Shutdown(context.TODO())

		url := fmt.Sprintf("http://%s/foo/bar", ln.Addr().String())
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Add("x-piko-endpoint", "my-endpoint")

		client := &http.Client{}
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})
}

func TestEndpointIDFromRequest(t *testing.T) {
	t.Run("host header", func(t *testing.T) {
		endpointID := EndpointIDFromRequest(&http.Request{
			Host: "my-endpoint.piko.com:9000",
		})
		assert.Equal(t, "my-endpoint", endpointID)
	})

	t.Run("x-piko-endpoint header", func(t *testing.T) {
		header := make(http.Header)
		header.Add("x-piko-endpoint", "my-endpoint")
		endpointID := EndpointIDFromRequest(&http.Request{
			// Even though the host header is provided, 'x-piko-endpoint'
			// takes precedence.
			Host:   "another-endpoint.piko.com:9000",
			Header: header,
		})
		assert.Equal(t, "my-endpoint", endpointID)
	})

	// No upstream can listen on an endpoint ID containing '/', so the header
	// is ignored in favour of the host.
	t.Run("x-piko-endpoint header with separator", func(t *testing.T) {
		header := make(http.Header)
		header.Add("x-piko-endpoint", "my-endpoint/branch-1")
		endpointID := EndpointIDFromRequest(&http.Request{
			Host:   "another-endpoint.piko.com:9000",
			Header: header,
		})
		assert.Equal(t, "another-endpoint", endpointID)

		endpointID = EndpointIDFromRequest(&http.Request{
			Host:   "localhost:9000",
			Header: header,
		})
		assert.Equal(t, "", endpointID)
	})

	t.Run("ip address", func(t *testing.T) {
		endpointID := EndpointIDFromRequest(&http.Request{
			Host: "127.0.0.1:9000",
		})
		assert.Equal(t, "", endpointID)
	})

	t.Run("no separator", func(t *testing.T) {
		endpointID := EndpointIDFromRequest(&http.Request{
			Host: "localhost:9000",
		})
		assert.Equal(t, "", endpointID)
	})

	t.Run("empty host", func(t *testing.T) {
		endpointID := EndpointIDFromRequest(&http.Request{
			Host: "",
		})
		assert.Equal(t, "", endpointID)
	})
}

// serveTestProxy starts a proxy server for the manager and returns its
// address.
func serveTestProxy(t *testing.T, m upstream.Manager) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	s := NewServer(m, config.Default().Proxy, nil, nil, nil, log.NewNopLogger())
	go func() {
		_ = s.Serve(ln)
	}()
	t.Cleanup(func() { _ = s.Shutdown(context.TODO()) })

	return ln.Addr().String()
}

// getWithCookie sends a GET for the path on my-endpoint, with the cookie
// header if given, and returns the status and body.
func getWithCookie(t *testing.T, addr string, path string, cookie string) (int, string) {
	t.Helper()

	req, err := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
	require.NoError(t, err)
	req.Header.Add("x-piko-endpoint", "my-endpoint")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// TestServer_HTTPGroupCookie tests the group cookie routes a request whose
// path addresses no group, which is how a web app served by its upstreams
// stays on one group.
func TestServer_HTTPGroupCookie(t *testing.T) {
	newUpstreams := func(t *testing.T) map[string]*httptest.Server {
		upstreams := map[string]*httptest.Server{}
		for _, group := range []string{"", "branch-1", "branch-2"} {
			name := group
			if name == "" {
				name = "any"
			}
			upstreams[group] = httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					// A preferred group is never added to the path.
					assert.Equal(t, "/panel/", r.URL.Path)
					// nolint
					w.Write([]byte(name))
				},
			))
			t.Cleanup(upstreams[group].Close)
		}
		return upstreams
	}

	// selecting returns a manager with an upstream in each of the given
	// groups, recording the groups asked for.
	selecting := func(
		upstreams map[string]*httptest.Server,
		asked *[]string,
		connected ...string,
	) *fakeManager {
		return &fakeManager{
			handler: func(endpointID string, group string, _ bool) (upstream.Upstream, bool) {
				assert.Equal(t, "my-endpoint", endpointID)
				*asked = append(*asked, group)
				if group != "" && !containsString(connected, group) {
					return nil, false
				}
				return &tcpUpstream{addr: upstreams[group].Listener.Addr().String()}, true
			},
		}
	}

	t.Run("routes to the preferred group", func(t *testing.T) {
		var asked []string
		addr := serveTestProxy(t, selecting(newUpstreams(t), &asked, "branch-1", "branch-2"))

		status, body := getWithCookie(t, addr, "/panel/", "piko_group=branch-2")
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, "branch-2", body)
		assert.Equal(t, []string{"branch-2"}, asked)
	})

	// A cookie left for a group that has gone, such as a branch whose till
	// moved, must never stop the page loading.
	t.Run("falls back to any upstream when the group has none", func(t *testing.T) {
		var asked []string
		addr := serveTestProxy(t, selecting(newUpstreams(t), &asked, "branch-1"))

		status, body := getWithCookie(t, addr, "/panel/", "piko_group=branch-gone")
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, "any", body)
		assert.Equal(t, []string{"branch-gone", ""}, asked)
	})

	t.Run("without a cookie any upstream serves", func(t *testing.T) {
		var asked []string
		addr := serveTestProxy(t, selecting(newUpstreams(t), &asked, "branch-1"))

		status, body := getWithCookie(t, addr, "/panel/", "")
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, "any", body)
		assert.Equal(t, []string{""}, asked)
	})

	t.Run("an invalid cookie is ignored", func(t *testing.T) {
		var asked []string
		addr := serveTestProxy(t, selecting(newUpstreams(t), &asked, "branch-1"))

		status, body := getWithCookie(t, addr, "/panel/", "piko_group=branch%2F1")
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, "any", body)
		assert.Equal(t, []string{""}, asked)
	})

	// The path is explicit, so a request addressing a group is never served
	// by another one, whatever its cookie says.
	t.Run("the path prefix wins over the cookie", func(t *testing.T) {
		var asked []string
		addr := serveTestProxy(t, selecting(newUpstreams(t), &asked, "branch-1", "branch-2"))

		status, body := getWithCookie(t, addr, "/_g/branch-1/panel/", "piko_group=branch-2")
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, "branch-1", body)
		assert.Equal(t, []string{"branch-1"}, asked)
	})
}

// TestServer_ListGroups tests GET /_g/ lists the endpoint's connected
// groups, rather than being proxied to an upstream.
func TestServer_ListGroups(t *testing.T) {
	t.Run("lists the groups", func(t *testing.T) {
		addr := serveTestProxy(t, &fakeManager{
			handler: func(string, string, bool) (upstream.Upstream, bool) {
				t.Error("listing the groups was proxied to an upstream")
				return nil, false
			},
			groups: func(endpointID string) []string {
				assert.Equal(t, "my-endpoint", endpointID)
				return []string{"branch-1", "branch-2"}
			},
		})

		req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/_g/", nil)
		require.NoError(t, err)
		req.Header.Add("x-piko-endpoint", "my-endpoint")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
		var body listGroupsResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		assert.Equal(t, []string{"branch-1", "branch-2"}, body.Groups)
	})

	// A client tells an endpoint without groups from one with several by the
	// list, so it is an empty list, not null.
	t.Run("an endpoint without groups lists none", func(t *testing.T) {
		addr := serveTestProxy(t, &fakeManager{
			groups: func(string) []string { return []string{} },
		})

		status, body := getWithCookie(t, addr, "/_g/", "")
		assert.Equal(t, http.StatusOK, status)
		assert.JSONEq(t, `{"groups":[]}`, body)
	})
}

func containsString(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// Tests a client whose token doesn't permit the endpoint can't list its
// groups, as the groups are read only once the endpoint is authorized.
func TestServer_ListGroupsNotPermitted(t *testing.T) {
	verifier := auth.NewMultiTenantVerifier(&fakeVerifier{
		handler: func(string) (*auth.Token, error) {
			return &auth.Token{
				Expiry:    time.Now().Add(time.Hour),
				Endpoints: []string{"other-endpoint"},
			}, nil
		},
	}, nil)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := NewServer(
		&fakeManager{
			groups: func(string) []string {
				t.Error("listed the groups of an endpoint the token doesn't permit")
				return nil
			},
		},
		config.Default().Proxy,
		nil,
		verifier,
		nil,
		log.NewNopLogger(),
	)
	go func() {
		_ = s.Serve(ln)
	}()
	defer s.Shutdown(context.TODO())

	req, err := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/_g/", nil)
	require.NoError(t, err)
	req.Header.Add("x-piko-endpoint", "my-endpoint")
	req.Header.Add("Authorization", "Bearer 123")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}
