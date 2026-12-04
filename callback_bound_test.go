// SPDX-License-Identifier: MIT

package mms

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Policy 1.8 (CONC-R01, CONC-R02): Close, Abort and Shutdown wait for
// application code only within their bound; an abandoned callback stays
// accounted until it returns; no Variable, provider or Authorizer is
// called after Shutdown returned or Abort was called. The C rows are
// those of otfabric/engineering standards/concurrency.md.

// gate is a callback hold: entered is signalled when the callback is
// first held, and it returns when open is closed.
type gate struct {
	once    sync.Once
	entered chan struct{}
	open    chan struct{}
}

func newGate() *gate { return &gate{entered: make(chan struct{}), open: make(chan struct{})} }

func (g *gate) hold() {
	g.once.Do(func() { close(g.entered) })
	<-g.open
}

// closedObserver holds ObserveConnection(Closed) at its gate.
type closedObserver struct {
	NopMetrics
	g *gate
}

func (o closedObserver) ObserveConnection(ev ConnectionEvent) {
	if ev.State == ConnectionClosed {
		o.g.hold()
	}
}

// C11: Close returns at its context while the Closed observation, which
// started after Close was called, is held. Since v1.18.0 it runs on the
// observation goroutine, not on the reader: the reader has exited (Done is
// closed) and the observation goroutine is the only one left, accounted as
// abandoned until the observer returns. At v1.17.0 the observer held the
// reader, and Done stayed open.
func TestClose_ObserverHeld_ReturnsAtContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		srv := NewServer(ServerOptions{})
		c, served := serveLoopback(t, srv, DialOptions{Metrics: closedObserver{g: g}})

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := c.Close(ctx); err != nil {
			t.Fatalf("Close = %v", err)
		}
		if d := time.Since(start); d != 50*time.Millisecond {
			t.Errorf("Close took %v, its context 50ms", d)
		}
		<-g.entered
		select {
		case <-c.Done():
		default:
			t.Fatal("the reader waits for the held observer")
		}
		if !c.obs.app.holdsAbandoned() {
			t.Error("the held observer is not accounted as abandoned")
		}

		close(g.open)
		<-c.obs.done
		synctest.Wait()
		if c.obs.app.holdsAbandoned() {
			t.Error("the account of the returned observer is not released")
		}
		if n := c.obs.app.abandoned.Load(); n != 1 {
			t.Errorf("abandoned = %d, want 1", n)
		}
		_ = waitServe(t, served)
	})
}

// C4: Close called from the Closed observation (the peer ended the
// association) does not wait for the reader that runs it.
func TestClose_FromClosedObserver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c *Client
		returned := make(chan struct{})
		m := &closeFromObserver{fn: func() {
			// The association is already gone: Close's outcome is the
			// failed Conclude; what matters is that it returns.
			_ = c.Close(context.Background())
			close(returned)
		}}
		srv := NewServer(ServerOptions{})
		var served <-chan error
		c, served = serveLoopback(t, srv, DialOptions{Metrics: m})
		synctest.Wait()
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		select {
		case <-returned:
		case <-time.After(time.Hour):
			t.Fatal("Close from the Closed observation did not return")
		}
		<-c.Done()
		_ = waitServe(t, served)
	})
}

type closeFromObserver struct {
	NopMetrics
	fn func()
}

func (o *closeFromObserver) ObserveConnection(ev ConnectionEvent) {
	if ev.State == ConnectionClosed {
		o.fn()
	}
}

// C1, C11: a receive-side RawHook that blocks holds neither the reader nor
// Close. Since v1.18.0 it runs on the observation goroutine: the response
// it observes completes the request, Close reads the Conclude-Response and
// returns at once, and the hook, running when Close was called, is
// abandoned and accounted until it returns. At v1.17.0 the hook held the
// reader: the Identify never completed and Close ended at its context.
func TestClose_RecvHookHeld_ReturnsAtContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var holdRecv atomic.Bool
		srv := NewServer(ServerOptions{})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			return &ServerIdentity{Vendor: "v"}, nil
		})
		c, served := serveLoopback(t, srv, DialOptions{RawHook: func(dir string, _ []byte) {
			if dir == RawHookRecv && holdRecv.Load() {
				g.hold()
			}
		}})
		holdRecv.Store(true)
		idErr := make(chan error, 1)
		go func() { _, err := c.Identify(context.Background()); idErr <- err }()
		<-g.entered // the hook holds the Identify-Response's observation
		if err := <-idErr; err != nil {
			t.Fatalf("Identify = %v while its response's observation is held", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := c.Close(ctx); err != nil {
			t.Fatalf("Close = %v", err)
		}
		if d := time.Since(start); d != 0 {
			t.Errorf("Close took %v; it does not wait for the hook", d)
		}
		<-c.Done()
		if !c.obs.app.holdsAbandoned() {
			t.Error("the held hook is not accounted as abandoned")
		}
		close(g.open)
		<-c.obs.done
		_ = waitServe(t, served)
	})
}

// gatedLog holds the record with message msg at its gate.
type gatedLog struct {
	msg string
	g   *gate
}

func (h *gatedLog) Enabled(context.Context, slog.Level) bool { return true }

func (h *gatedLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message == h.msg {
		h.g.hold()
	}
	return nil
}
func (h *gatedLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *gatedLog) WithGroup(string) slog.Handler      { return h }

// C11: the application's slog.Handler is application code. Since v1.18.0
// the records the reader logs go through the observation queue: a handler
// that holds one holds neither the reader (Done is closed) nor Close past
// its context; it is abandoned and accounted. At v1.17.0 the handler held
// the reader.
func TestClose_LoggerHoldsReader_ReturnsAtContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		srv := NewServer(ServerOptions{})
		c, served := serveLoopback(t, srv, DialOptions{
			Logger: slog.New(&gatedLog{msg: "mms: association ended by peer", g: g}),
		})
		synctest.Wait()
		// The server ends the association; the reader logs it.
		if err := srv.Connections()[0].Abort(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-g.entered
		synctest.Wait() // the reader has ended, unless the handler holds it
		select {
		case <-c.Done():
		default:
			t.Fatal("the held log handler holds the reader")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		_ = c.Close(ctx) // the association is gone: the Conclude fails
		if d := time.Since(start); d != 0 {
			t.Errorf("Close took %v; it does not wait for the held handler", d)
		}
		if !c.obs.app.holdsAbandoned() {
			t.Error("the held log handler is not accounted as abandoned")
		}
		close(g.open)
		<-c.obs.done
		_ = waitServe(t, served)
	})
}

// C11, C1: with a report queue, Close from another goroutine while the
// handler is held joins the reader (library work) and abandons only the
// handler, which stays accounted until it returns.
func TestClose_QueuedHandlerHeld_JoinsReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{ReportQueue: ReportQueueOptions{Length: 1}})
		c.OnInformationReport(func(*InformationReportIndication) { g.hold() })
		synctest.Wait()
		sendReports(t, srv, 1)
		<-g.entered

		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close = %v", err)
		}
		select {
		case <-c.Done():
		default:
			t.Fatal("Close returned without joining the reader")
		}
		if !c.deliveryApp.holdsAbandoned() {
			t.Error("the held handler is not accounted as abandoned")
		}
		close(g.open)
		<-c.reports.done
		if c.deliveryApp.holdsAbandoned() {
			t.Error("the account of the returned handler is not released")
		}
		_ = waitServe(t, served)
	})
}

// C4: Abort called from a goroutine that the inline report handler waits
// for returns: Abort does not wait for the handler that was running when
// it was called, without knowing which goroutine called it.
func TestAbort_FromGoroutineOfInlineHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{})
		aborted := make(chan error, 1)
		c.OnInformationReport(func(*InformationReportIndication) {
			done := make(chan error, 1)
			go func() { done <- c.Abort(context.Background()) }()
			aborted <- <-done
		})
		synctest.Wait()
		sendReports(t, srv, 1)
		if err := <-aborted; err != nil {
			t.Fatalf("Abort = %v", err)
		}
		<-c.Done()
		_ = waitServe(t, served)
	})
}

// C4 (MMS-6): Abort and Close called from the send-side RawHook complete:
// the hook runs without the write slot held, so they do not wait for it.
func TestRawHookSend_AbortOrCloseFromHook(t *testing.T) {
	for _, call := range []string{"Abort", "Close"} {
		t.Run(call, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewServer(ServerOptions{})
				srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
					return &ServerIdentity{Vendor: "v"}, nil
				})
				var c *Client
				var armed atomic.Bool
				ended := make(chan error, 1)
				hook := func(dir string, _ []byte) {
					// The hook sees the PDUs of the Abort or Close it
					// calls too: only the first call acts.
					if dir != RawHookSend || !armed.CompareAndSwap(true, false) {
						return
					}
					ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
					defer cancel()
					if call == "Abort" {
						ended <- c.Abort(ctx)
					} else {
						ended <- c.Close(ctx)
					}
				}
				var served <-chan error
				c, served = serveLoopback(t, srv, DialOptions{RawHook: hook})
				armed.Store(true)
				// The hook runs after the write: the request is on the wire,
				// and its response may complete it before the hook's call
				// fails the outstanding requests.
				if _, err := c.Identify(context.Background()); err != nil && !errors.Is(err, ErrClosed) {
					t.Errorf("Identify = %v, want its result or ErrClosed (%s from the hook ended the client)", err, call)
				}
				if err := <-ended; err != nil {
					t.Errorf("%s from the hook = %v", call, err)
				}
				<-c.Done()
				_ = waitServe(t, served)
			})
		})
	}
}

// C1 (MMS-6): a send-side RawHook that blocks holds no request. Since
// v1.18.0 it runs on the observation goroutine: the request whose
// observation it holds completes, so do later requests, and Abort from
// another goroutine completes. At v1.17.0 the held request failed at its
// context.
func TestRawHookSend_HeldHookHoldsOnlyItsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		srv := NewServer(ServerOptions{})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			return &ServerIdentity{Vendor: "v"}, nil
		})
		var armed atomic.Bool
		c, served := serveLoopback(t, srv, DialOptions{RawHook: func(dir string, _ []byte) {
			if dir == RawHookSend && armed.CompareAndSwap(true, false) {
				g.hold()
			}
		}})
		armed.Store(true)
		idErr := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			_, err := c.Identify(ctx)
			idErr <- err
		}()
		<-g.entered

		if err := <-idErr; err != nil {
			t.Errorf("Identify whose observation is held = %v", err)
		}
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatalf("second Identify = %v", err)
		}
		if err := c.Abort(context.Background()); err != nil {
			t.Errorf("Abort = %v", err)
		}
		close(g.open)
		<-c.Done()
		<-c.obs.done
		_ = waitServe(t, served)
	})
}

// The send-side RawHook owns a copy of the payload: what it does with its
// argument does not change the exchange.
func TestRawHookSend_OwnedCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			return &ServerIdentity{Vendor: "v"}, nil
		})
		var mu sync.Mutex
		var sent [][]byte
		c, served := serveLoopback(t, srv, DialOptions{RawHook: func(dir string, raw []byte) {
			if dir != RawHookSend {
				return
			}
			mu.Lock()
			sent = append(sent, bytes.Clone(raw))
			mu.Unlock()
			clear(raw)
		}})
		id, err := c.Identify(context.Background())
		if err != nil || id.Vendor != "v" {
			t.Fatalf("Identify = %+v, %v (the hook changed the PDU on the wire)", id, err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close = %v", err)
		}
		mu.Lock()
		n := len(sent)
		mu.Unlock()
		if n < 3 { // association, Identify, Conclude
			t.Errorf("hook saw %d sends, want at least 3", n)
		}
		_ = waitServe(t, served)
	})
}

// writeServer serves domain LD with variables a and b whose Write calls
// write; it records the variables written.
func writeServer(t *testing.T, write func(ctx context.Context, item string) error) (*Server, func() []string) {
	t.Helper()
	srv := NewServer(ServerOptions{})
	if err := srv.RegisterDomain("LD"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var written []string
	for _, item := range []string{"a", "b"} {
		if err := srv.RegisterVariable(Variable{
			Name:     ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: ItemID(item)},
			TypeSpec: TypeSpec{Type: ValueTypeInteger, Size: 32},
			Read:     func(context.Context) (*Value, error) { return NewInteger(0), nil },
			Write: func(ctx context.Context, _ *Value) error {
				mu.Lock()
				written = append(written, item)
				mu.Unlock()
				return write(ctx, item)
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), written...)
	}
}

func writeAB(c *Client) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := c.WriteVariables(context.Background(), []VariableSpec{
			{Name: ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "a"}},
			{Name: ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "b"}},
		}, []*Value{NewInteger(1), NewInteger(2)})
		done <- err
	}()
	return done
}

// C7, C11 (MMS-4): Shutdown returns at its context while the first Write
// callback of a two-variable Write is held. The callback's context is
// cancelled with cause ErrServerClosed, the second variable is never
// written, and the association keeps its slot until the callback returns.
func TestShutdown_HeldWrite_NoWriteAfterShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var cbCtx context.Context
		srv, written := writeServer(t, func(ctx context.Context, item string) error {
			if item == "a" {
				cbCtx = ctx
				g.hold()
			}
			return nil
		})
		c, served := serveLoopback(t, srv, DialOptions{})
		wErr := writeAB(c)
		<-g.entered

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
		}
		if cause := context.Cause(cbCtx); !errors.Is(cause, ErrServerClosed) {
			t.Errorf("callback context cause after Shutdown = %v, want ErrServerClosed", cause)
		}
		if n := srv.abandoned.Load(); n != 1 {
			t.Errorf("abandoned = %d, want 1", n)
		}
		srv.connsMu.RLock()
		slots := srv.associations
		srv.connsMu.RUnlock()
		if slots != 1 {
			t.Errorf("association slots held = %d, want 1 while the callback runs", slots)
		}

		close(g.open)
		if err := waitServe(t, served); err == nil {
			t.Error("Serve of the shut-down association returned nil")
		}
		if got := written(); len(got) != 1 || got[0] != "a" {
			t.Errorf("written %v, want [a]: no Write callback after Shutdown returned", got)
		}
		srv.connsMu.RLock()
		slots = srv.associations
		srv.connsMu.RUnlock()
		if slots != 0 {
			t.Errorf("association slots held = %d after the callback returned", slots)
		}
		if err := <-wErr; err == nil {
			t.Error("Write of the shut-down association succeeded")
		}
	})
}

// C7 (MMS-4): after ServerConn.Abort, the held Write callback's
// association calls no further Write callback, and the callback's context
// ends with cause ErrServerConnClosed.
func TestAbort_HeldWrite_NoWriteAfterAbort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var cbCtx context.Context
		srv, written := writeServer(t, func(ctx context.Context, item string) error {
			if item == "a" {
				cbCtx = ctx
				g.hold()
			}
			return nil
		})
		c, served := serveLoopback(t, srv, DialOptions{})
		wErr := writeAB(c)
		<-g.entered

		if err := srv.Connections()[0].Abort(context.Background()); err != nil {
			t.Fatalf("Abort = %v", err)
		}
		if cause := context.Cause(cbCtx); !errors.Is(cause, ErrServerConnClosed) {
			t.Errorf("callback context cause after Abort = %v, want ErrServerConnClosed", cause)
		}
		close(g.open)
		_ = waitServe(t, served)
		if got := written(); len(got) != 1 || got[0] != "a" {
			t.Errorf("written %v, want [a]", got)
		}
		if err := <-wErr; err == nil {
			t.Error("Write of the aborted association succeeded")
		}
	})
}

// C7 (MMS-4): a two-variable Read calls no further Read callback after
// Shutdown returned.
func TestShutdown_HeldRead_NoReadAfterShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var reads atomic.Int32
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		for _, item := range []string{"a", "b"} {
			if err := srv.RegisterVariable(Variable{
				Name:     ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: ItemID(item)},
				TypeSpec: TypeSpec{Type: ValueTypeInteger, Size: 32},
				Read: func(context.Context) (*Value, error) {
					reads.Add(1)
					if item == "a" {
						g.hold()
					}
					return NewInteger(0), nil
				},
			}); err != nil {
				t.Fatal(err)
			}
		}
		c, served := serveLoopback(t, srv, DialOptions{})
		rErr := make(chan error, 1)
		go func() {
			_, err := c.ReadMultiple(context.Background(), []ObjectName{
				{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "a"},
				{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "b"},
			})
			rErr <- err
		}()
		<-g.entered
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
		}
		close(g.open)
		_ = waitServe(t, served)
		if n := reads.Load(); n != 1 {
			t.Errorf("%d Read callbacks, want 1", n)
		}
		if err := <-rErr; err == nil {
			t.Error("Read of the shut-down association succeeded")
		}
	})
}

// C7 (MMS-4): the Authorizer's context ends when Shutdown stops waiting
// for it, as its documentation says.
func TestShutdown_CancelsAuthorizerContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var authCtx context.Context
		srv := NewServer(ServerOptions{Authorize: func(ctx context.Context, _ AuthorizationRequest) error {
			authCtx = ctx
			g.hold()
			return nil
		}})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			t.Error("Identify called after its decision context ended")
			return &ServerIdentity{}, nil
		})
		c, served := serveLoopback(t, srv, DialOptions{})
		idErr := make(chan error, 1)
		go func() { _, err := c.Identify(context.Background()); idErr <- err }()
		<-g.entered
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
		}
		if authCtx.Err() == nil {
			t.Error("the Authorizer's context did not end with Shutdown")
		}
		close(g.open)
		_ = waitServe(t, served)
		if err := <-idErr; err == nil {
			t.Error("Identify of the shut-down association succeeded")
		}
	})
}

// heldCloseListener is a TransportListener whose Close holds at its gate,
// as transport/iso's Close waits for a handshake callback.
type heldCloseListener struct {
	*chanListener
	g *gate
}

func (l *heldCloseListener) Close() error {
	err := l.chanListener.Close()
	l.g.hold()
	return err
}

// C11 (MMS-2): Shutdown does not wait past its context for a listener
// whose Close waits for application code; the wait is counted.
func TestShutdown_ListenerCloseHeld_ReturnsAtContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		srv := NewServer(ServerOptions{})
		ln := &heldCloseListener{chanListener: newChanListener(), g: g}
		lsErr := make(chan error, 1)
		go func() { lsErr <- srv.ListenAndServe(context.Background(), ln) }()
		synctest.Wait()

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
		}
		if d := time.Since(start); d != 50*time.Millisecond {
			t.Errorf("Shutdown took %v, its context 50ms", d)
		}
		if n := srv.abandoned.Load(); n != 1 {
			t.Errorf("abandoned = %d, want 1", n)
		}
		close(g.open)
		if err := <-lsErr; !errors.Is(err, ErrServerClosed) {
			t.Errorf("ListenAndServe = %v, want ErrServerClosed", err)
		}
	})
}

// A second abandon of the same operation reports it still running and
// counts it once; a mark of an operation that returned abandons nothing.
func TestAppAccount_Abandon(t *testing.T) {
	var a appAccount
	if a.mark() != 0 || a.abandon(0) {
		t.Fatal("an idle account has a running operation")
	}
	a.enter()
	m := a.mark()
	first := a.abandon(m)
	again := a.abandon(m)
	if !first || !again {
		t.Fatalf("abandon = %v, then %v; want true twice while it runs", first, again)
	}
	if n := a.abandoned.Load(); n != 1 {
		t.Errorf("abandoned = %d, want 1", n)
	}
	a.leave()
	if a.holdsAbandoned() || a.abandon(m) {
		t.Error("the returned operation is still accounted")
	}
	a.enter() // another operation
	if a.abandon(m) {
		t.Error("the mark of a returned operation abandoned the next one")
	}
	a.leave()
}

// The accounted logger passes every handler method through and counts
// the calls in flight.
func TestAccountedHandler(t *testing.T) {
	var logs logAccount
	var buf bytes.Buffer
	h := accountedHandler{h: slog.NewTextHandler(&buf, nil), a: &logs}
	slog.New(h).WithGroup("g").With("k", "v").Info("m")
	if got := buf.String(); !bytes.Contains([]byte(got), []byte("g.k=v")) {
		t.Errorf("record = %q", got)
	}
	if n := logs.inflight.Load(); n != 0 {
		t.Errorf("%d calls in flight after they returned", n)
	}
}

// A request dispatched after ServerConn.Abort was called runs no
// application code (the transport may still deliver a request read
// before the close).
func TestHandler_RequestAfterAbort(t *testing.T) {
	srv := NewServer(ServerOptions{})
	srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
		t.Error("Identify handler called after Abort")
		return &ServerIdentity{}, nil
	})
	sc := &ServerConn{busy: make(chan struct{}, 1)}
	sc.aborted.Store(true)
	ctx := context.WithValue(context.Background(), serverConnCtxKey{}, sc)
	_, _, _, err := srv.handler(sc, srv.logger)(ctx, 1, 2, nil) // Identify
	if !errors.Is(err, ErrServerConnClosed) {
		t.Errorf("handler = %v, want ErrServerConnClosed", err)
	}
}

// C7 (MMS-4): a Write with alternate access reads the variable from the
// application first; when Shutdown ends meanwhile, the Write callback is
// not called.
func TestShutdown_HeldAlternateAccessRead_NoWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var wrote atomic.Bool
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		name := ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "s"}
		if err := srv.RegisterVariable(Variable{
			Name: name,
			TypeSpec: TypeSpec{Type: ValueTypeStructure, Elements: []TypeSpecElement{
				{Name: "a", Type: TypeSpec{Type: ValueTypeInteger, Size: 32}},
				{Name: "b", Type: TypeSpec{Type: ValueTypeInteger, Size: 32}},
			}},
			Read: func(context.Context) (*Value, error) {
				g.hold()
				return NewStructure([]*Value{NewInteger(1), NewInteger(2)}), nil
			},
			Write: func(context.Context, *Value) error {
				wrote.Store(true)
				return nil
			},
		}); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{})
		wErr := make(chan error, 1)
		go func() { wErr <- c.WriteComponent(context.Background(), name, "b", NewInteger(3)) }()
		<-g.entered
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
		}
		close(g.open)
		_ = waitServe(t, served)
		if wrote.Load() {
			t.Error("Write callback called after Shutdown returned")
		}
		if err := <-wErr; err == nil {
			t.Error("WriteComponent of the shut-down association succeeded")
		}
	})
}

// heldOpenFiles holds FileProvider.Open at its gate and counts the reads.
type heldOpenFiles struct {
	*memFileProvider
	g      *gate
	reads  atomic.Int32
	closed atomic.Int32
}

func (p *heldOpenFiles) Open(ctx context.Context, path string) (FileHandle, FileAttributes, error) {
	p.g.hold()
	return p.memFileProvider.Open(ctx, path)
}

func (p *heldOpenFiles) Read(ctx context.Context, h FileHandle, n int) ([]byte, bool, error) {
	p.reads.Add(1)
	return p.memFileProvider.Read(ctx, h, n)
}

func (p *heldOpenFiles) Close(ctx context.Context, h FileHandle) error {
	p.closed.Add(1)
	return p.memFileProvider.Close(ctx, h)
}

// C7 (MMS-4): a FileOpen with an initial position reads the file up to it
// through the provider; when Shutdown ends while Open is held, no Read
// follows, and the opened handle is closed.
func TestShutdown_HeldFileOpen_NoReadAfterShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		files := &heldOpenFiles{memFileProvider: newMemFileProvider(), g: newGate()}
		files.addFile("f", make([]byte, 100))
		srv := NewServer(ServerOptions{FileProvider: files})
		c, served := serveLoopback(t, srv, DialOptions{})
		oErr := make(chan error, 1)
		go func() {
			_, err := c.FileOpen(context.Background(), "f", FileOpenOptions{InitialPosition: 10})
			oErr <- err
		}()
		<-files.g.entered
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
		}
		close(files.g.open)
		_ = waitServe(t, served)
		if n := files.reads.Load(); n != 0 {
			t.Errorf("%d FileProvider.Read calls after Shutdown returned", n)
		}
		if n := files.closed.Load(); n != 1 {
			t.Errorf("%d FileProvider.Close calls, want 1 for the opened handle", n)
		}
		if err := <-oErr; err == nil {
			t.Error("FileOpen of the shut-down association succeeded")
		}
	})
}
