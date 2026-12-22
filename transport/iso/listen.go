// SPDX-License-Identifier: MIT

package iso

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-mms/internal/lane"

	"github.com/otfabric/go-cotp"
	mms "github.com/otfabric/go-mms"
	"github.com/otfabric/go-mms/internal/panicval"
)

// defaultHandshakeTimeout bounds TLS+COTP handshakes of accepted
// connections when WithHandshakeTimeout is not set.
const defaultHandshakeTimeout = 10 * time.Second

// maxPendingHandshakes limits the connections in their TLS and COTP
// handshakes; maxPendingPerPeer those of one peer (an IPv4 address or an
// IPv6 /64, see peerPrefix), lingering goroutines included. A connection
// beyond either is closed when it is accepted. Handshaken connections
// waiting for Accept do not count: maxAdmitted limits them, and one beyond
// it is closed after its handshake. A handshake goroutine still running
// after its opening ended at its deadline or at Close (lingering) keeps
// no handshake place, only its peer's share and one of maxOpen: that many
// connections handshake or linger together, so code that never returns
// keeps a finite number of goroutines however many peers reconnect. Up to
// maxOpen-maxPendingHandshakes may linger with every handshake place still
// usable.
const (
	maxOpen              = 128
	maxPendingHandshakes = 64
	maxPendingPerPeer    = 8
	maxAdmitted          = 64
)

// ipv6PeerBits is the prefix length that groups IPv6 peers: unicast
// interface identifiers are 64 bits long (RFC 4291 section 2.5.1), so a
// host, and every address it can take, lies in one /64.
const ipv6PeerBits = 64

// ListenerStats counts the connections of a [Listener]. Since v1.15.0.
type ListenerStats struct {
	// Handshaking is the number of connections in their TLS and COTP
	// handshakes now, at most 64 (8 per peer: an IPv4 address or an IPv6
	// /64).
	Handshaking int
	// Admitted is the number of handshaken connections waiting for
	// Accept now, at most 64.
	Admitted int
	// RefusedCapacity counts connections closed when they were accepted
	// because 64 connections were handshaking.
	RefusedCapacity uint64
	// RefusedPeer counts connections closed when they were accepted
	// because 8 connections from the same peer (an IPv4 address or an
	// IPv6 /64) were handshaking or lingering.
	RefusedPeer uint64
	// RefusedAdmitted counts handshaken connections closed because 64
	// connections were waiting for Accept.
	RefusedAdmitted uint64
	// TimedOut counts connections whose opening (TLS handshake, COTP
	// handshake and connection authorizer) had not ended at the handshake
	// deadline: the connection was closed and its handshake place given
	// back then, whether or not a callback was still running. Since
	// v1.16.0.
	TimedOut uint64
	// Lingering is the number of handshake goroutines still running now
	// after their opening ended at its deadline or at [Listener.Close],
	// for example inside a connection authorizer or a tls.Config callback
	// that has not returned. Each keeps its peer's share until it returns,
	// so a peer has at most 8; none keeps a handshake place. Since
	// v1.16.0; before v1.20.0 at most 64 lingered and a further opening
	// that reached its deadline kept its handshake place. Since v1.27.0
	// at most 128 connections are handshaking or lingering together
	// (RefusedLingering), so at most 128 linger.
	Lingering int
	// RefusedLingering counts connections closed when they were accepted
	// because 128 connections were handshaking or lingering: application
	// code that does not return (see Lingering) has used up the listener's
	// budget. Since v1.27.0.
	RefusedLingering uint64
	// LingeringTotal counts the handshake goroutines counted in
	// Lingering, whether or not they have returned since: those whose
	// opening ended at its deadline (also counted in TimedOut) and those
	// whose opening [Listener.Close] ended. It only grows. Since v1.25.0.
	LingeringTotal uint64
	// DroppedEvents is the sum of DroppedLogRecords and
	// DroppedSecurityEvents. Since v1.20.0.
	DroppedEvents uint64
	// DroppedLogRecords counts the log records of the listener that were
	// not handed to the handler of [WithLogger]: 256 were queued, the
	// handler panicked or called runtime.Goexit, [Listener.Close]
	// discarded them when it stopped waiting, or they came after Close.
	// Since v1.27.0; before, DroppedEvents counted them together with the
	// security events.
	DroppedLogRecords uint64
	// DroppedSecurityEvents counts the [SecurityEvent]s that were not
	// handed to the function of [WithSecurityEvents]: 256 were queued, the
	// function called runtime.Goexit, Close discarded them when it stopped
	// waiting, or they came after Close. Log records never take their
	// places. Since v1.27.0.
	DroppedSecurityEvents uint64
	// AbandonedEvents counts the calls of the log handler and of the
	// SecurityEvents function that [Listener.Close] stopped waiting for
	// while they ran. It only grows. Since v1.23.0.
	AbandonedEvents uint64
	// AbandonedEventsRunning is the number of the calls counted in
	// AbandonedEvents that still run now: at most one of the log handler
	// and one of the SecurityEvents function. Since v1.23.0.
	AbandonedEventsRunning int
}

// Listener accepts TCP connections, performs the TP0 handshake for each,
// and returns [mms.Transport] instances ready for MMS server use.
//
// Handshakes run concurrently in the background, bounded by
// [WithHandshakeTimeout], so a peer that connects and stays silent never
// blocks other connections. At most 64 connections handshake at a time,
// at most 8 of them from one peer: an IPv4 address, or an IPv6 /64, which
// holds every address one host can take. A connection beyond either is
// closed as soon as it is accepted, and the listener goes on accepting.
// Handshaken connections wait for Accept outside these places, at most
// 64; one beyond is closed. [Listener.Stats] counts both.
//
// A connection holds its handshake place for at most the handshake
// deadline, application code included: at the deadline the listener
// closes a connection whose opening has not ended and gives its place
// back, even while a connection authorizer or a tls.Config callback is
// still running on it; what the callback returns later is discarded. Its
// goroutine lingers until the callback returns, counted in
// [ListenerStats.Lingering] and [ListenerStats.LingeringTotal], and keeps
// its peer's share, never a handshake place. At most 128 connections are
// handshaking or lingering together: with more than 64 lingering, fewer
// than 64 handshake, and with 128 every new connection is closed when it
// is accepted, counted in [ListenerStats.RefusedLingering], until a
// callback returns (since v1.27.0; before, only a peer's share bounded the
// lingering goroutines).
//
// The listener's log records ([WithLogger]) and [SecurityEvent]s
// ([WithSecurityEvents]) are handed to the application on two goroutines
// of their own, each in order, at most 256 of each queued; one beyond is
// dropped and counted in [ListenerStats.DroppedLogRecords] or
// [ListenerStats.DroppedSecurityEvents]. A handler or function that blocks
// holds no handshake place, no other connection and not the other one:
// neither a log handler that blocks nor any number of log records delays
// or drops a security event (since v1.27.0; before, both shared one queue
// and one goroutine). There is no order between a record and an event.
//
// Listener implements [mms.TransportListener].
type Listener struct {
	ln   net.Listener
	opts Options
	// invalid is the error of ValidateOptions for opts: Accept returns
	// it and never starts the accept loop.
	invalid error

	start     sync.Once
	ready     chan mms.Transport // handshaken transports, handed to Accept
	pending   chan struct{}      // semaphore of in-flight handshakes
	admitted  chan struct{}      // semaphore of handshaken transports waiting for Accept
	lingering atomic.Int64       // handshake goroutines running after their opening expired
	// lingeringTotal counts the openings that expired (ListenerStats.LingeringTotal).
	lingeringTotal atomic.Uint64

	// events runs the SecurityEvents of the listener and logs its log
	// records, each on a goroutine of its own: a log handler that blocks
	// never holds an event back. log queues its records in logs (nil
	// without WithLogger).
	events lane.Lane
	logs   lane.Lane
	log    *slog.Logger

	peerMu sync.Mutex           // taken after a slot's mu, never before
	peers  map[netip.Prefix]int // handshaking and lingering connections per peer
	open   int                  // handshaking and lingering connections, at most maxOpen

	refusedCapacity, refusedPeer, refusedLingering, refusedAdmitted, timedOut atomic.Uint64
	done                                                                      chan struct{} // closed when the accept loop stops
	err                                                                       error         // why the accept loop stopped; set before done is closed
	closeOnce                                                                 sync.Once
	closed                                                                    chan struct{}

	mu         sync.Mutex
	started    bool           // the accept loop was started
	handshakes sync.WaitGroup // what Close waits for: the accept loop's handshakes until they expire, their watchers; Add from the accept loop or a running handshake
}

// Listen creates a new [Listener] bound to the given TCP address.
// addr follows [net.Listen] conventions (e.g. ":102", "0.0.0.0:102").
func Listen(addr string, opts ...Option) (*Listener, error) {
	if err := ValidateOptions(opts...); err != nil {
		return nil, err // nothing is bound
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("iso: listen %s: %w", addr, err)
	}
	return NewListener(ln, opts...), nil
}

// NewListener wraps an existing [net.Listener] with COTP handshake support.
// This is useful when the caller manages the TCP listener directly (e.g.
// for testing, custom bind logic, or fault injection).
//
// Options that [ValidateOptions] refuses are kept as that error: the
// Listener then accepts nothing from ln, [Listener.Accept] returns the
// error, matching [mms.ErrInvalidArgument], and [Listener.Close] closes
// ln.
func NewListener(ln net.Listener, opts ...Option) *Listener {
	o := applyOptions(opts)
	l := &Listener{
		ln:       ln,
		opts:     o,
		invalid:  o.validate(),
		ready:    make(chan mms.Transport),
		pending:  make(chan struct{}, maxPendingHandshakes),
		admitted: make(chan struct{}, maxAdmitted),
		peers:    make(map[netip.Prefix]int),
		done:     make(chan struct{}),
		closed:   make(chan struct{}),
	}
	if lg := l.opts.logger; lg != nil {
		l.log = slog.New(lane.NewHandler(lg.Handler(), &l.logs))
	}
	return l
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
// listener-level or context-level errors do. Once the listener is closed,
// also while its accept loop backs off after a temporary error of the
// [net.Listener], Accept returns an error that matches [net.ErrClosed].
// A Listener whose options [ValidateOptions] refuses returns that error
// and accepts nothing.
func (l *Listener) Accept(ctx context.Context) (mms.Transport, error) {
	if l.invalid != nil {
		return nil, l.invalid
	}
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
					// Closed while backing off: the loop has stopped for
					// good, which Accept reports as a closed listener, not
					// as the temporary error.
					err = net.ErrClosed
				}
			}
			l.err = fmt.Errorf("iso: accept: %w", err)
			close(l.done)
			return
		}
		tempDelay = 0
		// At capacity the connection is closed at once: the loop never
		// waits for a handshake to end.
		s, ok := l.reserve(conn)
		if !ok {
			_ = conn.Close()
			continue
		}
		go l.handshake(conn, s)
	}
}

// reserve takes a handshake place for conn, a share of its peer when it
// has one and a place among the handshaking and lingering connections, and
// makes Close wait for its goroutine. It reports false, counted, when one
// of them is taken up.
func (l *Listener) reserve(conn net.Conn) (*slot, bool) {
	s := &slot{l: l, done: make(chan struct{}), expired: make(chan struct{})}
	s.peer, s.hasPeer = peerPrefix(conn.RemoteAddr())
	if refused := l.openConn(s); refused != nil {
		refused.Add(1)
		return nil, false
	}
	select {
	case l.pending <- struct{}{}:
	default:
		l.closeConn(s)
		l.refusedCapacity.Add(1)
		return nil, false
	}
	s.place, s.share, s.waited = true, true, true
	l.handshakes.Add(1)
	return s, true
}

// openConn counts the connection of s among those handshaking or
// lingering, in all and for its peer; it returns the counter of the
// refusal when a bound is reached, counting nothing.
func (l *Listener) openConn(s *slot) (refused *atomic.Uint64) {
	l.peerMu.Lock()
	defer l.peerMu.Unlock()
	if s.hasPeer && l.peers[s.peer] >= maxPendingPerPeer {
		return &l.refusedPeer
	}
	if l.open >= maxOpen {
		return &l.refusedLingering
	}
	l.open++
	if s.hasPeer {
		l.peers[s.peer]++
	}
	return nil
}

// closeConn undoes openConn.
func (l *Listener) closeConn(s *slot) {
	l.peerMu.Lock()
	defer l.peerMu.Unlock()
	l.open--
	if !s.hasPeer {
		return
	}
	if l.peers[s.peer]--; l.peers[s.peer] == 0 {
		delete(l.peers, s.peer)
	}
}

// peerPrefix is the peer of a TCP address whose share of the handshake
// places it takes: an IPv4 address (IPv4-mapped IPv6 included) on its
// own, an IPv6 address by its /64. Other addresses have none.
func peerPrefix(a net.Addr) (netip.Prefix, bool) {
	ta, ok := a.(*net.TCPAddr)
	if !ok {
		return netip.Prefix{}, false
	}
	ip, ok := netip.AddrFromSlice(ta.IP)
	if !ok {
		return netip.Prefix{}, false
	}
	ip = ip.Unmap()
	bits := ip.BitLen()
	if ip.Is6() {
		bits = ipv6PeerBits
	}
	p, _ := ip.Prefix(bits) // bits is never above ip.BitLen()
	return p, true
}

// A slot is what one accepted connection holds of the listener: a
// handshake place while it opens, its peer's share until its goroutine
// returns, and Close's wait for that goroutine until its opening expires.
// Its methods take mu, then the listener's peerMu; they run no
// application code.
type slot struct {
	l       *Listener
	peer    netip.Prefix
	hasPeer bool
	done    chan struct{} // closed when the goroutine has returned
	expired chan struct{} // closed when the opening has expired

	mu        sync.Mutex // guards the fields below
	state     slotState
	place     bool // holds a handshake place
	share     bool // counted among the listener's open connections and its peer's
	lingering bool // counted in the listener's lingering goroutines
	waited    bool // counted in the listener's handshakes
}

type slotState int

const (
	slotOpening slotState = iota // TLS, COTP and the connection authorizer
	slotOpened                   // the goroutine ended the opening
	slotExpired                  // the deadline or Close ended the opening
)

// end ends the opening on the connection's goroutine. False: it has
// expired, or its deadline or Close has come (ctx is done) and end waits
// until the watcher, which runs no application code, has expired it.
func (s *slot) end(ctx context.Context) bool {
	s.mu.Lock()
	if s.state == slotOpening && ctx.Err() == nil {
		s.state = slotOpened
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	<-s.expired
	return false
}

// expire ends the opening at its deadline or at Close if it has not
// ended, and reports whether it did. The handshake place is given back at
// once; the goroutine, if it still runs, lingers with its peer's share.
func (s *slot) expire(timedOut bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != slotOpening {
		return false
	}
	s.state = slotExpired
	close(s.expired)
	if timedOut {
		s.l.timedOut.Add(1)
	}
	s.lingering = true
	s.l.lingering.Add(1)
	s.l.lingeringTotal.Add(1)
	s.abandonLocked()
	return true
}

// openingDone gives the handshake place and the peer's share back once
// the opening has ended.
func (s *slot) openingDone() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releasePlaceLocked()
	s.releaseShareLocked()
}

func (s *slot) abandonLocked() {
	s.releasePlaceLocked()
	if s.waited {
		s.waited = false
		s.l.handshakes.Done()
	}
}

func (s *slot) releasePlaceLocked() {
	if s.place {
		s.place = false
		<-s.l.pending
	}
}

func (s *slot) releaseShareLocked() {
	if s.share {
		s.share = false
		s.l.closeConn(s)
	}
}

// exit gives back what the slot still holds when its goroutine returns.
func (s *slot) exit() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == slotOpening {
		s.state = slotOpened // a panic or runtime.Goexit ended the opening
	}
	if s.lingering {
		s.lingering = false
		s.l.lingering.Add(-1)
	}
	s.releaseShareLocked()
	close(s.done)
	s.abandonLocked()
}

// Stats returns the counters of the listener. Since v1.15.0.
func (l *Listener) Stats() ListenerStats {
	logs, events := l.logs.Dropped(), l.events.Dropped()
	return ListenerStats{
		Handshaking:     len(l.pending),
		Admitted:        len(l.admitted),
		RefusedCapacity: l.refusedCapacity.Load(),
		RefusedPeer:     l.refusedPeer.Load(),
		RefusedAdmitted: l.refusedAdmitted.Load(),
		TimedOut:        l.timedOut.Load(),
		Lingering:       int(l.lingering.Load()),
		LingeringTotal:  l.lingeringTotal.Load(),

		RefusedLingering:      l.refusedLingering.Load(),
		DroppedEvents:         logs + events,
		DroppedLogRecords:     logs,
		DroppedSecurityEvents: events,

		AbandonedEvents:        l.events.Abandoned() + l.logs.Abandoned(),
		AbandonedEventsRunning: l.events.Running() + l.logs.Running(),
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
func (l *Listener) handshake(conn net.Conn, s *slot) {
	defer s.exit()
	returned := false
	defer func() {
		if r := recover(); r != nil {
			_ = conn.Close()
			if l.log != nil {
				l.log.Error("iso: handshake callback did not return normally, closing connection",
					"remote_addr", conn.RemoteAddr().String(), "value", panicval.String(r), "stack", string(debug.Stack()))
			}
			l.observe(SecurityEvent{Kind: HandshakeFailed, RemoteAddr: conn.RemoteAddr(), Err: fmt.Errorf("iso: handshake callback did not return normally: %s", panicval.String(r))})
			return
		}
		if !returned {
			_ = conn.Close()
			if l.log != nil {
				l.log.Error("iso: handshake callback called runtime.Goexit, closing connection",
					"remote_addr", conn.RemoteAddr().String())
			}
			l.observe(SecurityEvent{Kind: CallbackExited, RemoteAddr: conn.RemoteAddr(), Err: errCallbackExited})
		}
	}()
	l.handshakeServe(conn, s)
	returned = true
}

// handshakeServe hands conn to Accept once it is handshaken; it gives
// back the handshake place when the opening has ended.
func (l *Listener) handshakeServe(conn net.Conn, s *slot) {
	timeout := l.handshakeTimeout()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	stop := context.AfterFunc(ctx, func() {
		// Unblock handshake reads that do not watch ctx.
		_ = conn.SetDeadline(time.Unix(1, 0))
	})
	defer stop()
	l.handshakes.Go(func() { l.watch(ctx, cancel, conn, s) })

	tr, refused, err := l.handshakeConn(ctx, conn)
	if err == nil && (!stop() || !s.end(ctx)) {
		// The deadline or Close came after the handshake completed.
		_ = tr.Close()
		err = ctx.Err()
	}
	if err != nil {
		// Queued: the report holds no handshake place.
		l.observeFailure(conn, refused, err)
		s.end(ctx)
		return
	}
	_ = conn.SetDeadline(time.Time{})

	// Waiting for Accept holds an admitted place, not a handshake place.
	s.openingDone()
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

// watch ends the opening of s at its deadline or at Close if it has not
// ended: it closes conn, so the peer learns at once, and gives the
// handshake place back even while application code still runs on the
// connection's goroutine.
func (l *Listener) watch(ctx context.Context, cancel context.CancelFunc, conn net.Conn, s *slot) {
	select {
	case <-l.closed:
		cancel()
	case <-ctx.Done():
	}
	if s.expire(errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		_ = conn.Close()
	}
}

// observeFailure reports an opening that did not hand conn to Accept.
func (l *Listener) observeFailure(conn net.Conn, refused, err error) {
	if refused != nil {
		l.observe(SecurityEvent{Kind: ConnectionRefused, RemoteAddr: conn.RemoteAddr(), Err: refused})
		return
	}
	l.observe(SecurityEvent{Kind: HandshakeFailed, RemoteAddr: conn.RemoteAddr(), Err: err})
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
	if l.log != nil {
		l.log.Warn(msg, "remote_addr", conn.RemoteAddr().String(), "error", err)
	}
}

// Close closes the underlying TCP listener and any connection still
// handshaking or waiting for Accept, and returns when the goroutines of
// the listener have stopped, except handshake goroutines whose opening
// had not ended: Close ends their opening as the deadline does and does
// not wait for application code still running on them (a connection
// authorizer, a tls.Config callback); [ListenerStats.Lingering] counts
// them until they return. A blocked [Listener.Accept] returns an error.
//
// Close then hands the queued log records and SecurityEvents to the
// application, both within one handshake timeout ([WithHandshakeTimeout]).
// What is still queued then is discarded, counted in
// [ListenerStats.DroppedLogRecords] and
// [ListenerStats.DroppedSecurityEvents], and a call still running is abandoned,
// counted in [ListenerStats.AbandonedEvents]; nothing queued is handed
// over after Close returned (since v1.23.0). Records and events after
// Close are dropped, counted. Close is idempotent.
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
			// no handshake starts. Each running opening expires.
			<-l.done
		}
		l.handshakes.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), l.handshakeTimeout())
		defer cancel()
		// The events first: a panic of the function is still logged.
		l.events.Stop(ctx)
		l.logs.Stop(ctx)
	})
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// handshakeTimeout is WithHandshakeTimeout resolved.
func (l *Listener) handshakeTimeout() time.Duration {
	if l.opts.handshakeTimeout <= 0 {
		return defaultHandshakeTimeout
	}
	return l.opts.handshakeTimeout
}

// Addr returns the listener's network address.
func (l *Listener) Addr() net.Addr {
	return l.ln.Addr()
}
