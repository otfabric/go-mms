// SPDX-License-Identifier: MIT

package mms

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// typedNilErr is an error whose Error method panics for a nil pointer.
type typedNilErr struct{ msg string }

func (e *typedNilErr) Error() string { return e.msg }

// asPanicErr is an error whose As method panics.
type asPanicErr struct{}

func (asPanicErr) Error() string { return "as" }
func (asPanicErr) As(any) bool   { panic("As") }

// handOver is a TransportListener that hands out the transports sent on
// ch; its Close is held while hold is not nil and not closed.
type handOver struct {
	ch   chan Transport
	done chan struct{}
	once sync.Once
	hold chan struct{}
}

func newHandOver() *handOver {
	return &handOver{ch: make(chan Transport), done: make(chan struct{})}
}

func (l *handOver) Accept(ctx context.Context) (Transport, error) {
	select {
	case t := <-l.ch:
		return t, nil
	case <-l.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *handOver) Close() error {
	l.once.Do(func() { close(l.done) })
	if l.hold != nil {
		<-l.hold
	}
	return nil
}

func (l *handOver) Addr() net.Addr { return &net.TCPAddr{} }

// listening runs ListenAndServe on a handOver; stop shuts the server down
// and waits for ListenAndServe.
func listening(t *testing.T, srv *Server) (ln *handOver, stop func()) {
	ln = newHandOver()
	ret := make(chan error, 1)
	go func() { ret <- srv.ListenAndServe(context.Background(), ln) }()
	return ln, func() { _ = srv.Shutdown(context.Background()); _ = waitServe(t, ret) }
}

// C2, C10: an Authenticator that returns an error whose Error method
// panics (a typed nil pointer) refuses the association, as a panic of the
// Authenticator does; the server goes on. Before v1.27.0 the panic left
// Serve: under ListenAndServe any peer that associated ended the process.
func TestServer_AuthenticatorErrorMethodPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var events []SecurityEvent
		var mu sync.Mutex
		srv := NewServer(ServerOptions{
			Authenticate: func(context.Context, *AuthContext) (AuthResult, error) {
				var e *typedNilErr
				return AuthResult{Accept: true}, e
			},
			SecurityEvents: func(e SecurityEvent) { mu.Lock(); events = append(events, e); mu.Unlock() },
		})
		ln, stop := listening(t, srv)
		for range 2 {
			cl, sv := loopbackPair()
			ln.ch <- sv
			if _, err := NewClient(context.Background(), cl, DialOptions{}); err == nil {
				t.Error("association accepted with an authenticator error")
			}
		}
		synctest.Wait()
		mu.Lock()
		n := 0
		for _, e := range events {
			if e.Kind == SecurityAuthentication && errors.Is(e.Err, ErrCallbackFailed) {
				n++
			}
		}
		mu.Unlock()
		if n != 2 {
			t.Errorf("%d authentication events match ErrCallbackFailed, want 2: %v", n, events)
		}
		stop()
	})
}

// C2, C10: a handler's error whose As method panics answers the request
// with a ServiceError, and the association goes on.
func TestServer_HandlerErrorMethodPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		var calls atomic.Int32
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			if calls.Add(1) == 1 {
				return nil, asPanicErr{}
			}
			return &ServerIdentity{}, nil
		})
		c, served := serveLoopback(t, srv, DialOptions{})
		_, err := c.Identify(context.Background())
		if _, ok := errors.AsType[*ServiceError](err); !ok {
			t.Errorf("Identify = %v, want a ServiceError", err)
		}
		if _, err := c.Identify(context.Background()); err != nil {
			t.Errorf("second Identify = %v", err)
		}
		_ = c.Close(context.Background())
		_ = waitServe(t, served)
	})
}

// C6, C11: associations that end normally while their custom Transport's
// Close does not return: each Close is counted a second after it started
// and holds a place of MaxAssociations. With every place held the server
// accepts nothing until one returns, after the one connection its Accept
// was already waiting for, which it refuses. Before v1.27.0 each left a
// goroutine, uncounted, however many clients reconnected.
func TestListenAndServe_TransportCloseHeldBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 2
		srv := NewServer(ServerOptions{MaxAssociations: limit, ReleaseTimeout: -1})
		srv.HandleIdentify(identifyAnything)
		ln, stop := listening(t, srv)
		var held []*closeHeldTransport
		connect := func() (accepted bool, err error) {
			cl, sv := loopbackPair()
			h := newCloseHeldTransport(sv)
			h.armed.Store(true)
			// Each from a source of its own: the total is the bound.
			from := &net.TCPAddr{IP: net.IPv4(192, 0, 2, byte(1+len(held))), Port: 1000}
			select {
			case ln.ch <- sourceTransport{h, from}:
			case <-time.After(time.Hour):
				return false, nil
			}
			held = append(held, h)
			c, err := NewClient(context.Background(), cl, DialOptions{})
			if err == nil {
				_ = c.Close(context.Background())
			}
			time.Sleep(2 * time.Second)
			return true, err
		}
		accepted, served := 0, 0
		for range 10 {
			ok, err := connect()
			if !ok {
				break
			}
			accepted++
			if err == nil {
				served++
			}
		}
		stuck := len(goroutinesWith("closeHeldTransport).Close"))
		if served != limit || accepted != limit+1 || stuck != accepted || srv.Abandoned() != uint64(stuck) || srv.AbandonedRunning() != stuck {
			t.Errorf("served %d, accepted %d, %d goroutines in Close, Abandoned %d, AbandonedRunning %d; want %d served and %d of the others",
				served, accepted, stuck, srv.Abandoned(), srv.AbandonedRunning(), limit, limit+1)
		}
		// Every one returns: the server serves again.
		for _, h := range held {
			h.free()
		}
		synctest.Wait()
		if n := srv.AbandonedRunning(); n != 0 {
			t.Errorf("AbandonedRunning %d after every Close returned", n)
		}
		if ok, err := connect(); !ok || err != nil {
			t.Errorf("connection after the Closes returned: accepted %v, %v", ok, err)
		}
		for _, h := range held {
			h.free()
		}
		stop()
	})
}

// C11: Shutdown and a cancelled context end a ListenAndServe that accepts
// nothing because every place is held by a Close.
func TestListenAndServe_ShutdownWhileClosesHeld(t *testing.T) {
	for _, how := range []string{"shutdown", "context"} {
		t.Run(how, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewServer(ServerOptions{MaxAssociations: 1, ReleaseTimeout: -1})
				ln := newHandOver()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ret := make(chan error, 1)
				go func() { ret <- srv.ListenAndServe(ctx, ln) }()
				cl, sv := loopbackPair()
				h := newCloseHeldTransport(sv)
				h.armed.Store(true)
				defer h.free()
				ln.ch <- h
				c, err := NewClient(context.Background(), cl, DialOptions{})
				if err != nil {
					t.Fatal(err)
				}
				_ = c.Close(context.Background())
				time.Sleep(time.Minute)
				start, want := time.Now(), ErrServerClosed
				if how == "context" {
					want = context.Canceled
					cancel()
				} else if err := srv.Shutdown(context.Background()); err != nil {
					t.Errorf("Shutdown = %v", err)
				}
				if err := <-ret; !errors.Is(err, want) || time.Since(start) != 0 {
					t.Errorf("ListenAndServe = %v after %v, want %v at once", err, time.Since(start), want)
				}
			})
		})
	}
}

// deafTransport is a Transport whose Receive watches neither its context
// nor Close.
type deafTransport struct{ hold chan struct{} }

func (d *deafTransport) Send(context.Context, []byte) error { return nil }
func (d *deafTransport) Receive(context.Context) ([]byte, error) {
	<-d.hold
	return nil, errors.New("released")
}
func (d *deafTransport) Close() error { return nil }

// C6: a custom Transport whose Receive does not return before the AARQ:
// its Serve is counted a second after AssociationTimeout and holds a place
// of MaxAssociations, and with every place held a further connection is
// refused before anything is read. Before v1.27.0 each left a goroutine,
// uncounted and without a place.
func TestServe_ReceiveHeldBeforeAssociationBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 2
		srv := NewServer(ServerOptions{MaxAssociations: limit, AssociationTimeout: time.Second})
		d := &deafTransport{hold: make(chan struct{})}
		var wg sync.WaitGroup
		// Each from a source of its own: the total is the bound.
		for i := range limit {
			from := &net.TCPAddr{IP: net.IPv4(192, 0, 2, byte(1+i)), Port: 1000}
			wg.Go(func() { _ = srv.Serve(context.Background(), sourceTransport{d, from}) })
			time.Sleep(3 * time.Second)
		}
		for range 10 {
			if err := srv.Serve(context.Background(), d); !errors.Is(err, ErrLimitReached) || !errors.Is(err, ErrAssociationFailed) {
				t.Errorf("Serve with every place held = %v, want ErrLimitReached", err)
			}
		}
		if n := len(goroutinesWith("deafTransport).Receive")); n != limit || srv.Abandoned() != limit || srv.AbandonedRunning() != limit {
			t.Errorf("%d goroutines in Receive, Abandoned %d, AbandonedRunning %d; want %d of each", n, srv.Abandoned(), srv.AbandonedRunning(), limit)
		}
		close(d.hold)
		wg.Wait()
		if n := srv.AbandonedRunning(); n != 0 {
			t.Errorf("AbandonedRunning %d after every Receive returned", n)
		}
		c, served := serveLoopback(t, srv, DialOptions{})
		_ = c.Close(context.Background())
		_ = waitServe(t, served)
	})
}

// C11: a listener whose Close does not return holds neither Shutdown nor
// ListenAndServe; both count it.
func TestListenAndServe_ListenerCloseHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{ServeJoinTimeout: 3 * time.Second, DrainTimeout: 2 * time.Second})
		ln := newHandOver()
		ln.hold = make(chan struct{})
		ret := make(chan error, 1)
		go func() { ret <- srv.ListenAndServe(context.Background(), ln) }()
		synctest.Wait()
		start := time.Now()
		_ = srv.Shutdown(context.Background())
		if d := time.Since(start); d != 2*time.Second {
			t.Errorf("Shutdown took %v, want DrainTimeout", d)
		}
		if err := <-ret; !errors.Is(err, ErrServerClosed) || time.Since(start) != 3*time.Second {
			t.Errorf("ListenAndServe = %v after %v, want ErrServerClosed at ServeJoinTimeout", err, time.Since(start))
		}
		if srv.Abandoned() != 2 || srv.AbandonedRunning() != 2 {
			t.Errorf("Abandoned %d, AbandonedRunning %d; want the two Close calls", srv.Abandoned(), srv.AbandonedRunning())
		}
		close(ln.hold)
		synctest.Wait()
		if n := srv.AbandonedRunning(); n != 0 {
			t.Errorf("AbandonedRunning %d after the Close calls returned", n)
		}
	})
}

// panicTransport panics in the method named by in, once armed.
type panicTransport struct {
	Transport
	in    string
	armed atomic.Bool
}

func (p *panicTransport) boom(method string) {
	if p.armed.Load() && p.in == method {
		panic("transport bug in " + method)
	}
}

func (p *panicTransport) Send(ctx context.Context, b []byte) error {
	p.boom("Send")
	return p.Transport.Send(ctx, b)
}

func (p *panicTransport) Receive(ctx context.Context) ([]byte, error) {
	b, err := p.Transport.Receive(ctx)
	p.boom("Receive")
	return b, err
}

func (p *panicTransport) Close() error {
	err := p.Transport.Close()
	p.boom("Close")
	return err
}

func (p *panicTransport) RemoteAddr() net.Addr { p.boom("RemoteAddr"); return nil }
func (p *panicTransport) MaxMMSPDU() int       { p.boom("MaxMMSPDU"); return 0 }

// C2: a panic of a custom Transport on a goroutine of the server ends the
// association, logged with its stack, and not the process; the next
// connection is served.
func TestListenAndServe_TransportPanics(t *testing.T) {
	for _, in := range []string{"Send", "Receive", "Close", "RemoteAddr", "MaxMMSPDU"} {
		t.Run(in, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log syncBuffer
				srv := NewServer(ServerOptions{Logger: slog.New(slog.NewTextHandler(&log, nil))})
				srv.HandleIdentify(identifyAnything)
				ln, stop := listening(t, srv)
				cl, sv := loopbackPair()
				p := &panicTransport{Transport: sv, in: in}
				early := in == "RemoteAddr" || in == "MaxMMSPDU"
				p.armed.Store(early)
				ln.ch <- p
				c, err := NewClient(context.Background(), cl, DialOptions{})
				if in == "RemoteAddr" {
					// What the Authenticator would be told is unknown.
					if !errors.Is(err, ErrAssociationFailed) {
						t.Fatalf("NewClient = %v, want the association refused", err)
					}
				} else {
					if err != nil {
						t.Fatalf("NewClient: %v", err)
					}
					p.armed.Store(true)
					_, _ = c.Identify(context.Background())
					_ = c.Close(context.Background())
				}
				synctest.Wait()
				if out := log.String(); !strings.Contains(out, "callback=Transport."+in) || !strings.Contains(out, "stack=") {
					t.Errorf("the panic is not logged:\n%s", out)
				}

				cl, sv = loopbackPair()
				ln.ch <- sv
				c, err = NewClient(context.Background(), cl, DialOptions{})
				if err != nil {
					t.Fatalf("NewClient after the panic: %v", err)
				}
				_ = c.Close(context.Background())
				stop()
			})
		})
	}
}

// syncBuffer is a bytes.Buffer for concurrent use.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// panicAddrTransport has a remote address whose String method panics.
type panicAddrTransport struct{ Transport }

func (panicAddrTransport) RemoteAddr() net.Addr { return panicAddr{} }

type panicAddr struct{}

func (panicAddr) Network() string { return "tcp" }
func (panicAddr) String() string  { panic("String") }

// C2: a remote address whose String method panics gives a connection
// without an address, which is served.
func TestServe_RemoteAddrStringPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		cl, sv := loopbackPair()
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), panicAddrTransport{sv}) }()
		c, err := NewClient(context.Background(), cl, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Close(context.Background())
		if err := <-served; err != nil {
			t.Errorf("Serve = %v", err)
		}
	})
}

// C2: a panic of a custom Transport on a goroutine of the client ends the
// association with an error matching ErrCallbackFailed, not the process.
func TestClient_TransportPanics(t *testing.T) {
	for _, in := range []string{"Send", "Receive", "Close"} {
		t.Run(in, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := identifyServer(t)
				cl, sv := loopbackPair()
				served := make(chan error, 1)
				go func() { served <- srv.Serve(context.Background(), sv) }()
				p := &panicTransport{Transport: cl, in: in}
				c, err := NewClient(context.Background(), p, DialOptions{})
				if err != nil {
					t.Fatal(err)
				}
				p.armed.Store(true)
				_, err = c.Identify(context.Background())
				if in != "Close" && (!errors.Is(err, ErrCallbackFailed) || !errors.Is(err, ErrClosed)) {
					t.Errorf("Identify = %v, want ErrCallbackFailed and ErrClosed", err)
				}
				err = c.Close(context.Background())
				if in == "Close" && !errors.Is(err, ErrCallbackFailed) {
					t.Errorf("Close = %v, want ErrCallbackFailed", err)
				}
				<-c.Done()
				_ = sv.Close()
				_ = waitServe(t, served)
			})
		})
	}
	t.Run("association", func(t *testing.T) {
		cl, _ := loopbackPair()
		p := &panicTransport{Transport: cl, in: "Send"}
		p.armed.Store(true)
		if _, err := NewClient(context.Background(), p, DialOptions{}); !errors.Is(err, ErrCallbackFailed) || !errors.Is(err, ErrAssociationFailed) {
			t.Errorf("NewClient = %v, want ErrCallbackFailed and ErrAssociationFailed", err)
		}
	})
}

// C11: NewClient returns when its context ends though the Transport's
// Receive returns for neither its context nor Close.
func TestNewClient_ReceiveHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &deafTransport{hold: make(chan struct{})}
		defer close(d.hold)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		start := time.Now()
		_, err := NewClient(ctx, d, DialOptions{})
		if d := time.Since(start); d != time.Second+receiveGraceRaw {
			t.Errorf("NewClient returned after %v, want its context's second and %v", d, receiveGraceRaw)
		}
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrAssociationFailed) {
			t.Errorf("NewClient = %v, want ErrAssociationFailed and DeadlineExceeded", err)
		}
	})
}

// C11: a failed NewClient waits a second for a Transport's Close that does
// not return, and says so; with invalid options too.
func TestNewClient_CloseHeld(t *testing.T) {
	for name, opts := range map[string]DialOptions{"association": {}, "options": {SendTimeout: -1}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cl, sv := loopbackPair()
				_ = sv.Close()
				h := newCloseHeldTransport(cl)
				h.armed.Store(true)
				defer h.free()
				start := time.Now()
				_, err := NewClient(context.Background(), h, opts)
				if d := time.Since(start); d != failedCloseTimeout {
					t.Errorf("NewClient returned after %v, want %v", d, failedCloseTimeout)
				}
				if err == nil || !strings.Contains(err.Error(), "transport Close not returned") {
					t.Errorf("NewClient = %v, want it to name the Close", err)
				}
			})
		})
	}
}

// receiveArmed is a Transport whose Receive, once deaf is set, returns
// for neither its context nor Close.
type receiveArmed struct {
	Transport
	deaf atomic.Bool
	hold chan struct{}
}

func (r *receiveArmed) Receive(ctx context.Context) ([]byte, error) {
	if r.deaf.Load() {
		<-r.hold
		return nil, errors.New("released")
	}
	return r.Transport.Receive(ctx)
}

// C11: Close's release waits for the Transport's Receive within
// ReleaseTimeout; one that does not return is counted in CloseStats.
func TestClose_ReleaseReceiveHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := identifyServer(t)
		cl, sv := loopbackPair()
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), sv) }()
		r := &receiveArmed{Transport: cl, hold: make(chan struct{})}
		c, err := NewClient(context.Background(), r, DialOptions{ReleaseTimeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // the reader is in the inner Receive
		r.deaf.Store(true)
		start := time.Now()
		if err := c.Close(context.Background()); err != nil {
			t.Errorf("Close = %v", err)
		}
		if d := time.Since(start); d != time.Second+receiveGraceRaw {
			t.Errorf("Close took %v, want ReleaseTimeout and %v", d, receiveGraceRaw)
		}
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("%+v, want the Receive abandoned and running", st)
		}
		close(r.hold)
		_ = waitServe(t, served)
		synctest.Wait()
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 0 {
			t.Errorf("%+v after the Receive returned", st)
		}
	})
}

// C5, C6: connections that arrive before any call is counted as abandoned
// are bounded too: ListenAndServe keeps at most openHeadroom connections
// beyond MaxAssociations, and one that an Accept was waiting for.
func TestListenAndServe_BurstOfHeldTransportsBounded(t *testing.T) {
	const limit, peers = 2, 100
	bound := limit + openHeadroom(limit) + 1
	t.Run("Close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			srv := NewServer(ServerOptions{MaxAssociations: limit})
			ln, stop := listening(t, srv)
			var held []*closeHeldTransport
			for range peers {
				cl, sv := loopbackPair()
				h := newCloseHeldTransport(sv)
				h.armed.Store(true)
				_ = cl.Close()
				select {
				case ln.ch <- h:
					held = append(held, h)
				case <-time.After(time.Minute):
				}
			}
			if n := srv.AbandonedRunning(); n != len(held) || n < limit || n > bound {
				t.Errorf("%d Closes held of %d accepted, want at most %d", n, len(held), bound)
			}
			for _, h := range held {
				h.free()
			}
			synctest.Wait()
			srv.connsMu.Lock()
			open := srv.open
			srv.connsMu.Unlock()
			if open != 0 {
				t.Errorf("%d places held after every Close returned", open)
			}
			stop()
		})
	})
	t.Run("Receive", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			srv := NewServer(ServerOptions{MaxAssociations: limit})
			ln, stop := listening(t, srv)
			d := &deafTransport{hold: make(chan struct{})}
			accepted := 0
			for range peers {
				select {
				case ln.ch <- d:
					accepted++
				case <-time.After(time.Minute):
				}
			}
			if n := srv.AbandonedRunning(); n > bound || accepted < limit {
				t.Errorf("%d Receives held, %d accepted; want at most %d", n, accepted, bound)
			}
			close(d.hold)
			stop()
		})
	})
}

// silentTransport is a connection from addr that sends nothing.
type silentTransport struct {
	Transport
	addr net.Addr
}

func (s silentTransport) RemoteAddr() net.Addr { return s.addr }

// C5: one source that connects and sends no association request holds at
// most its share of the connections: another source associates.
func TestListenAndServe_SilentSourceLeavesRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{MaxAssociations: 4})
		ln, stop := listening(t, srv)
		from := func(tr Transport, host string) Transport {
			return silentTransport{tr, &net.TCPAddr{IP: net.ParseIP(host), Port: 40000}}
		}
		for range 60 {
			_, sv := loopbackPair()
			ln.ch <- from(sv, "192.0.2.1")
			synctest.Wait()
		}
		srv.connsMu.Lock()
		waiting := srv.receiving[sourceKey{host: "192.0.2.1"}]
		srv.connsMu.Unlock()
		if waiting != srv.maxReceiving {
			t.Errorf("%d connections of the silent source wait, want its share %d", waiting, srv.maxReceiving)
		}
		cl, sv := loopbackPair()
		ln.ch <- from(sv, "192.0.2.2")
		c, err := NewClient(t.Context(), cl, DialOptions{})
		if err != nil {
			t.Fatalf("association of another source = %v", err)
		}
		_ = c.Close(context.Background())
		stop()
	})
}

func TestReceivingPerSource(t *testing.T) {
	for _, tc := range []struct{ maxAssoc, perSource, headroom, want int }{
		{-1, 1, 16, 8}, {1, 1, 16, 8}, {4, 3, 16, 8}, {100, 8, 100, 16}, {1000, 8, 128, 16}, {1000, 900, 128, 64},
	} {
		if h, n := openHeadroom(tc.maxAssoc), receivingPerSource(tc.maxAssoc, tc.perSource); h != tc.headroom || n != tc.want {
			t.Errorf("MaxAssociations %d, per source %d: headroom %d, share %d; want %d, %d", tc.maxAssoc, tc.perSource, h, n, tc.headroom, tc.want)
		}
	}
}

// laterAsPanicErr is an error whose As method panics from its nth call on.
type laterAsPanicErr struct {
	calls *atomic.Int32
	n     int32
}

func (laterAsPanicErr) Error() string { return "later" }
func (e laterAsPanicErr) As(any) bool {
	if e.calls.Add(1) >= e.n {
		panic("As")
	}
	return false
}

// C10: whichever call of a method of the handler's error panics, the
// request is answered and the association goes on: none is made outside
// the recover.
func TestServer_HandlerErrorNotWalkedOutsideTheGuard(t *testing.T) {
	for n := int32(1); n <= 10; n++ {
		synctest.Test(t, func(t *testing.T) {
			srv := NewServer(ServerOptions{})
			var calls, asCalls atomic.Int32
			srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
				if calls.Add(1) == 1 {
					return nil, laterAsPanicErr{&asCalls, n}
				}
				return &ServerIdentity{}, nil
			})
			c, served := serveLoopback(t, srv, DialOptions{})
			if _, err := c.Identify(context.Background()); err == nil {
				t.Error("Identify succeeded, want a ServiceError")
			}
			if _, err := c.Identify(context.Background()); err != nil {
				t.Errorf("As panics on call %d: second Identify = %v", n, err)
			}
			_ = c.Close(context.Background())
			_ = waitServe(t, served)
		})
	}
}

// sendStuckTransport is a transport whose Send does not return until hold
// is closed; its Close does.
type sendStuckTransport struct {
	Transport
	hold    chan struct{}
	running *atomic.Int32
}

func (s *sendStuckTransport) Send(context.Context, []byte) error {
	s.running.Add(1)
	defer s.running.Add(-1)
	<-s.hold
	return net.ErrClosed
}

// C5, C6: Send calls that do not return, of an AARE or of the refusal of
// a connection beyond MaxAssociations, are bounded: with every place held
// a connection is refused with nothing sent to it.
func TestServer_HeldSendsBounded(t *testing.T) {
	const limit, peers = 2, 60
	for _, direct := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			srv := NewServer(ServerOptions{MaxAssociations: limit})
			hold := make(chan struct{})
			var running atomic.Int32
			var ln *handOver
			stop := func() {}
			var serves sync.WaitGroup
			if !direct {
				ln, stop = listening(t, srv)
			}
			for range peers {
				cl, sv := loopbackPair()
				tr := &sendStuckTransport{sv, hold, &running}
				if direct {
					serves.Go(func() { _ = srv.Serve(context.Background(), tr) })
				} else {
					ln.ch <- tr
				}
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				if _, err := NewClient(ctx, cl, DialOptions{}); err == nil {
					t.Error("associated over a transport that sends nothing")
				}
				cancel()
			}
			if n := int(running.Load()); n < 1 || n > limit {
				t.Errorf("direct %v: %d Send calls held after %d connections, want at most %d", direct, n, peers, limit)
			}
			close(hold)
			serves.Wait()
			synctest.Wait()
			if n := srv.AbandonedRunning(); n != 0 {
				t.Errorf("AbandonedRunning %d after every Send returned", n)
			}
			stop()
		})
	}
}
