// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The defaults of v1.18.0 (otfabric/engineering ADR-0021, API-R01 third
// reason; CONC-R01, CONC-R02): application code never runs on the
// client's reader, a full report queue never loses a report silently,
// and ListenAndServe never waits for application code without a bound.
// Each test of this file that is marked "Fails at v1.17.0" fails with the
// default options of v1.17.0 (the zero values of ReportQueue,
// ObservationQueue and ServeJoinTimeout), and passes now. The C rows are
// those of otfabric/engineering standards/concurrency.md.

// C1. Fails at v1.17.0: with the default options a report handler that
// blocks no longer holds the responses to confirmed requests (MMS-7).
func TestDefault_BlockedReportHandlerHoldsNoResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newReportSink()
		srv, c := queueClient(t, DialOptions{}, sink)
		defer func() { _ = c.Abort(context.Background()) }()
		sendReports(t, srv, 1) // the handler holds 1
		if err := <-getDomains(c); err != nil {
			t.Fatalf("GetNameList while the handler blocks: %v", err)
		}
		if st := c.ReportStats(); st.Queued != 0 || st.Delivered != 0 {
			t.Errorf("ReportStats = %+v while the handler holds the first report", st)
		}
		close(sink.gate)
		synctest.Wait()
		if st := c.ReportStats(); st.Delivered != 1 || st.Lost != 0 {
			t.Errorf("ReportStats = %+v, want 1 delivered", st)
		}
	})
}

// C1, C8. Fails at v1.17.0: with the default options the receive-side
// RawHook, the ConnectionClosed observation and the reader's log records
// run on the observation goroutine, which the client has whenever one of
// them is set, with the default length (MMS-1, MMS-6, MMS-9). Without any
// of them the client starts no observation goroutine (C12).
func TestDefault_ObservationQueueOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		for _, opts := range []DialOptions{
			{RawHook: func(string, []byte) {}},
			{Metrics: NopMetrics{}},
			{Logger: discardLogger()},
		} {
			c, served := serveLoopback(t, srv, opts)
			if c.obs == nil || c.obs.limit != defaultObservationQueueLength || c.obs.budget != minQueueBytes {
				t.Errorf("observation queue %+v, want %d observations, %d octets", c.obs, defaultObservationQueueLength, minQueueBytes)
			}
			if c.rlogger == c.logger && opts.Logger != nil {
				t.Error("the reader logs through the application's handler")
			}
			_ = c.Close(context.Background())
			_ = waitServe(t, served)
		}
		c, served := serveLoopback(t, srv, DialOptions{})
		if c.obs != nil {
			t.Error("an observation queue without an observational callback")
		}
		if err := c.FlushObservations(context.Background()); err != nil {
			t.Errorf("FlushObservations without a queue = %v", err)
		}
		_ = c.Close(context.Background())
		_ = waitServe(t, served)
	})
}

// A negative Length means the default, like zero: no value turns a queue
// off.
func TestDefault_NegativeLengthsMeanTheDefault(t *testing.T) {
	q := newReportQueue(ReportQueueOptions{Length: -1, WaitTimeout: -1})
	if q.limit != defaultReportQueueLength || q.waitFor != defaultReportWaitTimeout || q.budget != minQueueBytes {
		t.Errorf("report queue %d reports, %d octets, wait %v", q.limit, q.budget, q.waitFor)
	}
	if b := queueByteBudget(4096); b != 4096*queueBytesPerEntry {
		t.Errorf("budget of 4096 = %d", b)
	}
	if serveJoinTimeout(-1) != defaultServeJoinTimeout || serveJoinTimeout(0) != defaultServeJoinTimeout || serveJoinTimeout(time.Second) != time.Second {
		t.Error("ServeJoinTimeout default")
	}
}

// C5. A full queue never loses a report silently: the next delivered
// report announces how many were lost right before it (LostBefore),
// ReportStats counts them while the handler still blocks, and the
// ReportDropObserver gets them on the observation goroutine, not on the
// blocked handler's. DropNewest keeps the queued reports; DropOldest the
// newest.
func TestReportQueue_LossAnnounced(t *testing.T) {
	for _, tc := range []struct {
		full ReportQueueFull
		want []int64  // values delivered
		lost []uint64 // their LostBefore
	}{
		{ReportDropNewest, []int64{1, 2, 3, 6}, []uint64{0, 0, 0, 2}},
		{ReportDropOldest, []int64{1, 4, 5, 6}, []uint64{0, 2, 0, 0}},
	} {
		t.Run(tc.full.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				var got []int64
				var lost []uint64
				gate := make(chan struct{})
				drops := &dropLog{}
				srv, c := queueClient(t, DialOptions{Metrics: drops, ReportQueue: ReportQueueOptions{Length: 2, Full: tc.full}}, newReportSink())
				c.OnInformationReport(func(ind *InformationReportIndication) {
					v, _ := ind.Values[0].Int64()
					mu.Lock()
					got = append(got, v)
					lost = append(lost, ind.LostBefore)
					mu.Unlock()
					<-gate
				})
				defer func() { _ = c.Abort(context.Background()) }()

				sendReports(t, srv, 1, 2, 3, 4, 5) // 1 is held, 2 and 3 fill the queue
				if st := c.ReportStats(); st.Lost != 2 || st.Queued != 2 {
					t.Errorf("ReportStats = %+v while the handler blocks, want 2 lost, 2 queued", st)
				}
				if err := c.FlushObservations(context.Background()); err != nil {
					t.Fatal(err)
				}
				want := []ReportDroppedEvent{{Full: tc.full, Dropped: 1}, {Full: tc.full, Dropped: 2}}
				if got := drops.all(); !slices.Equal(got, want) {
					t.Errorf("drop events %+v while the handler blocks, want %+v", got, want)
				}
				close(gate)
				synctest.Wait()
				sendReports(t, srv, 6)
				mu.Lock()
				defer mu.Unlock()
				if !slices.Equal(got, tc.want) || !slices.Equal(lost, tc.lost) {
					t.Errorf("delivered %v with LostBefore %v, want %v with %v", got, lost, tc.want, tc.lost)
				}
			})
		})
	}
}

// C5: DropOldest with a queue of one: the lost report's announcement
// passes to the report that replaces it, and on to the next one.
func TestReportQueue_DropOldestCarriesTheAnnouncement(t *testing.T) {
	q := newReportQueue(ReportQueueOptions{Length: 1, Full: ReportDropOldest})
	ind := func() *InformationReportIndication { return &InformationReportIndication{} }
	a, b, c := ind(), ind(), ind()
	ctx := context.Background()
	if n, ep := q.put(ctx, reportItem{ind: a}); n != 0 || ep {
		t.Fatalf("put a = %d, %v", n, ep)
	}
	if n, ep := q.put(ctx, reportItem{ind: b}); n != 1 || !ep {
		t.Fatalf("put b = %d, %v, want 1 lost, a new episode", n, ep)
	}
	if n, ep := q.put(ctx, reportItem{ind: c}); n != 1 || ep {
		t.Fatalf("put c = %d, %v, want 1 lost in the same episode", n, ep)
	}
	if got, _ := q.next(); got != c || c.LostBefore != 2 {
		t.Errorf("next = %p with LostBefore %d, want c with 2", got, c.LostBefore)
	}
}

// C5: a queue that holds its octet budget loses the next report although
// it holds fewer than Length; an empty queue takes a report of any size.
func TestReportQueue_ByteBudget(t *testing.T) {
	q := newReportQueue(ReportQueueOptions{})
	ctx := context.Background()
	big := minQueueBytes / 2
	for i := range 2 {
		if n, _ := q.put(ctx, reportItem{ind: &InformationReportIndication{}, size: big}); n != 0 {
			t.Fatalf("put %d lost a report within the budget", i)
		}
	}
	if n, _ := q.put(ctx, reportItem{ind: &InformationReportIndication{}, size: 1}); n != 1 {
		t.Fatal("a queue at its octet budget took a report")
	}
	empty := newReportQueue(ReportQueueOptions{})
	if n, _ := empty.put(ctx, reportItem{ind: &InformationReportIndication{}, size: 2 * minQueueBytes}); n != 0 {
		t.Fatal("an empty queue refused a report larger than its budget")
	}
}

// C5: the observation queue drops what exceeds its octet budget, counted,
// although it holds fewer than Length observations.
func TestObservationQueue_ByteBudget(t *testing.T) {
	q := newObsQueue(16, discardLogger())
	if !q.put(func() {}, minQueueBytes) {
		t.Fatal("an empty queue refused a payload of its budget")
	}
	if q.put(func() {}, 1) {
		t.Fatal("a queue at its octet budget took an observation")
	}
	if n := q.dropped.Load(); n != 1 {
		t.Errorf("dropped = %d, want 1", n)
	}
}

// C1, C5, C6. Fails at v1.17.0: ReportWait waits for room at most
// WaitTimeout and then loses the report, announced; once a wait expired
// the reader does not wait again until the handler takes a report out, so
// a handler that blocks holds the responses for one WaitTimeout, however
// many reports follow. At v1.17.0 the reader waited without a bound.
func TestReportWait_Bounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var lost []uint64
		gate := make(chan struct{})
		srv, c := queueClient(t, DialOptions{ReportQueue: ReportQueueOptions{Length: 1, Full: ReportWait, WaitTimeout: 200 * time.Millisecond}}, newReportSink())
		c.OnInformationReport(func(ind *InformationReportIndication) {
			mu.Lock()
			lost = append(lost, ind.LostBefore)
			mu.Unlock()
			<-gate
		})
		defer func() { _ = c.Abort(context.Background()) }()

		sendReports(t, srv, 1, 2) // 1 is held, 2 queued
		start := time.Now()
		sendReports(t, srv, 3) // the reader waits with 3
		done := getDomains(c)
		if err := <-done; err != nil {
			t.Fatalf("GetNameList: %v", err)
		}
		if d := time.Since(start); d != 200*time.Millisecond {
			t.Errorf("the reader waited %v, want WaitTimeout (200ms)", d)
		}
		start = time.Now()
		sendReports(t, srv, 4, 5) // no progress since: no further wait
		if err := <-getDomains(c); err != nil {
			t.Fatalf("GetNameList: %v", err)
		}
		if d := time.Since(start); d != 0 {
			t.Errorf("the reader waited %v again without progress of the handler", d)
		}
		if st := c.ReportStats(); st.Lost != 3 {
			t.Errorf("Lost = %d, want 3", st.Lost)
		}
		close(gate)
		synctest.Wait()
		sendReports(t, srv, 6)
		mu.Lock()
		defer mu.Unlock()
		if want := []uint64{0, 0, 3}; !slices.Equal(lost, want) {
			t.Errorf("LostBefore %v, want %v", lost, want)
		}
	})
}

// C1: with ReportWait, room that comes within WaitTimeout ends the wait:
// no report is lost.
func TestReportWait_RoomWithinTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newReportSink()
		srv, c := queueClient(t, DialOptions{ReportQueue: ReportQueueOptions{Length: 1, Full: ReportWait}}, sink)
		defer func() { _ = c.Abort(context.Background()) }()
		sendReports(t, srv, 1, 2, 3) // 1 held, 2 queued, the reader waits with 3
		close(sink.gate)
		synctest.Wait()
		if got := sink.delivered(); !slices.Equal(got, []int64{1, 2, 3}) {
			t.Errorf("delivered %v, want [1 2 3]", got)
		}
		if st := c.ReportStats(); st.Lost != 0 || st.Delivered != 3 {
			t.Errorf("ReportStats = %+v", st)
		}
	})
}

// The first loss of an overflow episode is logged at Warn, through the
// observation queue; the following losses of the same episode are not.
func TestReportQueue_OverflowLoggedOncePerEpisode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := &recordLog{}
		sink := newReportSink()
		srv, c := queueClient(t, DialOptions{Logger: slogOf(rec), ReportQueue: ReportQueueOptions{Length: 1}}, sink)
		defer func() { _ = c.Abort(context.Background()) }()
		sendReports(t, srv, 1, 2, 3, 4) // 1 held, 2 queued, 3 and 4 lost
		close(sink.gate)
		synctest.Wait()
		sendReports(t, srv, 5, 6, 7) // 5 queued, the episode is over
		if err := c.FlushObservations(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n := rec.count("mms: report queue full, reports lost"); n != 1 {
			t.Errorf("%d Warn lines for one overflow episode, want 1", n)
		}
	})
}

// Reports still queued when Close starts are not delivered, counted in
// Discarded; so is a report whose handler was removed while it was queued.
func TestReportStats_Discarded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newReportSink()
		srv, c := queueClient(t, DialOptions{}, sink)
		sendReports(t, srv, 1, 2, 3) // 1 held, 2 and 3 queued
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		close(sink.gate)
		<-c.reports.done
		if st := c.ReportStats(); st.Delivered != 1 || st.Discarded != 2 {
			t.Errorf("ReportStats = %+v, want 1 delivered, 2 discarded", st)
		}

		sink = newReportSink()
		srv, c = queueClient(t, DialOptions{}, sink)
		defer func() { _ = c.Abort(context.Background()) }()
		sendReports(t, srv, 1, 2) // 1 held, 2 queued
		c.OnInformationReport(nil)
		close(sink.gate)
		synctest.Wait()
		if st := c.ReportStats(); st.Delivered != 1 || st.Discarded != 1 {
			t.Errorf("ReportStats = %+v, want 1 delivered, 1 discarded", st)
		}
	})
}

func TestReportQueueFull_String(t *testing.T) {
	for f, want := range map[ReportQueueFull]string{ReportDropNewest: "drop-newest", ReportDropOldest: "drop-oldest", ReportWait: "wait", 9: "unknown"} {
		if got := f.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", int(f), got, want)
		}
	}
}

// FlushObservations returns once what was queued before it has been
// delivered; after the association ended, once everything has.
func TestFlushObservations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var seen atomic.Int32
		var armed atomic.Bool
		srv := identifyServer(t)
		c, served := serveLoopback(t, srv, DialOptions{RawHook: func(string, []byte) {
			if armed.Load() {
				g.hold()
			}
			seen.Add(1)
		}})
		armed.Store(true)
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-g.entered
		flushed := make(chan error, 1)
		go func() { flushed <- c.FlushObservations(context.Background()) }()
		synctest.Wait()
		select {
		case err := <-flushed:
			t.Fatalf("FlushObservations returned (%v) while an observation queued before it is held", err)
		default:
		}
		armed.Store(false)
		close(g.open)
		if err := <-flushed; err != nil {
			t.Fatal(err)
		}
		if n := seen.Load(); n < 4 { // the association and the Identify, each way
			t.Errorf("%d observations delivered when FlushObservations returned", n)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := c.FlushObservations(context.Background()); err != nil {
			t.Errorf("FlushObservations after Close = %v", err)
		}
		_ = waitServe(t, served)
	})
}

// C4: FlushObservations called from an observation callback waits for
// that callback, so it ends at its context and does not deadlock.
func TestFlushObservations_FromCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c *Client
		var armed atomic.Bool
		result := make(chan error, 1)
		srv := identifyServer(t)
		var served <-chan error
		c, served = serveLoopback(t, srv, DialOptions{RawHook: func(string, []byte) {
			if !armed.CompareAndSwap(true, false) {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			result <- c.FlushObservations(ctx)
		}})
		armed.Store(true)
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := <-result; !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("FlushObservations from the hook = %v, want DeadlineExceeded", err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = waitServe(t, served)
	})
}

// C11. Fails at v1.17.0: with the default ServeJoinTimeout (5s),
// ListenAndServe returns after Shutdown although a Read callback ignores
// its context; the abandoned callback is counted (Server.Abandoned) and
// keeps its association slot until it returns (MMS-2, MMS-5).
func TestDefault_ListenAndServeJoinBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := make(chan struct{}, 1)
		out := make(chan struct{})
		srv := reentryServer(t, func(context.Context) (*Value, error) {
			in <- struct{}{}
			<-out
			return NewInteger(1), nil
		})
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
		start := time.Now() // Shutdown stops the accept loop at once
		if err := srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
		}
		if err := <-lsErr; !errors.Is(err, ErrServerClosed) {
			t.Errorf("ListenAndServe = %v, want ErrServerClosed", err)
		}
		if d := time.Since(start); d != defaultServeJoinTimeout {
			t.Errorf("ListenAndServe returned %v after Shutdown was called, want the default ServeJoinTimeout (%v)", d, defaultServeJoinTimeout)
		}
		if n := srv.Abandoned(); n != 2 {
			t.Errorf("Abandoned = %d, want 2 (Shutdown's wait and ListenAndServe's)", n)
		}
		if err := <-readErr; err == nil {
			t.Error("the Read was answered after Shutdown")
		}
		close(out)
		synctest.Wait()
		_ = c.Abort(context.Background())
	})
}

// C6: ListenAndServe started again and again, each time left with a
// callback that ignores its context, never holds more abandoned callbacks
// than MaxAssociations: their slots stay taken, so a further association
// is refused before any callback runs.
func TestListenAndServe_RepeatedAbandonedBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var entered atomic.Int32
		out := make(chan struct{})
		srv := reentryServer(t, func(context.Context) (*Value, error) {
			entered.Add(1)
			<-out
			return NewInteger(1), nil
		})
		srv.maxAssociations = 2
		var clients []*Client
		for range 5 {
			ln := newChanListener()
			ctx, cancel := context.WithCancel(context.Background())
			lsErr := make(chan error, 1)
			go func() { lsErr <- srv.ListenAndServe(ctx, ln) }()
			clientConn, serverConn := loopbackPair()
			ln.conns <- serverConn
			if c, err := NewClient(context.Background(), clientConn, DialOptions{}); err == nil {
				clients = append(clients, c)
				_ = readAsync(context.Background(), c)
			}
			synctest.Wait()
			cancel()
			if err := <-lsErr; err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("ListenAndServe = %v", err)
			}
		}
		if n := entered.Load(); n != 2 {
			t.Errorf("%d callbacks held, want MaxAssociations (2)", n)
		}
		if n := srv.Abandoned(); n != 2 {
			t.Errorf("Abandoned = %d, want 2", n)
		}
		close(out)
		synctest.Wait()
		for _, c := range clients {
			_ = c.Abort(context.Background())
		}
	})
}

// C6: Close and Abort called again and again on a client whose callbacks
// are held start no goroutine: an abandoned callback keeps only its own.
func TestRepeatedClose_HeldCallbacks_NoPileUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		sink := newReportSink()
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{Metrics: closedObserver{g: g}})
		c.OnInformationReport(sink.handler)
		synctest.Wait()
		sendReports(t, srv, 1) // the handler holds 1
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-g.entered // the Closed observation is held too
		synctest.Wait()
		before := runtime.NumGoroutine()
		for range 10 {
			_ = c.Close(context.Background())
			_ = c.Abort(context.Background())
		}
		synctest.Wait()
		if after := runtime.NumGoroutine(); after != before {
			t.Errorf("%d goroutines after repeated Close and Abort, %d before", after, before)
		}
		close(g.open)
		close(sink.gate)
		<-c.obs.done
		<-c.reports.done
		_ = waitServe(t, served)
	})
}

// C6, C11: repeated Dial and Close with the default options and every
// callback set leave no goroutine behind (the leak check of TestMain and
// of the bubble).
func TestRepeatedDialClose_NoGoroutineLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := identifyServer(t)
		for range 5 {
			c, served := serveLoopback(t, srv, DialOptions{RawHook: func(string, []byte) {}, Metrics: NopMetrics{}, Logger: discardLogger()})
			c.OnInformationReport(func(*InformationReportIndication) {})
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := c.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			<-c.obs.done
			<-c.reports.done
			_ = waitServe(t, served)
		}
	})
}

func discardLogger() *slog.Logger { return slog.New(discardHandler{}) }

// recordLog is a slog.Handler that keeps the messages it handles.
type recordLog struct {
	mu   sync.Mutex
	msgs []string
}

func (h *recordLog) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordLog) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.msgs = append(h.msgs, r.Message)
	h.mu.Unlock()
	return nil
}

func (h *recordLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordLog) WithGroup(string) slog.Handler      { return h }

func (h *recordLog) count(msg string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.msgs {
		if m == msg {
			n++
		}
	}
	return n
}

func slogOf(h slog.Handler) *slog.Logger { return slog.New(h) }
