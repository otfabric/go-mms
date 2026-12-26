// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// heldLog is a slog.Handler that blocks until hold is closed.
type heldLog struct{ hold chan struct{} }

func (h heldLog) Enabled(context.Context, slog.Level) bool  { <-h.hold; return true }
func (h heldLog) Handle(context.Context, slog.Record) error { return nil }
func (h heldLog) WithAttrs([]slog.Attr) slog.Handler        { return h }
func (h heldLog) WithGroup(string) slog.Handler             { return h }

// heldRequestMetrics blocks in ObserveRequest until hold is closed.
type heldRequestMetrics struct {
	NopMetrics
	hold chan struct{}
}

func (m heldRequestMetrics) ObserveRequest(RequestEvent) { <-m.hold }

func allowAll(context.Context, AuthorizationRequest) error { return nil }

// OBS-R03: on the server, a Logger and a Metrics that both block neither
// delay nor drop a security event; each loss is counted apart.
func TestServer_BlockedLoggerAndMetricsDoNotHoldSecurityEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		var events atomic.Int64
		srv := NewServer(ServerOptions{
			Logger: slog.New(heldLog{hold}), Metrics: heldRequestMetrics{hold: hold}, Authorize: allowAll,
			SecurityEvents: func(SecurityEvent) { events.Add(1) },
		})
		srv.HandleIdentify(identifyAnything)
		c, served := serveLoopback(t, srv, DialOptions{})
		const n = 1000
		for range n {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		// One decision per request, the authentication or acceptance before.
		if got := events.Load(); got < n || srv.DroppedSecurityEvents() != 0 {
			t.Errorf("%d security events delivered, %d dropped, while the Logger and Metrics block; want %d or more, none dropped", got, srv.DroppedSecurityEvents(), n)
		}
		if srv.DroppedLogRecords() == 0 || srv.DroppedMetricsEvents() == 0 {
			t.Errorf("log records dropped %d, metrics events %d; want both counted", srv.DroppedLogRecords(), srv.DroppedMetricsEvents())
		}
		close(hold)
		_ = c.Close(context.Background())
		_ = waitServe(t, served)
		_ = srv.Shutdown(context.Background())
	})
}

// OBS-R03: a flood of security events with a SecurityEvents that blocks is
// bounded and counted, and costs no log record and no metrics event.
func TestServer_SecurityEventFloodBoundedAndCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		srv := NewServer(ServerOptions{Authorize: allowAll, SecurityEvents: func(SecurityEvent) { <-hold }})
		srv.HandleIdentify(identifyAnything)
		c, served := serveLoopback(t, srv, DialOptions{})
		const n = 1000
		for range n {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		if d := srv.DroppedSecurityEvents(); d < n-257 || srv.DroppedLogRecords() != 0 || srv.DroppedMetricsEvents() != 0 {
			t.Errorf("dropped %d security events, %d log records, %d metrics events; want at least %d, 0, 0", d, srv.DroppedLogRecords(), srv.DroppedMetricsEvents(), n-257)
		}
		close(hold)
		_ = c.Close(context.Background())
		_ = waitServe(t, served)
		_ = srv.Shutdown(context.Background())
	})
}

// closedNotice is a Metrics that tells when ConnectionClosed came.
type closedNotice struct {
	NopMetrics
	at chan time.Time
}

func (m closedNotice) ObserveConnection(e ConnectionEvent) {
	if e.State == ConnectionClosed {
		m.at <- time.Now()
	}
}

// blockedHookClient returns a client whose RawHook blocks for the PDUs
// after the association until hold is closed.
func blockedHookClient(t *testing.T, m Metrics) (c *Client, sv Transport, served <-chan error, hold chan struct{}) {
	t.Helper()
	srv := identifyServer(t)
	cl, sr := loopbackPair()
	ch := make(chan error, 1)
	go func() { ch <- srv.Serve(context.Background(), sr) }()
	hold = make(chan struct{})
	var armed atomic.Bool
	c, err := NewClient(context.Background(), cl, DialOptions{Metrics: m, RawHook: func(string, []byte) {
		if armed.Load() {
			<-hold
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	if _, err := c.Identify(context.Background()); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	return c, sr, ch, hold
}

// OBS-R03: a RawHook that blocks delays the ConnectionClosed observation
// by at most closedOrderWait. Before v1.27.0 it held it for good.
func TestClient_BlockedRawHookDoesNotHoldConnectionClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := closedNotice{at: make(chan time.Time, 1)}
		c, sv, served, hold := blockedHookClient(t, m)
		start := time.Now()
		_ = sv.Close()
		<-c.Done()
		select {
		case at := <-m.at:
			if d := at.Sub(start); d != closedOrderWait {
				t.Errorf("ConnectionClosed after %v, want %v", d, closedOrderWait)
			}
		case <-time.After(24 * time.Hour):
			t.Errorf("ConnectionClosed not delivered a day after the association ended; %+v", c.ObservationStats())
		}
		_ = c.Close(context.Background())
		if st := c.ObservationStats(); st.DroppedConnectionClosed != 0 {
			t.Errorf("%+v, want no ConnectionClosed dropped", st)
		}
		close(hold)
		_ = waitServe(t, served)
	})
}

// OBS-R03: Abort gives up a RawHook that was running and still delivers
// ConnectionClosed before it returns.
func TestAbort_BlockedRawHookDeliversConnectionClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := closedNotice{at: make(chan time.Time, 1)}
		c, _, served, hold := blockedHookClient(t, m)
		start := time.Now()
		_ = c.Abort(context.Background())
		if d := time.Since(start); d != 0 || len(m.at) != 1 {
			t.Errorf("Abort returned after %v with %d ConnectionClosed delivered; want at once, 1", d, len(m.at))
		}
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("%+v, want the RawHook abandoned", st)
		}
		close(hold)
		_ = waitServe(t, served)
	})
}

// OBS-R03: a Close whose bound ends while a RawHook blocks still delivers
// the ConnectionClosed observation, however short the bound; the RawHook is
// abandoned.
func TestClose_BlockedRawHookDeliversConnectionClosed(t *testing.T) {
	for _, d := range []time.Duration{time.Millisecond, closedOrderWait / 2, closedOrderWait, 2 * closedOrderWait} {
		t.Run(d.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := closedNotice{at: make(chan time.Time, 1)}
				c, _, served, hold := blockedHookClient(t, m)
				ctx, cancel := context.WithTimeout(context.Background(), d)
				defer cancel()
				start := time.Now()
				_ = c.Close(ctx)
				if took := time.Since(start); took > d+receiveGraceRaw+closedGrace {
					t.Errorf("Close took %v with a bound of %v", took, d)
				}
				if d == closedOrderWait {
					// Both timers fire at the same instant. When the
					// order's fires first, the observation is already
					// running at the bound: Close does not wait for it,
					// and it is delivered all the same.
					synctest.Wait()
				}
				if st := c.ObservationStats(); st.DroppedConnectionClosed != 0 || len(m.at) != 1 {
					t.Errorf("%+v, %d delivered; want ConnectionClosed delivered", st, len(m.at))
				}
				if st := c.CloseStats(); st.Running != 1 {
					t.Errorf("CloseStats %+v, want the RawHook abandoned", st)
				}
				close(hold)
				_ = waitServe(t, served)
				<-c.obs.done
			})
		})
	}
}

// OBS-R03: a ConnectionClosed observation lost with a reader that Close or
// Abort gave up is counted, at once and once.
func TestAbort_DroppedConnectionClosedCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := identifyServer(t)
		cl, sv := loopbackPair()
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), sv) }()
		r := &receiveArmed{Transport: cl, hold: make(chan struct{})}
		m := closedNotice{at: make(chan time.Time, 1)}
		c, err := NewClient(context.Background(), r, DialOptions{Metrics: m})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		r.deaf.Store(true)
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = c.Abort(context.Background())
		for _, when := range []string{"after Abort", "after the reader returned"} {
			if st := c.ObservationStats(); st.DroppedConnectionClosed != 1 || len(m.at) != 0 {
				t.Errorf("%s: %+v, %d delivered; want one ConnectionClosed dropped", when, st, len(m.at))
			}
			if when == "after Abort" {
				close(r.hold)
				<-c.readerDone
			}
		}
		_ = waitServe(t, served)
	})
}

// slowReceive delays what Receive returns once armed.
type slowReceive struct {
	Transport
	d     time.Duration
	armed atomic.Bool
}

func (s *slowReceive) Receive(ctx context.Context) ([]byte, error) {
	b, err := s.Transport.Receive(ctx)
	if s.armed.Load() {
		time.Sleep(s.d)
	}
	return b, err
}

type closedMetrics struct {
	NopMetrics
	f func()
}

func (m closedMetrics) ObserveConnection(e ConnectionEvent) {
	if e.State == ConnectionClosed {
		m.f()
	}
}

// With callbacks that return, ConnectionClosed is the last observation
// however long the peer takes for the release.
func TestClose_ConnectionClosedLastWithSlowPeer(t *testing.T) {
	for _, tc := range []struct{ delay, drain time.Duration }{
		{1200 * time.Millisecond, 0}, {40 * time.Millisecond, 50 * time.Millisecond},
	} {
		synctest.Test(t, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			add := func(s string) { mu.Lock(); got = append(got, s); mu.Unlock() }
			srv := identifyServer(t)
			cl, sv := loopbackPair()
			served := make(chan error, 1)
			go func() { served <- srv.Serve(context.Background(), sv) }()
			tr := &slowReceive{Transport: cl, d: tc.delay}
			c, err := NewClient(context.Background(), tr, DialOptions{DrainTimeout: tc.drain,
				Metrics: closedMetrics{f: func() { add("closed") }}, RawHook: func(d string, _ []byte) { add(d) }})
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			tr.armed.Store(true)
			_ = c.Close(context.Background())
			_ = waitServe(t, served)
			mu.Lock()
			defer mu.Unlock()
			if len(got) == 0 || got[len(got)-1] != "closed" {
				t.Errorf("delay %v, DrainTimeout %v: observations %v, want ConnectionClosed last", tc.delay, tc.drain, got)
			}
		})
	}
}

// exitOnSend ends the calling goroutine in Send once armed.
type exitOnSend struct {
	Transport
	armed atomic.Bool
}

func (e *exitOnSend) Send(ctx context.Context, b []byte) error {
	if e.armed.Load() {
		runtime.Goexit()
	}
	return e.Transport.Send(ctx, b)
}

// C10: a Send that calls runtime.Goexit in Close or Abort leaves neither
// the association up nor a goroutine of the client, and the
// ConnectionClosed observation is delivered.
func TestClose_GoexitInSendEndsTheClient(t *testing.T) {
	hook := func(string, []byte) {}
	for name, opts := range map[string]DialOptions{
		"RawHook": {RawHook: hook}, "Logger": {Logger: slog.New(slog.DiscardHandler)},
		"both": {RawHook: hook, Logger: slog.New(slog.DiscardHandler)},
	} {
		for _, abort := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s abort=%v", name, abort), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					m := closedNotice{at: make(chan time.Time, 1)}
					opts := opts
					opts.Metrics = m
					srv := identifyServer(t)
					cl, sv := loopbackPair()
					served := make(chan error, 1)
					go func() { served <- srv.Serve(context.Background(), sv) }()
					tr := &exitOnSend{Transport: cl}
					c, err := NewClient(context.Background(), tr, opts)
					if err != nil {
						t.Fatal(err)
					}
					tr.armed.Store(true)
					ended := make(chan struct{})
					go func() {
						defer close(ended)
						if abort {
							_ = c.Abort(context.Background())
						} else {
							_ = c.Close(context.Background())
						}
					}()
					<-ended
					_ = waitServe(t, served)
					<-c.Done()
					<-c.obs.done
					if len(m.at) != 1 {
						t.Errorf("ConnectionClosed not delivered: %+v", c.ObservationStats())
					}
				})
			})
		}
	}
}
