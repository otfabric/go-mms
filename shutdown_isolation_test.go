// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Regression tests of v1.19.0 (otfabric/engineering standards/concurrency.md
// rows C1, C4, C5, C8, C11): the observation queue's flush barrier, the
// shutdown of the client (Close and Abort) and the Goexit recovery of its
// delivery goroutines. Each one failed at v1.18.0.

// C5: FlushObservations calls whose context ended while an observation
// callback is held leave nothing queued behind it: the queue never holds
// more than its capacity. At v1.18.0 every call queued a marker that
// stayed until the callback returned.
func TestFlushObservations_BoundedBehindHeldCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var arm atomic.Bool
		c, served := obsDial(t, identifyServer(t), 4, DialOptions{RawHook: func(string, []byte) {
			if arm.Load() {
				g.hold()
			}
		}})
		arm.Store(true)
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-g.entered
		for range 100 {
			ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
			if err := c.FlushObservations(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("FlushObservations behind a held callback = %v, want DeadlineExceeded", err)
			}
			cancel()
		}
		c.obs.mu.Lock()
		n := len(c.obs.items)
		c.obs.mu.Unlock()
		if n > c.obs.limit {
			t.Fatalf("the queue holds %d items behind the held callback, more than its capacity %d", n, c.obs.limit)
		}
		arm.Store(false)
		close(g.open)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := c.FlushObservations(ctx); err != nil {
			t.Fatalf("FlushObservations after the callback returned = %v", err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = waitServe(t, served)
	})
}

// C11: Close and Abort do not call the application's slog.Handler on
// their own goroutine: a handler that holds their record ("mms: closed",
// "mms: aborted") does not keep them past their context. At v1.18.0 they
// logged it synchronously and never returned.
func TestCloseAbort_LogHandlerHeldAtTheirRecord(t *testing.T) {
	for _, tc := range []struct {
		name, msg string
		end       func(*Client, context.Context) error
	}{
		{"Close", "mms: closed", (*Client).Close},
		{"Abort", "mms: aborted", (*Client).Abort},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGate()
				c, served := serveLoopback(t, identifyServer(t), DialOptions{Logger: slog.New(&gatedLog{msg: tc.msg, g: g})})
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				ended := make(chan error, 1)
				go func() { ended <- tc.end(c, ctx) }()
				time.Sleep(time.Second)
				select {
				case err := <-ended:
					if err != nil {
						t.Fatalf("%s = %v", tc.name, err)
					}
				default:
					t.Fatalf("%s is held by the application's log handler past its context", tc.name)
				}
				close(g.open)
				synctest.Wait()
				_ = waitServe(t, served)
			})
		})
	}
}

// stuckTransport is a Transport whose Receive, once armed, holds the PDU
// it read and returns only when release is closed: it watches neither
// its context nor Close.
type stuckTransport struct {
	Transport
	armed   atomic.Bool
	stuck   chan struct{} // closed when a Receive is held
	release chan struct{}
	closes  atomic.Int32
	once    sync.Once
}

func newStuckTransport(inner Transport) *stuckTransport {
	return &stuckTransport{Transport: inner, stuck: make(chan struct{}), release: make(chan struct{})}
}

func (s *stuckTransport) Receive(ctx context.Context) ([]byte, error) {
	data, err := s.Transport.Receive(ctx)
	if s.armed.Load() {
		s.once.Do(func() { close(s.stuck) })
		<-s.release
		return nil, errChanTransportClosed
	}
	return data, err
}

func (s *stuckTransport) Close() error {
	s.closes.Add(1)
	return s.Transport.Close()
}

// C11: Close does not wait past its context for a reader held in a
// Transport's Receive that watches neither its context nor Close. The
// transport is closed; the reader ends, and Done is closed, when Receive
// returns. At v1.18.0 Close waited for the reader without a bound.
func TestClose_ReaderHeldInTransport_ReturnsAtContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		clientConn, serverConn := loopbackPair()
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), serverConn) }()
		tr := newStuckTransport(clientConn)
		c, err := NewClient(context.Background(), tr, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		tr.armed.Store(true)
		sendReports(t, srv, 1) // the reader reads it and is held
		<-tr.stuck

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		ended := make(chan error, 1)
		go func() { ended <- c.Close(ctx) }()
		time.Sleep(time.Second)
		select {
		case err := <-ended:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Close = %v, want DeadlineExceeded", err)
			}
		default:
			t.Fatal("Close waits past its context for the reader held in the transport")
		}
		if tr.closes.Load() == 0 {
			t.Error("the transport was not closed")
		}
		select {
		case <-c.Done():
			t.Fatal("Done closed while the reader is held in Receive")
		default:
		}
		close(tr.release)
		<-c.Done()
		_ = waitServe(t, served)
	})
}

// C11 (reclaiming): when Close stops waiting for a held observation
// callback, at its bound, the observations still queued behind it are
// discarded at once, counted, and their payload copies released; that
// does not wait for the callback to return. At v1.18.0 they stayed queued, uncounted, until it
// returned.
func TestClose_DiscardsQueuedObservationsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var arm atomic.Bool
		c, served := obsDial(t, identifyServer(t), 64, DialOptions{RawHook: func(string, []byte) {
			if arm.Load() {
				g.hold()
			}
		}})
		arm.Store(true)
		for range 4 {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		<-g.entered
		synctest.Wait()
		c.obs.mu.Lock()
		queued := len(c.obs.items)
		c.obs.mu.Unlock()
		if queued == 0 {
			t.Fatal("nothing queued behind the held hook")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		ended := make(chan error, 1)
		go func() { ended <- c.Close(ctx) }()
		time.Sleep(time.Second)
		select {
		case err := <-ended:
			t.Logf("Close = %v", err)
		default:
			t.Fatal("Close did not return")
		}
		c.obs.mu.Lock()
		left, octets := len(c.obs.items), c.obs.bytes
		c.obs.mu.Unlock()
		if left != 0 || octets != 0 {
			t.Errorf("after Close: %d observations (%d octets) still queued behind the held callback, want none", left, octets)
		}
		if st := c.ObservationStats(); st.Dropped < uint64(queued) {
			t.Errorf("ObservationStats.Dropped = %d after Close, want at least the %d queued", st.Dropped, queued)
		}
		arm.Store(false)
		close(g.open)
		<-c.obs.done
		_ = waitServe(t, served)
	})
}

// C11 (reclaiming): the same for the reports queued behind a held
// InformationReportHandler: Close takes them out at once, counted in
// ReportStats.Discarded. At v1.18.0 they stayed queued until the handler
// returned.
func TestClose_DiscardsQueuedReportsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newReportSink()
		srv, c := queueClient(t, DialOptions{ReportQueue: ReportQueueOptions{Length: 8}}, sink)
		sendReports(t, srv, 1, 2, 3, 4) // the handler holds 1
		if st := c.ReportStats(); st.Queued != 3 {
			t.Fatalf("ReportStats = %+v, want 3 queued", st)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_ = c.Close(ctx)
		if st := c.ReportStats(); st.Queued != 0 || st.Discarded != 3 {
			t.Errorf("ReportStats after Close = %+v, want 0 queued and 3 discarded", st)
		}
		close(sink.gate)
		<-c.reports.done
	})
}

// C11: Close handles the observation lane also when it does not wait for
// a report handler that was running when it was called: the held
// ConnectionClosed observation is waited for within the context and then
// abandoned and accounted. At v1.18.0 Close returned at once without
// looking at the observation lane.
func TestClose_HandlerRunning_StillBoundsObservations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		sink := newReportSink()
		srv, c := queueClient(t, DialOptions{Metrics: closedObserver{g: g}}, sink)
		sendReports(t, srv, 1) // the handler holds it
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		_ = c.Close(ctx)
		if d := time.Since(start); d != 50*time.Millisecond {
			t.Errorf("Close took %v, want its context (50ms) waiting for the held ConnectionClosed observation", d)
		}
		<-g.entered
		if !c.obs.closedApp.holdsAbandoned() {
			t.Error("the held ConnectionClosed observation is not accounted as abandoned")
		}
		close(g.open)
		close(sink.gate)
		<-c.obs.done
		<-c.reports.done
	})
}

// C8: an observation callback that calls runtime.Goexit is recovered
// without calling the application's slog.Handler on the goroutine that is
// ending: the record is delivered by the restarted goroutine, in order,
// accounted, and never at the same time as another observation. At
// v1.18.0 the ending goroutine called the handler, unaccounted, while the
// new goroutine went on delivering.
func TestObservationQueue_GoexitRecordQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		// held is set while the log handler holds the record of the
		// Goexit; a RawHook observation delivered meanwhile overlaps it.
		var held atomic.Bool
		var overlap atomic.Int32
		var once goexitOnce
		var arm atomic.Bool
		log := &funcHandler{handle: func(r slog.Record) {
			if r.Message == "mms: an observation callback called runtime.Goexit; observations go on" {
				held.Store(true)
				defer held.Store(false)
				g.hold()
			}
		}}
		c, served := obsDial(t, identifyServer(t), 16, DialOptions{Logger: slog.New(log), RawHook: func(string, []byte) {
			if held.Load() {
				overlap.Add(1)
			}
			if arm.Load() {
				once.maybe()
			}
		}})
		arm.Store(true)
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-g.entered
		arm.Store(false)
		if c.obs.app.mark() == 0 {
			t.Error("the log handler called after the Goexit runs unaccounted")
		}
		for range 3 {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		if n := overlap.Load(); n != 0 {
			t.Errorf("observation callbacks overlapped %d times with the held log handler", n)
		}
		close(g.open)
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = waitServe(t, served)
	})
}

// funcHandler is a slog.Handler that calls handle for every record.
type funcHandler struct{ handle func(slog.Record) }

func (h *funcHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *funcHandler) Handle(_ context.Context, r slog.Record) error {
	h.handle(r)
	return nil
}
func (h *funcHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *funcHandler) WithGroup(string) slog.Handler      { return h }

// C8: a report handler that calls runtime.Goexit is recovered and report
// delivery goes on while the application's slog.Handler holds the record
// of the Goexit. At v1.18.0 the delivery goroutine logged the record
// before it restarted itself, so a held handler stopped report delivery.
func TestReportDelivery_GoexitRecordDoesNotStopDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{Logger: slog.New(&gatedLog{msg: "mms: InformationReportHandler called runtime.Goexit; report lost", g: g})})
		var once goexitOnce
		got := make(chan int64, 4)
		c.OnInformationReport(func(ind *InformationReportIndication) {
			once.maybe()
			v, _ := ind.Values[0].Int64()
			got <- v
		})
		synctest.Wait()
		sendReports(t, srv, 1, 2)
		select {
		case v := <-got:
			if v != 2 {
				t.Errorf("delivered %d, want 2", v)
			}
		default:
			t.Fatal("report delivery stopped behind the log handler holding the Goexit record")
		}
		close(g.open)
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = waitServe(t, served)
	})
}

// C1: an InformationReportInterceptor that blocks holds no response:
// confirmed requests complete while it is held. At v1.18.0 it ran on the
// reader, and every response waited for it.
func TestInterceptor_HeldHoldsNoResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		sink := newReportSink()
		close(sink.gate)
		srv, c := queueClient(t, DialOptions{}, sink)
		c.SetInformationReportInterceptor(func(*InformationReportIndication) bool {
			g.hold()
			return false
		})
		sendReports(t, srv, 1)
		<-g.entered
		done := getDomains(c)
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("GetNameList while the interceptor is held = %v", err)
			}
		default:
			t.Fatal("a held interceptor holds the response of an unrelated request")
		}
		close(g.open)
		_ = c.Abort(context.Background())
		synctest.Wait()
	})
}
