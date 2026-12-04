// SPDX-License-Identifier: MIT

package mms

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-mms/internal/isostack"
)

// Callback isolation (otfabric/engineering standards/concurrency.md,
// rows C1 to C12): the observation queue of the client, the file handles
// closed at the end of an association, the rendering of panic values,
// Shutdown from a handler, and the bounded wait of ListenAndServe.

// recvWithin fails the test when ch does not deliver within d (real time).
func recvWithin[T any](t *testing.T, ch <-chan T, d time.Duration, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(d):
		t.Fatalf("%s did not happen within %v", what, d)
		var zero T
		return zero
	}
}

// identifyServer answers Identify and has domain LD with variable v.
func identifyServer(t *testing.T) *Server {
	t.Helper()
	return reentryServer(t, func(context.Context) (*Value, error) { return NewInteger(1), nil })
}

// Without a Metrics, the reader's exit runs no application code: Close
// joins the reader also past its context, so Done is closed when Close
// returns. Before, the exit ran the ConnectionClosed observation of the
// no-op Metrics as accounted application code, and a Close whose context
// had ended could abandon it and return before Done was closed
// (TestCloseWithTimeout failed now and then under -race).
func TestClose_NoMetrics_ReaderExitIsLibraryWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, entered, release := heldServer(t)
		c, served := serveLoopback(t, srv, DialOptions{})
		errCh := readAsync(context.Background(), c)
		<-entered
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := c.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close = %v, want DeadlineExceeded", err)
		}
		select {
		case <-c.Done():
		default:
			t.Fatal("association still open after Close returned")
		}
		if seq := c.readerApp.state.Load() >> appSeqShift; seq != 0 {
			t.Errorf("the reader ran %d application operations, want 0 (no callback is configured)", seq)
		}
		if err := <-errCh; !errors.Is(err, ErrClosed) {
			t.Errorf("request = %v, want ErrClosed", err)
		}
		release()
		_ = waitServe(t, served)
	})
}

// lockProbeFiles records, in each Close at the end of the association,
// whether the association's file table was free.
type lockProbeFiles struct {
	*memFileProvider
	srv     *Server
	mu      sync.Mutex
	closed  int
	tableIn []bool // TryLock of the table succeeded, per Close
	exit    bool   // the first Close calls runtime.Goexit
}

func (p *lockProbeFiles) Close(ctx context.Context, h FileHandle) error {
	free := false
	if conns := p.srv.Connections(); len(conns) == 1 {
		if conns[0].frsmTable.mu.TryLock() {
			conns[0].frsmTable.mu.Unlock()
			free = true
		}
	}
	p.mu.Lock()
	p.closed++
	first := p.closed == 1
	p.tableIn = append(p.tableIn, free)
	p.mu.Unlock()
	if first && p.exit {
		runtime.Goexit()
	}
	return p.memFileProvider.Close(ctx, h)
}

func (p *lockProbeFiles) result() (int, []bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed, append([]bool(nil), p.tableIn...)
}

// C1, requirement 1 (MMS-10): the FileProvider.Close calls for the handles
// still open at the end of an association run with no lock of the
// association's file table held.
func TestFileCloseAtEnd_NotUnderTableLock(t *testing.T) {
	files := &lockProbeFiles{memFileProvider: newMemFileProvider()}
	files.addFile("f", []byte("data"))
	srv := NewServer(ServerOptions{FileProvider: files})
	files.srv = srv
	c, served := serveLoopback(t, srv, DialOptions{})
	ctx := ctx5s(t)
	for range 2 {
		if _, err := c.FileOpen(ctx, "f"); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	_ = waitServe(t, served)
	n, free := files.result()
	if n != 2 {
		t.Fatalf("%d handles closed, want 2", n)
	}
	for i, ok := range free {
		if !ok {
			t.Errorf("FileProvider.Close %d ran with the file table locked", i+1)
		}
	}
}

// C10 (MMS-10): a FileProvider.Close at the end of an association that
// calls runtime.Goexit does not keep the other handles open, and the
// association is still unregistered and its slot given back.
func TestFileCloseAtEnd_GoexitClosesTheRest(t *testing.T) {
	files := &lockProbeFiles{memFileProvider: newMemFileProvider(), exit: true}
	files.addFile("f", []byte("data"))
	srv := NewServer(ServerOptions{FileProvider: files, MaxAssociations: 1})
	files.srv = srv
	clientConn, out := startServe(t, srv)
	c, err := NewClient(context.Background(), clientConn, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := ctx5s(t)
	for range 3 {
		if _, err := c.FileOpen(ctx, "f"); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	if o := waitOutcome(t, out); o.returned {
		t.Fatalf("Serve returned %v, want its goroutine ended by runtime.Goexit", o.err)
	}
	if n, _ := files.result(); n != 3 {
		t.Errorf("%d handles closed, want 3: a Goexit in one Close kept the others open", n)
	}
	if conns := srv.Connections(); len(conns) != 0 {
		t.Errorf("Connections() = %d after the association ended, want 0", len(conns))
	}
	// The slot is free: a new association is accepted.
	c2, served := serveLoopback(t, srv, DialOptions{})
	if err := c2.Close(ctx); err != nil {
		t.Errorf("Close of the next association = %v", err)
	}
	_ = waitServe(t, served)
}

// appPanicValue is a panic value of an application type: its methods are
// application code and must not be called by the library.
type appPanicValue struct{ called *atomic.Bool }

func (v appPanicValue) Error() string  { v.called.Store(true); return "app panic" }
func (v appPanicValue) String() string { v.called.Store(true); return "app panic" }

// C10, logging: a callback that panics with a value of an application
// type is logged and reported without calling a method of that value
// (String, Error and LogValue are application code; one that blocks
// would hold the goroutine that logs it).
func TestCallbackPanicValue_NotFormatted(t *testing.T) {
	var called atomic.Bool
	var logs lockedBuffer
	srv := reentryServer(t, func(context.Context) (*Value, error) {
		panic(appPanicValue{called: &called})
	})
	srv.logger = logs.logger().With("role", RoleServer.String())
	c, served := serveLoopback(t, srv, DialOptions{})
	if _, err := c.Read(ctx5s(t), heldVar); err == nil {
		t.Fatal("Read of a callback that panicked succeeded")
	}
	if err := c.Close(ctx5s(t)); err != nil {
		t.Fatal(err)
	}
	_ = waitServe(t, served)
	if called.Load() {
		t.Error("a method of the application's panic value was called")
	}
	if out := logs.String(); !strings.Contains(out, "panic value of type mms.appPanicValue") {
		t.Errorf("log does not name the panic value's type:\n%s", out)
	}
}

// --- The observation queue (DialOptions.ObservationQueue) ---

// obsDial dials srv with an observation queue of length n.
func obsDial(t *testing.T, srv *Server, n int, opts DialOptions) (*Client, <-chan error) {
	t.Helper()
	opts.ObservationQueue.Length = n
	return serveLoopback(t, srv, opts)
}

// C1: with an observation queue, a RawHook that blocks holds no response:
// requests complete while it is held in either direction. Close called
// while it is held does not wait for it (C4/C11), Done is closed, and the
// hook stays accounted as abandoned until it returns.
func TestObservationQueue_HeldRawHookHoldsNoResponse(t *testing.T) {
	for _, dir := range []string{RawHookRecv, RawHookSend} {
		t.Run(dir, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGate()
				var arm atomic.Bool
				c, served := obsDial(t, identifyServer(t), 8, DialOptions{RawHook: func(d string, _ []byte) {
					if d == dir && arm.Load() {
						g.hold()
					}
				}})
				arm.Store(true)
				for i := range 3 {
					if _, err := c.Identify(context.Background()); err != nil {
						t.Fatalf("Identify %d while the RawHook is held: %v", i, err)
					}
				}
				<-g.entered
				if err := c.Close(context.Background()); err != nil {
					t.Fatalf("Close = %v", err)
				}
				select {
				case <-c.Done():
				default:
					t.Fatal("Done not closed after Close returned")
				}
				if !c.obs.app.holdsAbandoned() {
					t.Error("the held hook is not accounted as abandoned")
				}
				close(g.open)
				<-c.obs.done
				if c.obs.app.holdsAbandoned() {
					t.Error("the account of the returned hook is not released")
				}
				if st := c.ObservationStats(); st.Dropped == 0 {
					t.Errorf("ObservationStats = %+v: the observations queued after Close stopped waiting were not dropped", st)
				}
				_ = waitServe(t, served)
			})
		})
	}
}

// C8, C11: with an observation queue, a ConnectionClosed observation that
// blocks does not keep Done open, and Close returns at its context; the
// observation is delivered and its account released when it returns.
func TestObservationQueue_HeldClosedObserver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		c, served := obsDial(t, identifyServer(t), 4, DialOptions{Metrics: closedObserver{g: g}})
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := c.Close(ctx); err != nil {
			t.Fatalf("Close = %v", err)
		}
		if d := time.Since(start); d != 50*time.Millisecond {
			t.Errorf("Close took %v, want its context (50ms) waiting for the held observation", d)
		}
		select {
		case <-c.Done():
		default:
			t.Fatal("Done held by the ConnectionClosed observation")
		}
		<-g.entered
		if !c.obs.app.holdsAbandoned() {
			t.Error("the held observation is not accounted as abandoned")
		}
		close(g.open)
		<-c.obs.done
		if st := c.ObservationStats(); st.Delivered == 0 {
			t.Errorf("ObservationStats = %+v, want the Closed observation delivered", st)
		}
		_ = waitServe(t, served)
	})
}

// heldDrops holds every ReportDroppedEvent at its gate.
type heldDrops struct {
	NopMetrics
	g *gate
}

func (d heldDrops) ObserveReportDropped(ReportDroppedEvent) { d.g.hold() }

// C8: with an observation queue, a ReportDropObserver that blocks holds
// neither the reader nor the report queue: responses are read.
func TestObservationQueue_HeldDropObserver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		sink := newReportSink()
		srv, c := queueClient(t, DialOptions{
			ReportQueue:      ReportQueueOptions{Length: 1},
			ObservationQueue: ObservationQueueOptions{Length: 4},
			Metrics:          heldDrops{g: g},
		}, sink)
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			return &ServerIdentity{Vendor: "v"}, nil
		})
		sendReports(t, srv, 1, 2, 3) // 1 in the handler, 2 queued, 3 dropped
		<-g.entered
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatalf("Identify while the drop observer is held: %v", err)
		}
		close(sink.gate)
		close(g.open)
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close = %v", err)
		}
	})
}

// gatedEnabled holds Enabled and Handle at its gate once armed.
type gatedEnabled struct {
	arm *atomic.Bool
	g   *gate
	on  string // "Enabled" or "Handle"
}

func (h gatedEnabled) Enabled(context.Context, slog.Level) bool {
	if h.on == "Enabled" && h.arm.Load() {
		h.g.hold()
	}
	return true
}

func (h gatedEnabled) Handle(context.Context, slog.Record) error {
	if h.on == "Handle" && h.arm.Load() {
		h.g.hold()
	}
	return nil
}
func (h gatedEnabled) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h gatedEnabled) WithGroup(string) slog.Handler      { return h }

// Logging isolation: with an observation queue, a slog.Handler whose
// Enabled or Handle blocks does not hold the reader: the records the
// reader logs when the peer ends the association are queued, Done is
// closed, and Close of the ended association returns.
func TestObservationQueue_HeldLogHandler(t *testing.T) {
	for _, on := range []string{"Enabled", "Handle"} {
		t.Run(on, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGate()
				var arm atomic.Bool
				srv := identifyServer(t)
				c, served := obsDial(t, srv, 16, DialOptions{
					Logger: slog.New(gatedEnabled{arm: &arm, g: g, on: on}),
				})
				synctest.Wait()
				arm.Store(true)
				if err := srv.Connections()[0].Abort(context.Background()); err != nil {
					t.Fatalf("server Abort: %v", err)
				}
				<-c.Done()
				<-g.entered
				arm.Store(false) // Close logs on the calling goroutine
				_ = c.Close(context.Background())
				close(g.open)
				<-c.obs.done
				_ = waitServe(t, served)
			})
		})
	}
}

// C4: with an observation queue, a RawHook may call Close: Close does not
// wait for the hook it is called from.
func TestObservationQueue_CloseFromRawHook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var arm atomic.Bool
		closed := make(chan error, 1)
		var c *Client
		var once sync.Once
		c, served := obsDial(t, identifyServer(t), 8, DialOptions{RawHook: func(d string, _ []byte) {
			if d == RawHookRecv && arm.Load() {
				once.Do(func() { closed <- c.Close(context.Background()) })
			}
		}})
		arm.Store(true)
		_, _ = c.Identify(context.Background())
		synctest.Wait()
		if err := <-closed; err != nil {
			t.Errorf("Close from the RawHook = %v", err)
		}
		<-c.Done()
		<-c.obs.done
		_ = waitServe(t, served)
	})
}

// C10: with an observation queue, a RawHook that calls runtime.Goexit or
// panics ends neither the association nor the delivery: Goexit is
// counted, the delivery goroutine restarted, later observations are
// delivered in order.
func TestObservationQueue_GoexitAndPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n atomic.Int32
		var arm atomic.Bool
		c, served := obsDial(t, identifyServer(t), 16, DialOptions{
			Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
			RawHook: func(string, []byte) {
				if !arm.Load() {
					return
				}
				switch n.Add(1) {
				case 1:
					runtime.Goexit()
				case 2:
					panic("hook")
				}
			},
		})
		arm.Store(true)
		for i := range 3 {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatalf("Identify %d: %v", i, err)
			}
		}
		synctest.Wait()
		st := c.ObservationStats()
		if st.Exited != 1 {
			t.Errorf("Exited = %d, want 1", st.Exited)
		}
		if got := n.Load(); got != 6 {
			t.Errorf("the hook saw %d PDUs, want 6 (3 requests, 3 responses)", got)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close = %v", err)
		}
		<-c.obs.done
		_ = waitServe(t, served)
	})
}

// C5: a full observation queue drops, counted, and holds nobody.
func TestObservationQueue_FullDropsCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var arm atomic.Bool
		c, served := obsDial(t, identifyServer(t), 1, DialOptions{
			RawHook: func(string, []byte) {
				if arm.Load() {
					g.hold()
				}
			},
		})
		arm.Store(true)
		for i := range 3 {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatalf("Identify %d with the queue full: %v", i, err)
			}
		}
		<-g.entered
		synctest.Wait() // every observation is held, queued or dropped
		c.obs.mu.Lock()
		queued := len(c.obs.items)
		c.obs.mu.Unlock()
		// How many are dropped depends on when the delivery goroutine
		// took the first observation; the queue holds at most one.
		if st := c.ObservationStats(); queued > 1 || st.Delivered != 0 || st.Dropped != uint64(5-queued) {
			t.Errorf("ObservationStats = %+v with %d queued, want 1 held, at most 1 queued, the rest of the 6 PDUs dropped", st, queued)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Errorf("Close = %v", err)
		}
		close(g.open)
		<-c.obs.done
		_ = waitServe(t, served)
	})
}

// The ConnectionClosed observation is never dropped for a full queue.
func TestObservationQueue_ClosedObservationHasItsPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newObsQueue(1, slog.New(discardHandler{}))
		var got []string
		q.put(func() { got = append(got, "a") }, 0)
		if q.put(func() { got = append(got, "b") }, 0) {
			t.Fatal("a full queue took an observation")
		}
		q.finish(func() { got = append(got, "closed") })
		if q.put(func() { got = append(got, "late") }, 0) {
			t.Fatal("the queue took an observation after its last")
		}
		go q.deliver()
		<-q.done
		if strings.Join(got, ",") != "a,closed" {
			t.Errorf("delivered %v, want [a closed]", got)
		}
		if d := q.dropped.Load(); d != 2 {
			t.Errorf("dropped = %d, want 2", d)
		}
	})
}

// LogLevel: records below it are not queued and the handler is not asked.
func TestObservationQueue_LogLevel(t *testing.T) {
	q := newObsQueue(4, slog.New(discardHandler{}))
	h := queuedHandler{h: slog.NewTextHandler(&bytes.Buffer{}, nil), q: q, level: slog.LevelWarn}
	if h.Enabled(context.Background(), slog.LevelInfo) {
		t.Error("Info enabled at LogLevel Warn")
	}
	if !h.Enabled(context.Background(), slog.LevelWarn) {
		t.Error("Warn not enabled at LogLevel Warn")
	}
	g := h.WithGroup("g").WithAttrs([]slog.Attr{slog.String("k", "v")})
	if _, ok := g.(queuedHandler); !ok {
		t.Errorf("WithGroup/WithAttrs = %T, want queuedHandler", g)
	}
}

// panicHandler panics in Handle.
type panicHandler struct{ slog.Handler }

func (panicHandler) Handle(context.Context, slog.Record) error { panic("handler") }

// A log handler that panics on the delivery goroutine is counted as
// dropped; delivery goes on.
func TestObservationQueue_PanickingLogHandler(t *testing.T) {
	q := newObsQueue(4, slog.New(discardHandler{}))
	h := queuedHandler{h: panicHandler{slog.NewTextHandler(&bytes.Buffer{}, nil)}, q: q}
	slog.New(h).Warn("x")
	delivered := false
	q.put(func() { delivered = true }, 0)
	q.finish(nil)
	q.deliver()
	if !delivered || q.dropped.Load() != 1 {
		t.Errorf("delivered = %v, dropped = %d; want true, 1", delivered, q.dropped.Load())
	}
}

// With an observation queue, the records the reader logs keep the
// client's attributes: the role and, over a network transport, the
// remote address.
func TestObservationQueue_LogRecordsKeepClientAttributes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf lockedBuffer
		srv := identifyServer(t)
		clientConn, serverConn := loopbackPair()
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), serverConn) }()
		c, err := NewClient(context.Background(), addrTransport{clientConn}, DialOptions{
			Logger:           slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
			ObservationQueue: ObservationQueueOptions{Length: 16, LogLevel: slog.LevelDebug},
		})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // the association is registered
		if err := srv.Connections()[0].Abort(context.Background()); err != nil {
			t.Fatalf("server Abort: %v", err)
		}
		<-c.Done()
		_ = c.Close(context.Background())
		<-c.obs.done
		_ = waitServe(t, served)
		if c.ObservationStats().Delivered == 0 {
			t.Fatal("the reader logged nothing through the queue")
		}
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if !strings.Contains(line, "role=client") || !strings.Contains(line, "remote_addr=192.0.2.1:102") {
				t.Errorf("record without the client's attributes: %s", line)
			}
		}
	})
}

// A Reject the reader cannot send is logged through the reader's logger
// (the observation queue's, when there is one).
func TestSendReject_FailureLoggedOnReaderLogger(t *testing.T) {
	var buf lockedBuffer
	c := unitClient(nil)
	c.rlogger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c.sendSem <- struct{}{} // the write slot is taken
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.sendReject(ctx, []byte{0xa4, 0x00})
	if !strings.Contains(buf.String(), "mms: send reject") {
		t.Errorf("logged %q, want the send reject failure", buf.String())
	}
}

// The ConnectionClosed observation is the last one, and the RawHook
// observations of the release that Close makes after the reader ended (the
// RLRQ and the RLRE) are delivered before it: Close holds their place in
// the queue. Until v1.17.0, with the then opt-in queue, they were dropped,
// and a capture never showed the orderly release.
func TestObservationQueue_ReleaseObservedBeforeClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var seen []string
		record := func(d string) {
			mu.Lock()
			seen = append(seen, d)
			mu.Unlock()
		}
		c, served := obsDial(t, identifyServer(t), 16, DialOptions{
			RawHook: func(d string, _ []byte) { record(d) },
			Metrics: &closeFromObserver{fn: func() { record("closed") }},
		})
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		<-c.obs.done
		_ = waitServe(t, served)
		st := c.ObservationStats()
		if st.Dropped != 0 || st.Delivered != 7 {
			t.Errorf("Dropped = %d, Delivered = %d, want 0 and 7 (the Identify, the Conclude and the release, each way, then Closed)", st.Dropped, st.Delivered)
		}
		mu.Lock()
		defer mu.Unlock()
		// The AARQ and AARE are seen during Dial, before the queue
		// exists. A request's send-side observation is queued after its
		// write, so a response may be observed before it: only the
		// number of each and the last are fixed.
		if len(seen) != 9 || !slices.Equal(seen[:2], []string{"send", "recv"}) || seen[8] != "closed" ||
			countOf(seen, "send") != 4 || countOf(seen, "recv") != 4 {
			t.Errorf("seen %v, want send and recv (Dial), then 3 send and 3 recv in any order, then closed", seen)
		}
	})
}

// lateSendTransport returns from Send, once armed, only after the client's
// reader has ended its observation queue: the writer is descheduled
// between its write and its send-side RawHook observation while the peer
// answers and the association ends.
type lateSendTransport struct {
	Transport
	armed atomic.Bool
	c     atomic.Pointer[Client]
}

func (tr *lateSendTransport) Send(ctx context.Context, data []byte) error {
	err := tr.Transport.Send(ctx, data)
	if tr.armed.CompareAndSwap(true, false) {
		q := tr.c.Load().obs
		for {
			q.mu.Lock()
			final := q.final
			q.mu.Unlock()
			if final {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	return err
}

// The send-side RawHook observation of a PDU written while the
// association is open is delivered also when the reader ends the
// association before the writer queues it: here the Conclude-Response is
// read and the reader ends before Close queues the observation of its
// Conclude-Request. The release after the reader ended is delivered too.
func TestObservationQueue_SendObservedWhenReaderEndsFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var seen []string
		srv := identifyServer(t)
		clientConn, serverConn := loopbackPair()
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), serverConn) }()
		tr := &lateSendTransport{Transport: clientConn}
		c, err := NewClient(context.Background(), tr, DialOptions{
			ObservationQueue: ObservationQueueOptions{Length: 16},
			RawHook: func(d string, _ []byte) {
				mu.Lock()
				seen = append(seen, d)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		tr.c.Store(c)
		tr.armed.Store(true) // the next write is the Conclude-Request
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		<-c.obs.done
		_ = waitServe(t, served)
		st := c.ObservationStats()
		if st.Dropped != 0 || st.Delivered != 4 {
			t.Errorf("Dropped = %d, Delivered = %d, want 0 and 4 (the Conclude and the release, each way)", st.Dropped, st.Delivered)
		}
		mu.Lock()
		defer mu.Unlock()
		// The association, the Conclude (its response may be queued
		// first), then the release.
		want := []string{RawHookSend, RawHookRecv, RawHookSend, RawHookRecv, RawHookSend, RawHookRecv}
		crossed := []string{RawHookSend, RawHookRecv, RawHookRecv, RawHookSend, RawHookSend, RawHookRecv}
		if !slices.Equal(seen, want) && !slices.Equal(seen, crossed) {
			t.Errorf("RawHook saw %v, want the association, the Conclude and the release", seen)
		}
	})
}

// A PDU of the release is not observed with a queue, also when the reader
// has not yet ended the queue when it is written: Close makes the release
// once the reader stopped reading, which may be before the reader's last
// observation is queued.
func TestObservationQueue_ReleaseWriteDroppedWhileQueueRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sends atomic.Int32
		c, served := obsDial(t, identifyServer(t), 16, DialOptions{RawHook: func(d string, _ []byte) {
			if d == RawHookSend {
				sends.Add(1)
			}
		}})
		synctest.Wait()
		before, n := c.ObservationStats(), sends.Load()
		if err := c.sendReleaseControl(context.Background(), isostack.EncodeAbort()); err != nil {
			t.Fatalf("sendReleaseControl: %v", err)
		}
		synctest.Wait()
		st := c.ObservationStats()
		if st.Dropped != before.Dropped+1 || st.Delivered != before.Delivered || sends.Load() != n {
			t.Errorf("ObservationStats = %+v after %+v, want the release write dropped, not delivered", st, before)
		}
		_ = c.Abort(context.Background())
		<-c.obs.done
		_ = waitServe(t, served)
	})
}

// goexitSendTransport calls runtime.Goexit in Send once armed, after
// writing nothing.
type goexitSendTransport struct {
	Transport
	armed atomic.Bool
}

func (tr *goexitSendTransport) Send(ctx context.Context, data []byte) error {
	if tr.armed.CompareAndSwap(true, false) {
		runtime.Goexit()
	}
	return tr.Transport.Send(ctx, data)
}

// A transport whose Send does not return gives up the place reserved for
// the send-side observation: the delivery goroutine ends once the reader
// has ended, on the writer of a request and on the goroutine of Abort.
func TestObservationQueue_SendGoexitGivesUpItsPlace(t *testing.T) {
	for _, via := range []string{"request", "Abort"} {
		t.Run(via, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := identifyServer(t)
				clientConn, serverConn := loopbackPair()
				served := make(chan error, 1)
				go func() { served <- srv.Serve(context.Background(), serverConn) }()
				tr := &goexitSendTransport{Transport: clientConn}
				c, err := NewClient(context.Background(), tr, DialOptions{
					ObservationQueue: ObservationQueueOptions{Length: 16},
					RawHook:          func(string, []byte) {},
				})
				if err != nil {
					t.Fatalf("NewClient: %v", err)
				}
				tr.armed.Store(true)
				if via == "request" {
					// The writer's Goexit ends the association.
					if _, err := c.Identify(context.Background()); !errors.Is(err, ErrClosed) {
						t.Fatalf("Identify = %v, want ErrClosed", err)
					}
				} else {
					exited := make(chan struct{})
					go func() {
						defer close(exited)
						_ = c.Abort(context.Background())
					}()
					<-exited
					_ = clientConn.Close()
				}
				<-c.obs.done
				if st := c.ObservationStats(); st.Delivered != 0 || st.Dropped != 0 {
					t.Errorf("Delivered = %d, Dropped = %d, want 0 and 0", st.Delivered, st.Dropped)
				}
				_ = c.Abort(context.Background())
				_ = waitServe(t, served)
			})
		})
	}
}

// --- Server ---

// C4 (MMS-8): a Write callback that calls Shutdown with its own context
// does not wait for itself: Shutdown waits for the other association's
// request to be handled, aborts both, and returns nil.
func TestShutdown_FromHandlerWithItsContext(t *testing.T) {
	shut := make(chan error, 1)
	otherIn := make(chan struct{})
	otherOut := make(chan struct{})
	srv := NewServer(ServerOptions{})
	if err := srv.RegisterDomain("LD"); err != nil {
		t.Fatal(err)
	}
	for _, v := range []Variable{
		{
			Name:     ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "stop"},
			TypeSpec: TypeSpec{Type: ValueTypeInteger, Size: 32},
			Write: func(ctx context.Context, _ *Value) error {
				shut <- srv.Shutdown(ctx)
				return nil
			},
		},
		{
			Name:     ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "slow"},
			TypeSpec: TypeSpec{Type: ValueTypeInteger, Size: 32},
			Read: func(context.Context) (*Value, error) {
				close(otherIn)
				<-otherOut
				return NewInteger(1), nil
			},
		},
	} {
		if err := srv.RegisterVariable(v); err != nil {
			t.Fatal(err)
		}
	}
	a, servedA := serveLoopback(t, srv, DialOptions{})
	b, servedB := serveLoopback(t, srv, DialOptions{})
	slowRead := make(chan error, 1)
	go func() {
		_, err := b.Read(context.Background(), ReadRequest{DomainID: "LD", ItemID: "slow"})
		slowRead <- err
	}()
	recvWithin(t, otherIn, 5*time.Second, "the other association's Read")
	writeErr := make(chan error, 1)
	go func() {
		_, err := a.Write(context.Background(), WriteRequest{DomainID: "LD", ItemID: "stop", Value: NewInteger(1)})
		writeErr <- err
	}()
	select {
	case err := <-shut:
		t.Fatalf("Shutdown returned %v before the other association's request ended", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(otherOut)
	if err := recvWithin(t, shut, 5*time.Second, "Shutdown from the handler"); err != nil {
		t.Errorf("Shutdown from the handler = %v, want nil", err)
	}
	// The other Read was handled to its end; whether its answer reaches
	// the client before the abort is as for any Shutdown.
	_ = recvWithin(t, slowRead, 5*time.Second, "the other Read")
	if err := recvWithin(t, writeErr, 5*time.Second, "the Write"); err == nil {
		t.Error("the Write that called Shutdown was answered, want its association aborted")
	}
	_ = recvWithin(t, servedA, 5*time.Second, "Serve of the caller's association")
	_ = recvWithin(t, servedB, 5*time.Second, "Serve of the other association")
}

// C11 (MMS-5): with ServeJoinTimeout, ListenAndServe returns after
// Shutdown although a Read callback ignores its context; the Serve
// goroutine is counted as abandoned, keeps its slot until the callback
// returns, and its late value is not written.
func TestListenAndServe_ServeJoinTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := make(chan struct{}, 1)
		out := make(chan struct{})
		srv := reentryServer(t, func(context.Context) (*Value, error) {
			in <- struct{}{}
			<-out
			return NewInteger(1), nil
		})
		srv.serveJoinTimeout = 100 * time.Millisecond
		ln := newChanListener()
		lsErr := make(chan error, 1)
		go func() { lsErr <- srv.ListenAndServe(context.Background(), ln) }()
		clientConn, serverConn := loopbackPair()
		ln.conns <- serverConn
		c, err := NewClient(context.Background(), clientConn, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		readErr := readAsync(context.Background(), c)
		<-in

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
		}
		start := time.Now()
		if err := <-lsErr; !errors.Is(err, ErrServerClosed) {
			t.Errorf("ListenAndServe = %v, want ErrServerClosed", err)
		}
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Errorf("ListenAndServe returned %v after Shutdown, want within ServeJoinTimeout (100ms)", d)
		}
		if n := srv.abandoned.Load(); n != 2 {
			t.Errorf("abandoned = %d, want 2 (Shutdown's wait and ListenAndServe's)", n)
		}
		srv.connsMu.RLock()
		slots := srv.associations
		srv.connsMu.RUnlock()
		if slots != 1 {
			t.Errorf("associations = %d while the callback runs, want 1", slots)
		}
		if err := <-readErr; err == nil {
			t.Error("the Read was answered after Shutdown")
		}
		close(out)
		synctest.Wait()
		srv.connsMu.RLock()
		slots = srv.associations
		srv.connsMu.RUnlock()
		if slots != 0 {
			t.Errorf("associations = %d after the callback returned, want 0", slots)
		}
		_ = c.Abort(context.Background())
	})
}

// With ServeJoinTimeout, a ListenAndServe whose connections have ended
// returns at once and abandons nothing.
func TestListenAndServe_ServeJoinTimeout_ConnectionsEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := identifyServer(t)
		srv.serveJoinTimeout = time.Hour
		ln := newChanListener()
		lsErr := make(chan error, 1)
		go func() { lsErr <- srv.ListenAndServe(context.Background(), ln) }()
		clientConn, serverConn := loopbackPair()
		ln.conns <- serverConn
		c, err := NewClient(context.Background(), clientConn, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		synctest.Wait()
		start := time.Now()
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown = %v", err)
		}
		if err := <-lsErr; !errors.Is(err, ErrServerClosed) {
			t.Errorf("ListenAndServe = %v, want ErrServerClosed", err)
		}
		if d := time.Since(start); d != 0 {
			t.Errorf("ListenAndServe returned after %v, want at once", d)
		}
		if n := srv.abandoned.Load(); n != 0 {
			t.Errorf("abandoned = %d, want 0", n)
		}
	})
}

// tempErr is a temporary accept error.
type tempErr struct{}

func (tempErr) Error() string   { return "temporary" }
func (tempErr) Temporary() bool { return true }

// tempListener returns a temporary error from every Accept until closed.
type tempListener struct {
	accepts atomic.Int64
	closed  chan struct{}
	once    sync.Once
}

// spinLimit bounds the Accept calls a tempListener answers: past it,
// Accept waits until closed, so that a ListenAndServe that does not back
// off fails the test instead of spinning in the bubble.
const spinLimit = 100

func (l *tempListener) Accept(ctx context.Context) (Transport, error) {
	if l.accepts.Add(1) > spinLimit {
		select {
		case <-l.closed:
			return nil, net.ErrClosed
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	default:
		return nil, tempErr{}
	}
}

func (l *tempListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *tempListener) Addr() net.Addr { return &net.TCPAddr{} }

// A listener that returns temporary errors does not make ListenAndServe
// spin: it backs off (5ms doubling to 1s), and logs the errors at most
// once per second, with the number suppressed.
func TestListenAndServe_TemporaryErrorsBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs lockedBuffer
		srv := NewServer(ServerOptions{Logger: logs.logger()})
		ln := &tempListener{closed: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.Background())
		lsErr := make(chan error, 1)
		go func() { lsErr <- srv.ListenAndServe(ctx, ln) }()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		// 5+10+...+640ms = 1275ms, then 1s each: 7 + 1 + 2 Accepts
		// in 3s, and one more at start.
		if n := ln.accepts.Load(); n > 12 {
			t.Errorf("%d Accept calls in 3s, want at most 12", n)
		}
		lines := strings.Count(logs.String(), "temporary accept error")
		if lines < 1 || lines > 4 {
			t.Errorf("%d log lines in 3s, want 1 to 4:\n%s", lines, logs.String())
		}
		if !strings.Contains(logs.String(), "suppressed=") {
			t.Errorf("log lines do not count the suppressed errors:\n%s", logs.String())
		}
		cancel()
		if err := <-lsErr; !errors.Is(err, context.Canceled) {
			t.Errorf("ListenAndServe = %v, want context.Canceled", err)
		}
	})
}

// A listener closed during the backoff ends ListenAndServe: net.ErrClosed
// is terminal, also when the listener reports it as temporary.
func TestListenAndServe_ClosedDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		ln := &tempListener{closed: make(chan struct{})}
		lsErr := make(chan error, 1)
		go func() { lsErr <- srv.ListenAndServe(context.Background(), ln) }()
		time.Sleep(20 * time.Millisecond)
		_ = ln.Close()
		err := <-lsErr
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("ListenAndServe = %v, want an error matching net.ErrClosed", err)
		}
	})
}

// A temporary error that also matches net.ErrClosed is terminal.
func TestListenAndServe_ClosedTemporaryIsTerminal(t *testing.T) {
	srv := NewServer(ServerOptions{})
	ln := &errListener{err: errors.Join(tempErr{}, net.ErrClosed)}
	err := srv.ListenAndServe(context.Background(), ln)
	if !errors.Is(err, net.ErrClosed) {
		t.Errorf("ListenAndServe = %v, want an error matching net.ErrClosed", err)
	}
	if n := ln.accepts.Load(); n != 1 {
		t.Errorf("%d Accept calls, want 1", n)
	}
}

// errListener returns err from every Accept.
type errListener struct {
	err     error
	accepts atomic.Int64
}

func (l *errListener) Accept(context.Context) (Transport, error) {
	l.accepts.Add(1)
	return nil, l.err
}
func (l *errListener) Close() error   { return nil }
func (l *errListener) Addr() net.Addr { return &net.TCPAddr{} }

// C2, C3: with an observation queue, a RawHook may make requests of its
// own client (the hook runs off the reader, so the response is read) and
// read its counters; nothing deadlocks.
func TestObservationQueue_RawHookCallsClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var arm atomic.Bool
		var c *Client
		var once sync.Once
		nested := make(chan error, 1)
		c, served := obsDial(t, identifyServer(t), 16, DialOptions{RawHook: func(d string, _ []byte) {
			if d == RawHookRecv && arm.Load() {
				once.Do(func() {
					_ = c.ObservationStats()
					_, err := c.Identify(context.Background())
					nested <- err
				})
			}
		}})
		arm.Store(true)
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatalf("Identify = %v", err)
		}
		if err := <-nested; err != nil {
			t.Errorf("Identify from the RawHook = %v, want its answer", err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Errorf("Close = %v", err)
		}
		_ = waitServe(t, served)
	})
}

// countOf returns how often v occurs in s.
func countOf(s []string, v string) int {
	n := 0
	for _, x := range s {
		if x == v {
			n++
		}
	}
	return n
}
