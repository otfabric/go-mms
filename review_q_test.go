// SPDX-License-Identifier: MIT

package mms

// Independent review of v1.18.0 (otfabric/engineering ADR-0021 Decision 6)
// and the maintainer's rulings of 2026-12-04. Each test pins one finding
// (R1..R6, Q2, Q3) and fails at v1.18.0 (86e05bfb). All are deterministic:
// testing/synctest with gated callbacks; a hang is detected by a fake-time
// bound, never by a sleep. Gates are opened before each test ends, so the
// goleak check of TestMain stays unconditional.

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// reviewBound is the fake-time bound after which a call that has not
// returned is reported as unbounded. Library budgets are seconds.
const reviewBound = time.Hour

// returnsWithin runs fn on its own goroutine and reports whether it
// returned within d of fake time. done is closed when fn returns, so the
// caller can join it after opening its gates.
func returnsWithin(d time.Duration, fn func()) (ok bool, done <-chan struct{}) {
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		fn()
	}()
	select {
	case <-ch:
		return true, ch
	case <-time.After(d):
		return false, ch
	}
}

// msgGateLog holds every Handle of a record whose message is msg at g
// and counts how many are held at once.
type msgGateLog struct {
	msg  string
	g    *gate
	held atomic.Int32
	max  atomic.Int32
}

func (h *msgGateLog) Enabled(context.Context, slog.Level) bool { return true }

func (h *msgGateLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message == h.msg {
		n := h.held.Add(1)
		for {
			m := h.max.Load()
			if n <= m || h.max.CompareAndSwap(m, n) {
				break
			}
		}
		h.g.hold()
		h.held.Add(-1)
	}
	return nil
}
func (h *msgGateLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *msgGateLog) WithGroup(string) slog.Handler      { return h }

// R1. FlushObservations puts a marker in the observation queue without
// the queue's capacity check (observation.go:230-240). A caller that
// gives up on a flush (its context ends) leaves the marker behind a
// blocked callback, so markers pile up without bound, and they take the
// places of real observations (fitsLocked counts them).
func TestReviewR1_FlushMarkersBoundedByCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var arm atomic.Bool
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{
			ObservationQueue: ObservationQueueOptions{Length: 8},
			RawHook: func(string, []byte) {
				if arm.Load() {
					g.hold()
				}
			},
		})
		synctest.Wait()
		arm.Store(true)
		if err := <-getDomains(c); err != nil { // its send observation is held
			t.Fatal(err)
		}
		<-g.entered

		expired, cancel := context.WithCancel(context.Background())
		cancel()
		for range 1000 {
			_ = c.FlushObservations(expired)
		}
		c.obs.mu.Lock()
		n := len(c.obs.items)
		c.obs.mu.Unlock()
		if n > c.obs.limit {
			t.Errorf("observation queue holds %d entries after 1000 abandoned flushes; its capacity is %d", n, c.obs.limit)
		}
		before := c.ObservationStats().Dropped
		if err := <-getDomains(c); err != nil { // two observations, room for them
			t.Fatal(err)
		}
		if d := c.ObservationStats().Dropped - before; d != 0 {
			t.Errorf("%d observations dropped with %d of %d places free: flush markers took their places", d, c.obs.limit-2, c.obs.limit)
		}

		close(g.open)
		_ = c.Close(context.Background())
		<-c.reports.done // the report lane has ended (a handler in hand is abandoned by Close)
		_ = waitServe(t, served)
	})
}

// R2. Close and Abort log their end ("mms: closed", "mms: aborted";
// mms.go:393-401) through the application's slog.Handler, synchronously,
// after their bounded waits. A handler that blocks keeps them from
// returning past their context. Server.Shutdown does the same
// ("mms: server shut down", server.go:953).
func TestReviewR2_EndLogDoesNotHoldCloseAbortShutdown(t *testing.T) {
	for _, tc := range []struct {
		name, msg string
		call      func(c *Client, srv *Server, ctx context.Context)
	}{
		{"Close", "mms: closed", func(c *Client, _ *Server, ctx context.Context) { _ = c.Close(ctx) }},
		{"Abort", "mms: aborted", func(c *Client, _ *Server, ctx context.Context) { _ = c.Abort(ctx) }},
		{"Shutdown", "mms: server shut down", func(_ *Client, srv *Server, ctx context.Context) { _ = srv.Shutdown(ctx) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := &msgGateLog{msg: tc.msg, g: newGate()}
				srv := NewServer(ServerOptions{Logger: slog.New(h)})
				c, served := serveLoopback(t, srv, DialOptions{Logger: slog.New(h)})
				synctest.Wait()
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				ok, done := returnsWithin(reviewBound, func() { tc.call(c, srv, ctx) })
				if !ok {
					t.Errorf("%s(ctx 50ms) has not returned after %v: it waits for the application's slog.Handler (%q)", tc.name, reviewBound, tc.msg)
				}
				close(h.g.open)
				<-done
				_ = c.Abort(context.Background())
				_ = srv.Shutdown(context.Background())
				_ = waitServe(t, served)
			})
		})
	}
}

// heldTransport wraps a Transport. Once armed, Receive blocks at its gate
// and ignores its context and Close (holdRecv), or Close blocks at its
// gate (holdClose). It is a transport extension: application code.
type heldTransport struct {
	Transport
	holdRecv, holdClose atomic.Bool
	g                   *gate
}

func (h *heldTransport) Receive(ctx context.Context) ([]byte, error) {
	if h.holdRecv.Load() {
		h.g.hold()
		return nil, errors.New("released")
	}
	return h.Transport.Receive(ctx)
}

func (h *heldTransport) Close() error {
	if h.holdClose.Load() {
		h.g.hold()
	}
	return h.Transport.Close()
}

// R3. Past its context, Close closes the transport and then joins the
// reader without a bound unless application code runs on it
// (joinReaderPastBound, mms.go:447-465). A custom Transport is a
// transport extension (concurrency.md execution models: "Close waits for
// them only within its bound"); its Receive that ignores the context and
// Close keeps Close from returning. A Transport.Close that blocks is
// called synchronously by Close and Abort (mms.go:388, 437) and holds
// them the same way.
func TestReviewR3_CustomTransportBoundedByClose(t *testing.T) {
	for _, tc := range []struct {
		name string
		arm  func(h *heldTransport)
		call func(c *Client, ctx context.Context)
	}{
		{"Receive/Close", func(h *heldTransport) { h.holdRecv.Store(true) }, func(c *Client, ctx context.Context) { _ = c.Close(ctx) }},
		{"Receive/Abort", func(h *heldTransport) { h.holdRecv.Store(true) }, func(c *Client, ctx context.Context) { _ = c.Abort(ctx) }},
		{"Close/Close", func(h *heldTransport) { h.holdClose.Store(true) }, func(c *Client, ctx context.Context) { _ = c.Close(ctx) }},
		{"Close/Abort", func(h *heldTransport) { h.holdClose.Store(true) }, func(c *Client, ctx context.Context) { _ = c.Abort(ctx) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewServer(ServerOptions{})
				clientConn, serverConn := loopbackPair()
				served := make(chan error, 1)
				go func() { served <- srv.Serve(context.Background(), serverConn) }()
				h := &heldTransport{Transport: clientConn, g: newGate()}
				c, err := NewClient(context.Background(), h, DialOptions{})
				if err != nil {
					t.Fatal(err)
				}
				tc.arm(h)
				if tc.name[:7] == "Receive" {
					// The reader's next Receive is held: send it a PDU
					// to read so that it enters a fresh Receive.
					go func() { _, _ = c.Identify(context.Background()) }()
				}
				synctest.Wait()
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				ok, done := returnsWithin(reviewBound, func() { tc.call(c, ctx) })
				if !ok {
					t.Errorf("%s: has not returned %v after its 50ms context: it waits for the transport extension without a bound", tc.name, reviewBound)
				}
				close(h.g.open)
				<-done
				_ = clientConn.Close()
				_ = serverConn.Close()
				_ = srv.Shutdown(context.Background())
				_ = waitServe(t, served)
			})
		})
	}
}

// R4. When Close stops waiting for a held observation callback it sets
// the lane's stop flag and returns; the observations still queued, and
// their payload copies (up to 4 MiB), stay in the queue, and are counted
// as dropped only when the held callback returns (observation.go:339-341,
// mms.go:518-531). Accounting and reclaiming must not depend on the
// blocked callback.
func TestReviewR4_CloseAccountsAndReclaimsQueuedObservations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var arm atomic.Bool
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{RawHook: func(string, []byte) {
			if arm.Load() {
				g.hold()
			}
		}})
		synctest.Wait()
		arm.Store(true)
		for range 5 { // 10 observations; the first is held
			if err := <-getDomains(c); err != nil {
				t.Fatal(err)
			}
		}
		<-g.entered
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_ = c.Close(ctx)

		c.obs.mu.Lock()
		queued, octets := len(c.obs.items), c.obs.bytes
		c.obs.mu.Unlock()
		if queued != 0 || octets != 0 {
			t.Errorf("after Close returned, %d observations (%d payload octets) are still queued behind the held callback", queued, octets)
		}
		if st := c.ObservationStats(); st.Dropped+st.Delivered < uint64(queued) || st.Dropped < 9 {
			t.Errorf("after Close returned, Dropped = %d; the observations Close discarded (at least 9) are not accounted until the held callback returns", st.Dropped)
		}
		close(g.open)
		<-c.obs.done
		_ = waitServe(t, served)
	})
}

// R5. waitReader returns early when the reader or the report delivery
// goroutine ran application code when Close started (mms.go:497-500,
// 509-511): it then neither drains nor stops the observation lane, and a
// held observation callback is not accounted as abandoned.
func TestReviewR5_EarlyReturnStillEndsObservationLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hook, handler := newGate(), newGate()
		var arm atomic.Bool
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{RawHook: func(string, []byte) {
			if arm.Load() {
				hook.hold()
			}
		}})
		c.OnInformationReport(func(*InformationReportIndication) { handler.hold() })
		synctest.Wait()
		arm.Store(true)
		sendReports(t, srv, 1) // the hook holds its observation, the handler the report
		<-hook.entered
		<-handler.entered
		if err := <-getDomains(c); err != nil { // two more observations queued
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_ = c.Close(ctx) // not from either callback
		if !c.obs.app.holdsAbandoned() {
			t.Error("Close returned without accounting the held observation callback as abandoned (the lane was skipped)")
		}
		if !c.obs.stop.Load() {
			t.Error("Close returned without stopping the observation lane: what is queued is delivered after Close returned")
		}
		close(hook.open)
		close(handler.open)
		<-c.obs.done
		<-c.reports.done
		_ = waitServe(t, served)
	})
}

// R6. The observation worker recovers a callback's runtime.Goexit by
// starting a replacement and then logging through the application's
// handler (observation.go:319-328). A handler that blocks keeps the old
// worker; each further Goexit adds one more, without bound (requirement
// 4: a goroutine blocked in application code is not replaced).
func TestReviewR6_GoexitRecoveryDoesNotPileUpWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &msgGateLog{msg: "mms: an observation callback called runtime.Goexit; observations go on", g: newGate()}
		var arm atomic.Bool
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{
			Logger: slog.New(h),
			RawHook: func(string, []byte) {
				if arm.Load() {
					runtime.Goexit()
				}
			},
		})
		synctest.Wait()
		arm.Store(true)
		sendReports(t, srv, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10) // peer-paced: one observation each
		synctest.Wait()
		if n := h.max.Load(); n > 1 {
			t.Errorf("%d observation workers are held in the application's logger at once after 10 Goexits; want at most 1", n)
		}
		close(h.g.open)
		_ = c.Close(context.Background())
		<-c.reports.done // the report lane has ended (a handler in hand is abandoned by Close)
		_ = waitServe(t, served)
	})
}

// R6 (report lane). The report delivery goroutine logs a handler's
// runtime.Goexit through the application's handler before it starts its
// replacement (report_queue.go:319-328). While that handler blocks,
// nothing closes the queue's done channel, and Close with a context that
// has no deadline waits for it for good (mms.go:512).
func TestReviewR6_ReportGoexitLoggerDoesNotHoldClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &msgGateLog{msg: "mms: InformationReportHandler called runtime.Goexit; report lost", g: newGate()}
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{Logger: slog.New(h)})
		c.OnInformationReport(func(*InformationReportIndication) { runtime.Goexit() })
		synctest.Wait()
		sendReports(t, srv, 1)
		<-h.g.entered
		ok, done := returnsWithin(reviewBound, func() { _ = c.Close(context.Background()) })
		if !ok {
			t.Errorf("Close(context.Background()) has not returned after %v: it waits for the report lane held in the application's logger", reviewBound)
		}
		close(h.g.open)
		<-done
		_ = waitServe(t, served)
	})
}

// Q3. Close must attempt a bounded drain that does not rest on the
// caller's context. With a context that has no deadline, Close waits for
// the ConnectionClosed observation (a callback that starts after Close
// was called) without a bound (mms.go:518-527).
func TestReviewQ3_CloseBoundedWithoutDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		srv := NewServer(ServerOptions{})
		c, served := serveLoopback(t, srv, DialOptions{Metrics: closedObserver{g: g}})
		synctest.Wait()
		ok, done := returnsWithin(reviewBound, func() { _ = c.Close(context.Background()) })
		if !ok {
			t.Errorf("Close(context.Background()) has not returned after %v: it waits for the held ConnectionClosed observation without a bound", reviewBound)
		}
		close(g.open)
		<-done
		_ = waitServe(t, served)
	})
}

// Q2. The InformationReportInterceptor runs on the reader
// (mms.go:1488-1502). One that blocks holds every confirmed response of
// the client, unrelated to any control, and the Conclude-Response, so
// Close with a context that has no deadline never returns. The ordering
// that IEC 61850-8-1:2011 20.8.5 needs (the LastApplError report before
// the Write.response- of the Operate it qualifies) does not need either.
func TestReviewQ2_InterceptorHoldsNoUnrelatedResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{})
		c.SetInformationReportInterceptor(func(*InformationReportIndication) bool {
			g.hold()
			return true
		})
		synctest.Wait()
		sendReports(t, srv, 1)
		<-g.entered

		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := c.GetNameList(ctx, NameListRequest{ObjectClass: ObjectClassDomain, Scope: ObjectScopeVMD}); err != nil {
			t.Errorf("GetNameList, unrelated to any control, while the interceptor is held: %v", err)
		}
		ok, done := returnsWithin(reviewBound, func() { _ = c.Close(context.Background()) })
		if !ok {
			t.Errorf("Close(context.Background()) from another goroutine has not returned after %v while the interceptor is held", reviewBound)
		}
		close(g.open)
		<-done
		_ = waitServe(t, served)
	})
}

// MMS-8 residual (C4, ruling: no exception rests on a caller's context).
// Shutdown called from a server callback with a context other than the
// callback's (here one without a deadline, which the test cancels only to
// clean up) waits for the caller's own request, which only its caller can
// end: it returns only when that context ends.
func TestReviewMMS8_ShutdownFromCallbackWithoutItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var srv *Server
		shut := make(chan struct{})
		other, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv = reentryServer(t, func(context.Context) (*Value, error) {
			defer close(shut)
			_ = srv.Shutdown(other)
			return NewInteger(1), nil
		})
		c, served := serveLoopback(t, srv, DialOptions{})
		go func() { _, _ = c.Read(context.Background(), ReadRequest{DomainID: "LD", ItemID: "v"}) }()
		select {
		case <-shut:
		case <-time.After(reviewBound):
			t.Errorf("Shutdown(ctx without deadline) called from a Variable's Read has not returned after %v: it waits for its own request", reviewBound)
		}
		cancel()
		<-shut
		_ = c.Abort(context.Background())
		_ = waitServe(t, served)
	})
}

// MMS-7 residual (ReportWait). The wait for room is bounded per report,
// not per response: a handler that takes each report a little faster
// than WaitTimeout keeps the reader waiting for every report, so a
// response behind a burst of reports is held for the burst times the
// handler's pace. Here 20 reports before the response at 900ms each.
func TestReviewMMS7_ReportWaitBoundsTheResponseNotOnlyEachReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		if err := srv.RegisterDomain("LD"); err != nil {
			t.Fatal(err)
		}
		c, served := serveLoopback(t, srv, DialOptions{ReportQueue: ReportQueueOptions{Length: 1, Full: ReportWait, WaitTimeout: time.Second}})
		c.OnInformationReport(func(*InformationReportIndication) { time.Sleep(900 * time.Millisecond) })
		synctest.Wait()
		sc := srv.Connections()[0]
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			for i := range 20 {
				_ = sc.SendInformationReport(context.Background(), &InformationReportRequest{
					Variables: []ObjectName{{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "v"}},
					Values:    []*Value{NewInteger(int64(i))},
				})
			}
		}()
		synctest.Wait()
		start := time.Now()
		if err := <-getDomains(c); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("GetNameList took %v behind 20 reports with ReportWait (WaitTimeout 1s): the reader waited for the handler's pace", d)
		}
		<-sent
		synctest.Wait()
		_ = c.Close(context.Background())
		<-c.reports.done // the report lane has ended (a handler in hand is abandoned by Close)
		_ = waitServe(t, served)
	})
}
