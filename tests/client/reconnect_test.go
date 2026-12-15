//go:build system

package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/andydunstall/piko/client"
	"github.com/andydunstall/piko/pikotest/cluster"
)

// TestUpstream_ReconnectWhenServerShutsDown tests that a listener reconnects
// when the node it's connected to shuts down, as happens to every node during
// a deploy, rather than treating the server closing the session as the
// listener being closed.
func TestUpstream_ReconnectWhenServerShutsDown(t *testing.T) {
	node1 := cluster.NewNode()
	node1.Start()
	defer node1.Stop()

	node2 := cluster.NewNode()
	node2.Start()
	defer node2.Stop()

	// The upstream connects through a switchable relay, standing in for the
	// load balancer in front of a cluster: once node1 is gone, reconnects
	// reach node2.
	relay := newRelay(t, node1.UpstreamAddr())

	upstream := client.Upstream{
		URL: &url.URL{
			Scheme: "http",
			Host:   relay.Addr(),
		},
		MinReconnectBackoff: 10 * time.Millisecond,
		MaxReconnectBackoff: 100 * time.Millisecond,
	}
	ln, err := upstream.Listen(context.Background(), "my-endpoint")
	require.NoError(t, err)

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- http.Serve(ln, http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "ok")
			},
		))
	}()

	assert.Eventually(t, func() bool {
		return get(node1.ProxyAddr()) == http.StatusOK
	}, 5*time.Second, 10*time.Millisecond)

	relay.SetTarget(node2.UpstreamAddr())
	node1.Stop()

	assert.Eventually(t, func() bool {
		return get(node2.ProxyAddr()) == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond, "upstream didn't reconnect")

	select {
	case err := <-serveErr:
		t.Fatalf("listener stopped instead of reconnecting: %s", err)
	default:
	}

	// Closing the listener still stops it for good.
	require.NoError(t, ln.Close())
	select {
	case err := <-serveErr:
		assert.True(t, errors.Is(err, client.ErrClosed), err)
	case <-time.After(5 * time.Second):
		t.Fatal("listener didn't close")
	}
}

func get(proxyAddr string) int {
	req, _ := http.NewRequest(http.MethodGet, "http://"+proxyAddr, nil)
	req.Header.Add("x-piko-endpoint", "my-endpoint")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// relay forwards each TCP connection to its current target.
type relay struct {
	ln     net.Listener
	target atomic.Value
}

func newRelay(t *testing.T, target string) *relay {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	r := &relay{ln: ln}
	r.target.Store(target)
	t.Cleanup(func() { ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go r.forward(conn)
		}
	}()
	return r
}

func (r *relay) Addr() string {
	return r.ln.Addr().String()
}

func (r *relay) SetTarget(target string) {
	r.target.Store(target)
}

func (r *relay) forward(conn net.Conn) {
	defer conn.Close()
	upstream, err := net.Dial("tcp", r.target.Load().(string))
	if err != nil {
		return
	}
	defer upstream.Close()
	go func() {
		_, _ = io.Copy(upstream, conn)
		upstream.Close()
	}()
	_, _ = io.Copy(conn, upstream)
}
