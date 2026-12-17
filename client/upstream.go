package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/andydunstall/yamux"
	"go.uber.org/zap"

	"github.com/andydunstall/piko/pkg/backoff"
	"github.com/andydunstall/piko/pkg/group"
	"github.com/andydunstall/piko/pkg/websocket"
	"github.com/andydunstall/piko/pkg/yamuxconn"
)

const defaultMaxWindowSize = 256 * 1024

var (
	ErrClosed = errors.New("closed")
)

// Upstream manages listening on upstream endpoints.
//
// The client establishes an outbound-only connection to the Piko server for
// each listener. Connections to the listener are then multiplexed via this
// outbound-connection. This means the client can treat incoming connections
// as normal connections using [net.Listener], without exposing a port.
//
// Listens recover from any transient networking issues by reconnecting to
// the Piko server.
type Upstream struct {
	// URL is the URL of the Piko server to connect to.
	//
	// This must be the URL of the 'upstream' port.
	// Defaults to 'http://localhost:8001'.
	URL *url.URL

	// Token configures the API key token to authenticate the listener with the
	// Piko server.
	//
	// Defaults to no authentication.
	Token string

	// TenantID configures the tenant to authenticate the listener with the
	// Piko server.
	//
	// Defaults to no tenant (optional).
	//
	// Experimental.
	TenantID string

	// Name identifies this client to the Piko server, such as the hostname of
	// the machine it runs on.
	//
	// Multiple clients may listen on the same endpoint, so the name is used
	// to tell them apart when inspecting the endpoint's upstreams. It has no
	// effect on routing.
	//
	// The server truncates long names and strips control characters.
	//
	// Defaults to no name (optional).
	Name string

	// Group identifies a set of clients within an endpoint, such as the branch
	// the machine sits in.
	//
	// Requests addressed to the group are load balanced among its clients
	// alone, whereas requests addressed to the endpoint are load balanced
	// among all of its clients, grouped or not.
	//
	// Limited to the unreserved URL characters (RFC 3986), as the group is
	// part of the route. Listening fails otherwise.
	//
	// Defaults to no group (optional).
	Group string

	// TLSConfig specifies the TLS configuration to use with the Piko server.
	//
	// If nil, the default configuration is used.
	TLSConfig *tls.Config

	// ProxyURL is the URL to proxy the request from the client to the Piko
	// server (optional).
	ProxyURL *url.URL

	// MinReconnectBackoff is the minimum backoff when reconnecting.
	//
	// Defaults to 100ms.
	MinReconnectBackoff time.Duration

	// MaxReconnectBackoff is the maximum backoff when reconnecting.
	//
	// Defaults to 15s.
	MaxReconnectBackoff time.Duration

	// MaxWindowSize is the maximum receive window size in bytes.
	//
	// This is used for flow control to limit how much unread data can be
	// in-flight on a stream. Increasing this value can increase the
	// throughput from the server to the client.
	//
	// Must be >=256KiB. Defaults to 256KiB.
	MaxWindowSize uint32

	// Compression enables per-message compression of the connection to the
	// Piko server, if the server supports it.
	//
	// This trades CPU for bandwidth, so helps most on slow links carrying
	// compressible responses.
	//
	// Defaults to false.
	Compression bool

	// Logger is an optional logger to log connection state changes.
	Logger Logger

	// OnConnectionChange is an optional callback, called with true each time
	// a listener connects to the Piko server and with false as soon as it
	// loses that connection.
	//
	// A listener reconnects by itself when the connection is lost, such as
	// when the network drops or the node it's connected to shuts down, so a
	// listener may report false and then true again without ever returning
	// an error. Use this to report whether the endpoint is reachable, rather
	// than whether the listener is still running.
	//
	// Isn't called when the listener is closed with Close or Shutdown.
	//
	// It's called from the goroutine accepting connections, so it must not
	// block.
	OnConnectionChange func(connected bool)
}

// Listen listens for connections on the given endpoint.
func (u *Upstream) Listen(ctx context.Context, endpointID string) (Listener, error) {
	if err := group.Validate(u.Group); err != nil {
		return nil, err
	}

	ln := newListener(endpointID, u, u.logger())
	if err := ln.connect(ctx); err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	return ln, nil
}

// ListenAndForward listens for connections on the given endpoint and
// forwards them to the upstream address.
//
// This synchronously connects to the Piko server and listens on the endpoint,
// then starts a background 'forwarder'. The forwarder is returned and will
// run in the background until either the context is canclled or the returned
// forwarder is closed.
func (u *Upstream) ListenAndForward(
	ctx context.Context, endpointID string, addr string,
) (*Forwarder, error) {
	if err := group.Validate(u.Group); err != nil {
		return nil, err
	}

	ln := newListener(endpointID, u, u.logger())
	if err := ln.connect(ctx); err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	return newForwarder(ctx, ln, addr, u.logger()), nil
}

func (u *Upstream) connect(ctx context.Context, endpointID string) (*yamux.Session, error) {
	minReconnectBackoff := u.MinReconnectBackoff
	if minReconnectBackoff == 0 {
		minReconnectBackoff = time.Millisecond * 100
	}
	maxReconnectBackoff := u.MaxReconnectBackoff
	if maxReconnectBackoff == 0 {
		maxReconnectBackoff = time.Second * 15
	}

	backoff := backoff.New(0, minReconnectBackoff, maxReconnectBackoff)
	for {
		url := u.listenURL(endpointID)

		u.logger().Debug(
			"connecting",
			zap.String("endpoint-id", endpointID),
			zap.String("url", url),
		)

		conn, err := websocket.Dial(
			ctx,
			url,
			websocket.WithToken(u.Token),
			websocket.WithTenantID(u.TenantID),
			websocket.WithTLSConfig(u.TLSConfig),
			websocket.WithProxyURL(u.ProxyURL),
			websocket.WithCompression(u.Compression),
		)
		if err == nil {
			u.logger().Debug(
				"connected",
				zap.String("endpoint-id", endpointID),
				zap.String("url", url),
			)

			maxWindowSize := u.MaxWindowSize
			if maxWindowSize == 0 {
				maxWindowSize = defaultMaxWindowSize
			}
			muxConfig := yamux.DefaultConfig()
			muxConfig.Logger = nil
			muxConfig.LogOutput = &yamuxLogWriter{logger: u.logger()}
			muxConfig.MaxStreamWindowSize = maxWindowSize
			sess, err := yamux.Client(yamuxconn.New(conn), muxConfig)
			if err != nil {
				// Will not happen.
				panic("yamux client: " + err.Error())
			}
			return sess, nil
		}

		if ctx.Err() != nil {
			// If cancelled return without logging or retrying.
			return nil, ctx.Err()
		}

		var retryableError *websocket.RetryableError
		if !errors.As(err, &retryableError) {
			u.logger().Error(
				"connect failed; non-retryable",
				zap.String("endpoint-id", endpointID),
				zap.String("url", url),
				zap.Error(err),
			)
			return nil, err
		}

		backoff, _ := backoff.Backoff()
		u.logger().Warn(
			"connect failed; retrying",
			zap.String("endpoint-id", endpointID),
			zap.String("url", url),
			zap.String("backoff", backoff.String()),
			zap.Error(err),
		)

		select {
		case <-time.After(backoff):
			continue
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (u *Upstream) listenURL(endpointID string) string {
	var listenURL url.URL
	if u.URL == nil {
		listenURL = url.URL{
			Scheme: "http",
			Host:   "localhost:8001",
		}
	} else {
		listenURL = *u.URL
	}

	// Add the listen path to the URL.
	listenURL.Path += "/piko/v1/upstream/" + endpointID

	if u.Name != "" || u.Group != "" {
		query := listenURL.Query()
		if u.Name != "" {
			query.Set("name", u.Name)
		}
		if u.Group != "" {
			query.Set("group", u.Group)
		}
		listenURL.RawQuery = query.Encode()
	}

	// Set the scheme to WebSocket.
	if listenURL.Scheme == "http" {
		listenURL.Scheme = "ws"
	}
	if listenURL.Scheme == "https" {
		listenURL.Scheme = "wss"
	}

	return listenURL.String()
}

func (u *Upstream) logger() Logger {
	if u.Logger == nil {
		return zap.NewNop()
	}
	return u.Logger
}
