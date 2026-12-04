// SPDX-License-Identifier: MIT

package iso

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-cotp"
	mms "github.com/otfabric/go-mms"
)

// defaultHandshakeTimeout bounds TLS+COTP handshakes of accepted
// connections when WithHandshakeTimeout is not set.
const defaultHandshakeTimeout = 10 * time.Second

// maxPendingHandshakes limits the connections in their TLS and COTP
// handshakes; maxPendingPerPeer those of one peer IP address. A
// connection beyond either is closed when it is accepted. Handshaken
// connections waiting for Accept do not count: maxAdmitted limits them,
// and one beyond it is closed after its handshake.
const (
	maxPendingHandshakes = 64
	maxPendingPerPeer    = 8
	maxAdmitted          = 64
)

// ListenerStats counts the connections of a [Listener]. Since v1.15.0.
type ListenerStats struct {
	// Handshaking is the number of connections in their TLS and COTP
	// handshakes now, at most 64 (8 per peer IP address).
	Handshaking int
	// Admitted is the number of handshaken connections waiting for
	// Accept now, at most 64.
	Admitted int
	// RefusedCapacity counts connections closed when they were accepted
	// because 64 connections were handshaking.
	RefusedCapacity uint64
	// RefusedPeer counts connections closed when they were accepted
	// because 8 connections from the same IP address were handshaking.
	RefusedPeer uint64
	// RefusedAdmitted counts handshaken connections closed because 64
	// connections were waiting for Accept.
	RefusedAdmitted uint64
}

// Listener accepts TCP connections, performs the TP0 handshake for each,
// and returns [mms.Transport] instances ready for MMS server use.
//
// Handshakes run concurrently in the background, bounded by
// [WithHandshakeTimeout], so a peer that connects and stays silent never
// blocks other connections. At most 64 connections handshake at a time,
// at most 8 of them from one IP address; a connection beyond either is
// closed as soon as it is accepted, and the listener goes on accepting.
// Handshaken connections wait for Accept outside these places, at most
// 64; one beyond is closed. [Listener.Stats] counts both.
//
// Listener implements [mms.TransportListener].
type Listener struct {
	ln   net.Listener
	opts Options

	start    sync.Once
	ready    chan mms.Transport // handshaken transports, handed to Accept
	pending  chan struct{}      // semaphore of in-flight handshakes
	admitted chan struct{}      // semaphore of handshaken transports waiting for Accept

	peerMu sync.Mutex
	peers  map[netip.Addr]int // in-flight handshakes per peer IP address

	refusedCapacity, refusedPeer, refusedAdmitted atomic.Uint64
	done                                          chan struct{} // closed when the accept loop stops
	err                                           error         // why the accept loop stopped; set before done is closed
	closeOnce                                     sync.Once
	closed                                        chan struct{}

	mu         sync.Mutex
	started    bool           // the accept loop was started
	handshakes sync.WaitGroup // handshake goroutines; Add from the accept loop or a running handshake
}

// Listen creates a new [Listener] bound to the given TCP address.
// addr follows [net.Listen] conventions (e.g. ":102", "0.0.0.0:102").
func Listen(addr string, opts ...Option) (*Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("iso: listen %s: %w", addr, err)
	}
	return NewListener(ln, opts...), nil
}

// NewListener wraps an existing [net.Listener] with COTP handshake support.
// This is useful when the caller manages the TCP listener directly (e.g.
// for testing, custom bind logic, or fault injection).
func NewListener(ln net.Listener, opts ...Option) *Listener {
	return &Listener{
		ln:       ln,
		opts:     applyOptions(opts),
		ready:    make(chan mms.Transport),
		pending:  make(chan struct{}, maxPendingHandshakes),
		admitted: make(chan struct{}, maxAdmitted),
		peers:    make(map[netip.Addr]int),
		done:     make(chan struct{}),
		closed:   make(chan struct{}),
	}
}

// Accept returns the next connection that completed the TCP, optional
// TLS, and TP0 handshakes.
//
// Accept blocks until a connection is available, the listener is closed,
// or the context is cancelled. Context cancellation does NOT close the
// listener — the caller may retry Accept with a new context.
//
// Connections whose handshake fails or times out are closed and logged
// (see [WithLogger]); they never cause Accept to return. Only
// listener-level or context-level errors do.
func (l *Listener) Accept(ctx context.Context) (mms.Transport, error) {
	l.start.Do(func() {
		l.mu.Lock()
		l.started = true
		l.mu.Unlock()
		go l.acceptLoop()
	})
	select {
	case tr := <-l.ready:
		return tr, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.done:
		return nil, l.err
	}
}

func (l *Listener) acceptLoop() {
	var tempDelay time.Duration
	for {
		conn, err := l.ln.Accept()
		if err != nil {
			if isTemporary(err) {
				// Back off on resource exhaustion (EMFILE and the like).
				tempDelay = min(max(2*tempDelay, 5*time.Millisecond), time.Second)
				select {
				case <-time.After(tempDelay):
					continue
				case <-l.closed:
				}
			}
			l.err = fmt.Errorf("iso: accept: %w", err)
			close(l.done)
			return
		}
		tempDelay = 0
		// At capacity the connection is closed at once: the loop never
		// waits for a handshake to end.
		release, ok := l.reserve(conn)
		if !ok {
			_ = conn.Close()
			continue
		}
		l.handshakes.Go(func() { l.handshake(conn, release) })
	}
}

// reserve takes a handshake place for conn, and one of its peer IP
// address when it has one. It reports false, counted, when either is
// taken up; release gives them back once.
func (l *Listener) reserve(conn net.Conn) (release func(), ok bool) {
	peer, hasPeer := peerAddr(conn.RemoteAddr())
	if hasPeer {
		l.peerMu.Lock()
		if l.peers[peer] >= maxPendingPerPeer {
			l.peerMu.Unlock()
			l.refusedPeer.Add(1)
			return nil, false
		}
		l.peers[peer]++
		l.peerMu.Unlock()
	}
	select {
	case l.pending <- struct{}{}:
	default:
		if hasPeer {
			l.unpeer(peer)
		}
		l.refusedCapacity.Add(1)
		return nil, false
	}
	return sync.OnceFunc(func() {
		<-l.pending
		if hasPeer {
			l.unpeer(peer)
		}
	}), true
}

func (l *Listener) unpeer(peer netip.Addr) {
	l.peerMu.Lock()
	defer l.peerMu.Unlock()
	if l.peers[peer]--; l.peers[peer] == 0 {
		delete(l.peers, peer)
	}
}

// peerAddr is the IP address of a TCP peer; other addresses have none.
func peerAddr(a net.Addr) (netip.Addr, bool) {
	ta, ok := a.(*net.TCPAddr)
	if !ok {
		return netip.Addr{}, false
	}
	ip, ok := netip.AddrFromSlice(ta.IP)
	return ip.Unmap(), ok
}

// Stats returns the counters of the listener. Since v1.15.0.
func (l *Listener) Stats() ListenerStats {
	return ListenerStats{
		Handshaking:     len(l.pending),
		Admitted:        len(l.admitted),
		RefusedCapacity: l.refusedCapacity.Load(),
		RefusedPeer:     l.refusedPeer.Load(),
		RefusedAdmitted: l.refusedAdmitted.Load(),
	}
}

func isTemporary(err error) bool {
	type temporary interface{ Temporary() bool }
	var t temporary
	return errors.As(err, &t) && t.Temporary()
}

// handshake runs the TLS and COTP handshakes for conn and hands the
// transport to Accept. A callback of the TLS configuration that does not
// return normally is logged at Error level with its stack, and conn is
// closed; the listener goes on. One that calls runtime.Goexit ends this
// goroutine: conn is closed too, and the handshake place given back.
func (l *Listener) handshake(conn net.Conn, release func()) {
	defer release()
	returned := false
	defer func() {
		if r := recover(); r != nil {
			_ = conn.Close()
			if l.opts.logger != nil {
				l.opts.logger.Error("iso: handshake callback did not return normally, closing connection",
					"remote_addr", conn.RemoteAddr().String(), "value", r, "stack", string(debug.Stack()))
			}
			l.observe(SecurityEvent{Kind: HandshakeFailed, RemoteAddr: conn.RemoteAddr(), Err: fmt.Errorf("iso: handshake callback did not return normally: %v", r)})
			return
		}
		if !returned {
			_ = conn.Close()
			if l.opts.logger != nil {
				l.opts.logger.Error("iso: handshake callback called runtime.Goexit, closing connection",
					"remote_addr", conn.RemoteAddr().String())
			}
			l.observe(SecurityEvent{Kind: CallbackExited, RemoteAddr: conn.RemoteAddr(), Err: errCallbackExited})
		}
	}()
	l.handshakeServe(conn, release)
	returned = true
}

// handshakeServe hands conn to Accept once it is handshaken; it gives
// back the handshake place (release) when the handshake has ended.
func (l *Listener) handshakeServe(conn net.Conn, release func()) {

	timeout := l.opts.handshakeTimeout
	if timeout == 0 {
		timeout = defaultHandshakeTimeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}
	stop := context.AfterFunc(ctx, func() {
		// Unblock handshake reads that do not watch ctx.
		_ = conn.SetDeadline(time.Unix(1, 0))
	})
	defer stop()
	l.handshakes.Go(func() {
		select {
		case <-l.closed:
			cancel()
		case <-ctx.Done():
		}
	})

	tr, refused, err := l.handshakeConn(ctx, conn)
	if err != nil {
		if refused != nil {
			l.observe(SecurityEvent{Kind: ConnectionRefused, RemoteAddr: conn.RemoteAddr(), Err: refused})
		} else {
			l.observe(SecurityEvent{Kind: HandshakeFailed, RemoteAddr: conn.RemoteAddr(), Err: err})
		}
		return
	}
	if !stop() {
		// The deadline fired after the handshake completed.
		_ = tr.Close()
		l.observe(SecurityEvent{Kind: HandshakeFailed, RemoteAddr: conn.RemoteAddr(), Err: context.DeadlineExceeded})
		return
	}
	_ = conn.SetDeadline(time.Time{})

	// Waiting for Accept holds an admitted place, not a handshake place.
	release()
	select {
	case l.admitted <- struct{}{}:
	default:
		_ = tr.Close()
		l.refusedAdmitted.Add(1)
		return
	}
	defer func() { <-l.admitted }()
	select {
	case l.ready <- tr:
	case <-l.closed:
		_ = tr.Close()
	}
}

// handshakeConn runs the handshakes of conn. refused is the connection
// authorizer's reason when it refused.
func (l *Listener) handshakeConn(ctx context.Context, conn net.Conn) (_ mms.Transport, refused, _ error) {
	if l.opts.tlsConfig != nil {
		tlsConn := tls.Server(conn, l.opts.tlsConfig)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			l.logWarn("iso: tls handshake failed, closing connection", conn, err)
			_ = conn.Close()
			return nil, nil, err
		}
		conn = tlsConn
	}

	// Return the CR's selectors in the CC, as libiec61850 servers do; a
	// configured called selector is enforced (see WithCalledTSelector).
	// The listener does not know the server's MMS PDU size, so the TSDU
	// bound is the one of the default size (see maxTSDULength); a server
	// supports no larger PDU size than the transport carries.
	cfg := cotp.ServerConfig{
		LocalSelector: l.opts.calledTSelector,
		MaxTPDULength: l.opts.maxTPDULength,
		MaxTSDULength: maxTSDULength(0),
		EchoSelectors: true,
		OnConnect:     l.onConnect(conn, &refused),
	}
	cotpConn, err := cotp.Accept(ctx, conn, cfg)
	if err != nil {
		if refused == nil {
			l.logWarn("iso: cotp handshake failed, closing connection", conn, err)
		}
		_ = conn.Close() // go-cotp normally closed it already
		return nil, refused, err
	}
	return &cotpTransport{cotp: cotpConn, raw: conn, maxTSDU: cfg.MaxTSDULength}, nil, nil
}

func (l *Listener) logWarn(msg string, conn net.Conn, err error) {
	if l.opts.logger != nil {
		l.opts.logger.Warn(msg, "remote_addr", conn.RemoteAddr().String(), "error", err)
	}
}

// Close closes the underlying TCP listener and any connection still
// handshaking or waiting for Accept, and returns when the goroutines of
// the listener have stopped. A blocked [Listener.Accept] returns an
// error. Close is idempotent.
func (l *Listener) Close() error {
	err := net.ErrClosed
	l.closeOnce.Do(func() {
		close(l.closed)
		err = l.ln.Close()
		l.mu.Lock()
		started := l.started
		l.mu.Unlock()
		if started {
			// The accept loop stops on the closed listener; after it,
			// no handshake starts.
			<-l.done
		}
		l.handshakes.Wait()
	})
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// Addr returns the listener's network address.
func (l *Listener) Addr() net.Addr {
	return l.ln.Addr()
}
