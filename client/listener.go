package client

import (
	"context"
	"fmt"
	"net"
	"sync"

	"github.com/andydunstall/yamux"
	"go.uber.org/zap"
)

type pikoAddr struct {
	endpointID string
}

func (a *pikoAddr) Network() string {
	return "tcp"
}

func (a *pikoAddr) String() string {
	return a.endpointID
}

// Listener is a [net.Listener] that accepts incoming connections for
// Piko endpoints.
//
// The listener establishes an outbound connection to the Piko server.
// Connections to the listener are then multiplexed via this outbound
// connection.
//
// Calling Close stops accepting new connections, without closing the
// underlying outbound connection, meaning established multiplexed connections
// are kept open. You can close the underlying connection with Shutdown.
type Listener interface {
	net.Listener

	// Shutdown closes the underlying connection to the Piko server.
	Shutdown() error

	// EndpointID returns the ID of the endpoint this is listening for
	// connections on.
	EndpointID() string
}

type listener struct {
	endpointID string

	upstream *Upstream

	// sess contains the connected yamux session to the Piko server.
	//
	// This is used to accept incoming multiplexed connections. It's replaced
	// on reconnect while Close or Shutdown may run from another goroutine, so
	// it's guarded by mu.
	sess *yamux.Session
	mu   sync.Mutex

	// closeCtx closes the listener on listener.Close()
	closeCtx    context.Context
	closeCancel context.CancelFunc

	logger Logger
}

func newListener(endpointID string, upstream *Upstream, logger Logger) *listener {
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &listener{
		endpointID:  endpointID,
		upstream:    upstream,
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
		logger:      logger,
	}
}

func (l *listener) Accept() (net.Conn, error) {
	return l.AcceptWithContext(context.Background())
}

func (l *listener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	for {
		conn, err := l.session().AcceptStreamWithContext(ctx)
		if err == nil {
			return conn, nil
		}

		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// Whether the listener was closed is decided by the listener itself,
		// not by the error, as the error doesn't say which end closed the
		// session. When the server closes it, such as when the node shuts
		// down during a deploy, the websocket reports net.ErrClosed and yamux
		// reports that as the shutdown cause, the same error a local Close
		// gives. Treating that as closed would stop the listener for good
		// instead of reconnecting to another node.
		if l.closeCtx.Err() != nil {
			return nil, ErrClosed
		}

		l.logger.Warn("disconnected; reconnecting", zap.Error(err))
		l.onConnectionChange(false)

		if err := l.connect(l.closeCtx); err != nil {
			if l.closeCtx.Err() != nil {
				// Closed while reconnecting.
				return nil, ErrClosed
			}
			return nil, fmt.Errorf("connect: %w", err)
		}
	}
}

func (l *listener) Addr() net.Addr {
	return &pikoAddr{endpointID: l.endpointID}
}

func (l *listener) Close() error {
	// Cancel to stop reconnect attempts. This must come before the session
	// is closed, so Accept sees the listener as closed when it wakes.
	l.closeCancel()
	if sess := l.session(); sess != nil {
		// Stop accepting connections. This notifies the server that this
		// upstream is no longer accepting connections.
		return sess.GoAway()
	}
	return nil
}

func (l *listener) Shutdown() error {
	// Cancel to stop reconnect attempts. This must come before the session
	// is closed, so Accept sees the listener as closed when it wakes.
	l.closeCancel()
	if sess := l.session(); sess != nil {
		// Close the underlying connection.
		return sess.Close()
	}
	return nil
}

func (l *listener) EndpointID() string {
	return l.endpointID
}

// connect to Piko for the listener endpoint.
//
// The endpoint ID and token are included in the initial request.
func (l *listener) connect(ctx context.Context) error {
	sess, err := l.upstream.connect(ctx, l.endpointID)
	if err != nil {
		return err
	}
	if err := l.setSession(sess); err != nil {
		return err
	}
	// Reported once the session is in place, and outside the lock, so the
	// callback can't block Close or Shutdown.
	l.onConnectionChange(true)
	return nil
}

func (l *listener) setSession(sess *yamux.Session) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	// If the listener was closed while connecting, Close or Shutdown only saw
	// the previous session, so nothing would close this one.
	if l.closeCtx.Err() != nil {
		_ = sess.Close()
		return ErrClosed
	}

	// Close the previous session before replacing it. On reconnect the old
	// session's underlying connection would otherwise be abandoned, leaking its
	// websocket plus yamux recv/send goroutines until GC (if ever).
	if l.sess != nil {
		_ = l.sess.Close()
	}
	l.sess = sess
	return nil
}

func (l *listener) onConnectionChange(connected bool) {
	if l.upstream.OnConnectionChange != nil {
		l.upstream.OnConnectionChange(connected)
	}
}

func (l *listener) session() *yamux.Session {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sess
}

var _ Listener = &listener{}
