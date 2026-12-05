// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Close attempts a bounded, graceful drain; Abort discards the optional
// observations; both account for what they did not deliver or did not
// wait for (CloseStats). otfabric/engineering standards/concurrency.md
// rows C5, C8, C11.

// recordingMetrics records the ConnectionClosed observation.
type recordingMetrics struct {
	NopMetrics
	closed atomic.Bool
}

func (m *recordingMetrics) ObserveConnection(ev ConnectionEvent) {
	if ev.State == ConnectionClosed {
		m.closed.Store(true)
	}
}

// Close delivers what is queued, the ConnectionClosed observation and its
// own record included, before it returns; nothing is discarded or
// abandoned.
func TestClose_GracefulDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hooks atomic.Int32
		var mu sync.Mutex
		var msgs []string
		m := &recordingMetrics{}
		c, served := obsDial(t, identifyServer(t), 64, DialOptions{
			Metrics: m,
			RawHook: func(string, []byte) { hooks.Add(1) },
			Logger: slog.New(&funcHandler{handle: func(r slog.Record) {
				mu.Lock()
				msgs = append(msgs, r.Message)
				mu.Unlock()
			}}),
		})
		for range 4 {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !m.closed.Load() {
			t.Error("Close returned before the ConnectionClosed observation was delivered")
		}
		mu.Lock()
		got := strings.Join(msgs, "|")
		mu.Unlock()
		if !strings.Contains(got, "mms: closed") {
			t.Errorf("records %q, want Close's record", got)
		}
		st, cs := c.ObservationStats(), c.CloseStats()
		if st.Dropped != 0 || cs != (CloseStats{}) {
			t.Errorf("ObservationStats = %+v, CloseStats = %+v; want nothing dropped, discarded or abandoned", st, cs)
		}
		if n := hooks.Load(); n < 10 {
			t.Errorf("RawHook saw %d PDUs, want the association, 4 requests and answers, and the release", n)
		}
		_ = waitServe(t, served)
	})
}

// Without a deadline on its context, Close is bounded by DrainTimeout: a
// ConnectionClosed observation that blocks is abandoned after it, and
// accounted until it returns.
func TestClose_DrainTimeoutBoundsBackgroundContext(t *testing.T) {
	for _, tc := range []struct {
		name  string
		drain time.Duration
		want  time.Duration
	}{
		{"default", 0, defaultDrainTimeout},
		{"set", 100 * time.Millisecond, 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGate()
				c, served := obsDial(t, identifyServer(t), 4, DialOptions{Metrics: closedObserver{g: g}, DrainTimeout: tc.drain})
				start := time.Now()
				if err := c.Close(context.Background()); err != nil {
					t.Fatal(err)
				}
				if d := time.Since(start); d != tc.want {
					t.Errorf("Close took %v, want the drain bound %v", d, tc.want)
				}
				if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 1 {
					t.Errorf("CloseStats = %+v, want 1 abandoned, 1 running", st)
				}
				close(g.open)
				<-c.obs.done
				if st := c.CloseStats(); st.Running != 0 {
					t.Errorf("CloseStats = %+v after the observer returned, want nothing running", st)
				}
				_ = waitServe(t, served)
			})
		})
	}
}

// Abort discards the optional observations queued but delivers the
// ConnectionClosed observation and its own record: unit test of the
// queue.
func TestObsQueue_DiscardOptional(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newObsQueue(8)
		var got []string
		add := func(s string) func() { return func() { got = append(got, s) } }
		q.put(add("a"), 3)
		q.put(add("b"), 4)
		if !q.holdOwn() {
			t.Fatal("holdOwn refused")
		}
		q.finish(add("closed"))
		q.discardOptional()
		if q.put(add("late"), 0) {
			t.Fatal("an optional observation was taken after Abort discarded them")
		}
		q.putOwn(obsItem{fn: add("aborted")})
		q.releaseOwn()
		go q.deliver()
		<-q.done
		if s := strings.Join(got, ","); s != "aborted,closed" {
			t.Errorf("delivered %s, want aborted,closed", s)
		}
		if d, x := q.dropped.Load(), q.discarded.Load(); d != 3 || x != 3 {
			t.Errorf("dropped %d, discarded %d; want 3 and 3", d, x)
		}
		if q.bytes != 0 {
			t.Errorf("%d octets still accounted", q.bytes)
		}
	})
}

// After the queue ended, a record of Close or Abort finds no place and is
// dropped; stop discards the ConnectionClosed observation too, and a
// second finish (a reader Close abandoned that ends later) drops its
// observation.
func TestObsQueue_StopAndLateFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newObsQueue(4)
		var got []string
		q.put(func() { got = append(got, "a") }, 0)
		q.finish(func() { got = append(got, "closed") })
		if n := q.halt(); n != 2 {
			t.Errorf("stop discarded %d, want 2 (a and closed)", n)
		}
		q.finish(func() { got = append(got, "again") })
		go q.deliver()
		<-q.done
		if len(got) != 0 {
			t.Errorf("delivered %v after stop", got)
		}
		if q.holdOwn() {
			t.Error("holdOwn took a place in an ended queue")
		}
		q.putOwn(obsItem{fn: func() {}})
		if d := q.dropped.Load(); d != 4 {
			t.Errorf("dropped %d, want 4", d)
		}
	})
}

// An observation taken out just before Close stopped waiting is
// discarded, not delivered.
func TestObsQueue_StoppedInHandDiscarded(t *testing.T) {
	q := newObsQueue(4)
	delivered := false
	q.put(func() { delivered = true }, 0)
	it, ok := q.next()
	if !ok {
		t.Fatal("nothing queued")
	}
	q.halt()
	q.mu.Lock()
	q.items = append(q.items, it) // as if taken out again: deliver checks stopped
	q.queued++
	q.mu.Unlock()
	q.finish(nil)
	q.deliver()
	if delivered {
		t.Error("an observation was delivered after Close stopped waiting")
	}
	if q.discarded.Load() == 0 {
		t.Error("the observation in hand was not counted as discarded")
	}
}

// FlushObservations calls whose context ended leave no waiter behind; one
// that waits is released when the queue reaches its point, also when the
// queue ends.
func TestFlushObservations_WaitersReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var arm atomic.Bool
		c, served := obsDial(t, identifyServer(t), 8, DialOptions{RawHook: func(string, []byte) {
			if arm.Load() {
				g.hold()
			}
		}})
		arm.Store(true)
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-g.entered
		for range 10 {
			ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
			_ = c.FlushObservations(ctx)
			cancel()
		}
		c.obs.mu.Lock()
		n := len(c.obs.waiters)
		c.obs.mu.Unlock()
		if n != 0 {
			t.Errorf("%d FlushObservations waiters left after their contexts ended", n)
		}
		flushed := make(chan error, 1)
		go func() { flushed <- c.FlushObservations(context.Background()) }()
		synctest.Wait()
		arm.Store(false)
		close(g.open)
		if err := <-flushed; err != nil {
			t.Fatal(err)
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

// heldCloseTransport is a Transport whose Close closes the connection and
// then holds until release is closed.
type heldCloseTransport struct {
	Transport
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *heldCloseTransport) Close() error {
	err := h.Transport.Close()
	h.once.Do(func() { close(h.entered) })
	<-h.release
	return err
}

// A Transport whose Close does not return holds Close and Abort only
// within their bounds; the call is accounted until it returns.
func TestClose_TransportCloseHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := identifyServer(t)
		clientConn, serverConn := loopbackPair()
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), serverConn) }()
		tr := &heldCloseTransport{Transport: clientConn, entered: make(chan struct{}), release: make(chan struct{})}
		c, err := NewClient(context.Background(), tr, DialOptions{DrainTimeout: 100 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close = %v", err)
		}
		if d := time.Since(start); d != 100*time.Millisecond {
			t.Errorf("Close took %v, want the drain bound", d)
		}
		<-tr.entered
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("CloseStats = %+v, want the transport's Close abandoned and running", st)
		}
		close(tr.release)
		synctest.Wait()
		if st := c.CloseStats(); st.Running != 0 {
			t.Errorf("CloseStats = %+v, want nothing running", st)
		}
		_ = waitServe(t, served)
	})
}

// Abort discards the observations queued behind a held callback at once,
// and still accounts what it abandoned; the reader held in a Transport's
// Receive is accounted as abandoned until it returns.
func TestAbort_AccountsDiscardedAndAbandoned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		clientConn, serverConn := loopbackPair()
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), serverConn) }()
		tr := newStuckTransport(clientConn)
		g := newGate()
		var arm atomic.Bool
		c, err := NewClient(context.Background(), tr, DialOptions{RawHook: func(string, []byte) {
			if arm.Load() {
				g.hold()
			}
		}})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		arm.Store(true)
		sendReports(t, srv, 1, 2, 3) // RawHook held on the first, the others queued
		<-g.entered
		tr.armed.Store(true)
		sendReports(t, srv, 4) // the reader is held in Receive
		<-tr.stuck

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_ = c.Abort(ctx)
		st := c.CloseStats()
		if st.DiscardedObservations < 2 || st.Abandoned != 2 || st.Running != 2 {
			// The RawHook and the reader; the transport was closed first.
			t.Errorf("CloseStats = %+v, want at least 2 discarded, 2 abandoned (RawHook, reader), 2 running", st)
		}
		close(tr.release)
		arm.Store(false)
		close(g.open)
		<-c.Done()
		<-c.obs.done
		if st := c.CloseStats(); st.Running != 0 {
			t.Errorf("CloseStats = %+v, want nothing running", st)
		}
		_ = waitServe(t, served)
	})
}

// Abort keeps the records of Close and Abort and refuses the optional
// observations, also one in a place taken before; once the queue halted,
// a release observation is refused too. All are counted.
func TestObsQueue_AbortKeepsOwnRecords(t *testing.T) {
	q := newObsQueue(8)
	var got []string
	add := func(s string) func() { return func() { got = append(got, s) } }
	if !q.holdOwn() {
		t.Fatal("holdOwn refused")
	}
	q.putOwn(obsItem{fn: add("own")})
	q.put(add("optional"), 0)
	if !q.reserve() {
		t.Fatal("reserve refused")
	}
	q.discardOptional()
	q.fill(add("reserved"), 0)
	q.releaseOwn()
	q.halt()
	q.putHeld(add("release"), 0)
	if d, x := q.dropped.Load(), q.discarded.Load(); d != 4 || x != 4 {
		t.Errorf("dropped %d, discarded %d; want 4 and 4 (optional, reserved, own at halt, release)", d, x)
	}
	q.finish(nil)
	q.deliver()
	if len(got) != 0 {
		t.Errorf("delivered %v after the queue halted", got)
	}
}

// A report handler that started after Close sampled the running callbacks
// is waited for within the bound, then abandoned and accounted.
func TestClose_HandlerStartedLateAbandonedAtBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newReportSink()
		srv, c := queueClient(t, DialOptions{DrainTimeout: 100 * time.Millisecond}, sink)
		g := newGate()
		c.OnInformationReport(func(*InformationReportIndication) { g.hold() })
		sendReports(t, srv, 1)
		<-g.entered
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		c.tracker.Close(ErrClosed)
		c.readerCancel()
		// As if the handler had not run yet when Close looked.
		start := time.Now()
		_ = c.finishShutdown(context.Background(), runningMarks{}, false, false, false, "mms: closed")
		if d := time.Since(start); d != 100*time.Millisecond {
			t.Errorf("finishShutdown took %v, want the drain bound", d)
		}
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("CloseStats = %+v, want the handler abandoned and running", st)
		}
		close(g.open)
		<-c.reports.done
		if st := c.CloseStats(); st.Running != 0 {
			t.Errorf("CloseStats = %+v after the handler returned", st)
		}
	})
}

// With its context already ended, Close and Abort still start the
// transport's Close, which they then do not wait for: the transport is
// closed, the association ends and the Transport.Close is accounted only
// until it returns. Pins the race of v1.19.0's first CI run, where
// TestCloseBoundedByContextWhileWriteStalled looked for the closed
// transport before the Close goroutine had run.
func TestClose_ExpiredContextClosesTransport(t *testing.T) {
	for _, abort := range []bool{false, true} {
		name := "Close"
		if abort {
			name = "Abort"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := identifyServer(t)
				clientConn, serverConn := loopbackPair()
				served := make(chan error, 1)
				go func() { served <- srv.Serve(context.Background(), serverConn) }()
				tr := &heldCloseTransport{Transport: clientConn, entered: make(chan struct{}), release: make(chan struct{})}
				close(tr.release) // Close returns at once
				c, err := NewClient(context.Background(), tr, DialOptions{})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				if abort {
					_ = c.Abort(ctx)
				} else {
					_ = c.Close(ctx)
				}
				synctest.Wait()
				select {
				case <-tr.entered:
				default:
					t.Fatal("the transport's Close was not called")
				}
				<-c.Done()
				if st := c.CloseStats(); st.Running != 0 {
					t.Errorf("CloseStats = %+v, want nothing running once the transport's Close returned", st)
				}
				_ = waitServe(t, served)
			})
		})
	}
}

// The bound of drainBehind does nothing to a queue that ended before it:
// the queue's end stops the timer, and a timer that fired as the queue
// ended finds it ended and neither halts it nor counts anything.
func TestObsQueue_BoundAfterTheEndDoesNothing(t *testing.T) {
	q := newObsQueue(4)
	timer := time.AfterFunc(time.Hour, q.stopAtBound)
	q.boundBy(timer)
	q.finish(nil)
	q.deliver()
	select {
	case <-q.done:
	default:
		t.Fatal("the queue did not end")
	}
	if timer.Stop() {
		t.Error("the queue ended without stopping its bound timer")
	}
	q.stopAtBound() // as a timer that fired while the queue ended
	if q.stop.Load() {
		t.Error("the bound halted a queue that had ended")
	}
	if n := q.discarded.Load(); n != 0 {
		t.Errorf("discarded = %d after the bound of an ended queue, want 0", n)
	}
	if n := q.app.abandoned.Load(); n != 0 {
		t.Errorf("abandoned = %d after the bound of an ended queue, want 0", n)
	}
}
