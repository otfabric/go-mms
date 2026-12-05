// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// laneHeldMetrics holds the first ObserveRequest at its gate and counts
// every call.
type laneHeldMetrics struct {
	NopMetrics
	g     *gate
	calls atomic.Int64
}

func (m *laneHeldMetrics) ObserveRequest(RequestEvent) {
	if m.calls.Add(1) == 1 {
		m.g.hold()
	}
}

// laneHeldHandler is a slog.Handler that holds its first record at its
// gate and counts every record.
type laneHeldHandler struct {
	g     *gate
	calls *atomic.Int64
}

func (h laneHeldHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h laneHeldHandler) Handle(context.Context, slog.Record) error {
	if h.calls.Add(1) == 1 {
		h.g.hold()
	}
	return nil
}
func (h laneHeldHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h laneHeldHandler) WithGroup(string) slog.Handler      { return h }

// C11: Server.Shutdown ends the lanes of the Logger, the SecurityEvents
// and the Metrics within its bound. A call held on a lane when Shutdown
// runs is waited for until DrainTimeout, then counted in Abandoned and
// AbandonedRunning until it returns; what is queued behind it is
// discarded, counted in the lane's Dropped counter, and never handed to
// the application after Shutdown returned. Before v1.22.0 Shutdown did
// not touch the lanes: it counted nothing, and the queued calls ran
// whenever the held one returned.
func TestServer_ShutdownBoundsAndAccountsTheLanes(t *testing.T) {
	for _, name := range []string{"Metrics", "Logger", "SecurityEvents"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const bound = time.Second
				g := newGate()
				var calls atomic.Int64
				opts := ServerOptions{DrainTimeout: bound}
				var dropped func(*Server) uint64
				switch name {
				case "Metrics":
					m := &laneHeldMetrics{g: g}
					opts.Metrics = m
					dropped = (*Server).DroppedMetricsEvents
					defer func() { calls.Store(m.calls.Load()) }()
				case "Logger":
					opts.Logger = slog.New(laneHeldHandler{g: g, calls: &calls})
					dropped = (*Server).DroppedLogRecords
				case "SecurityEvents":
					opts.SecurityEvents = func(SecurityEvent) {
						if calls.Add(1) == 1 {
							g.hold()
						}
					}
					dropped = (*Server).DroppedSecurityEvents
				}
				count := func() int64 {
					if m, ok := opts.Metrics.(*laneHeldMetrics); ok {
						return m.calls.Load()
					}
					return calls.Load()
				}
				srv := NewServer(opts)
				srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
					return &ServerIdentity{Vendor: "v", Model: "m", Revision: "r"}, nil
				})
				c, served := serveLoopback(t, srv, DialOptions{})
				for range 5 {
					if _, err := c.Identify(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				<-g.entered
				_ = c.Close(context.Background())
				_ = waitServe(t, served)
				start := time.Now()
				err := srv.Shutdown(context.Background())
				if d := time.Since(start); d != bound {
					t.Errorf("Shutdown returned after %v (%v), want DrainTimeout %v", d, err, bound)
				}
				before := count()
				if srv.Abandoned() != 1 || srv.AbandonedRunning() != 1 || dropped(srv) == 0 {
					t.Errorf("after Shutdown with a %s call held: Abandoned %d, AbandonedRunning %d, Dropped %d; want 1, 1 and the queued calls dropped",
						name, srv.Abandoned(), srv.AbandonedRunning(), dropped(srv))
				}
				close(g.open)
				synctest.Wait()
				if after := count(); after != before {
					t.Errorf("%d %s calls ran after Shutdown returned, want none", after-before, name)
				}
				if srv.AbandonedRunning() != 0 || srv.Abandoned() != 1 {
					t.Errorf("after the held call returned: Abandoned %d, AbandonedRunning %d; want 1, 0", srv.Abandoned(), srv.AbandonedRunning())
				}
			})
		})
	}
}

// slowMetrics takes delay for every request event and counts them.
type slowMetrics struct {
	NopMetrics
	delay time.Duration
	calls atomic.Int64
}

func (m *slowMetrics) ObserveRequest(RequestEvent) {
	time.Sleep(m.delay)
	m.calls.Add(1)
}

// C11: Shutdown hands what is queued on a lane to a slow but working
// callback before it returns, within its bound: nothing is dropped or
// abandoned, and no call runs after Shutdown returned.
func TestServer_ShutdownDeliversWhatTheLanesHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &slowMetrics{delay: 100 * time.Millisecond}
		srv := NewServer(ServerOptions{Metrics: m, DrainTimeout: 5 * time.Second})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			return &ServerIdentity{}, nil
		})
		c, served := serveLoopback(t, srv, DialOptions{})
		for range 5 {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		_ = c.Close(context.Background())
		_ = waitServe(t, served)
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown = %v", err)
		}
		n := m.calls.Load()
		synctest.Wait()
		if n != 5 || m.calls.Load() != 5 {
			t.Errorf("%d request events handed over when Shutdown returned, %d later; want all 5 before", n, m.calls.Load())
		}
		if srv.Abandoned() != 0 || srv.DroppedMetricsEvents() != 0 {
			t.Errorf("Abandoned %d, DroppedMetricsEvents %d; want 0, 0", srv.Abandoned(), srv.DroppedMetricsEvents())
		}
		// A record or event after Shutdown is dropped, counted.
		srv.metrics.ObserveRequest(RequestEvent{})
		synctest.Wait()
		if m.calls.Load() != 5 || srv.DroppedMetricsEvents() != 1 {
			t.Errorf("after Shutdown: %d calls, DroppedMetricsEvents %d; want 5, 1", m.calls.Load(), srv.DroppedMetricsEvents())
		}
	})
}

// heldCloseFiles holds FileProvider.Close at its gate.
type heldCloseFiles struct {
	*memFileProvider
	g *gate
}

func (p heldCloseFiles) Close(ctx context.Context, h FileHandle) error {
	p.g.hold()
	return p.memFileProvider.Close(ctx, h)
}

// C11: a Serve held in application code outside a request, here the
// FileProvider's Close of a handle its association left open, is waited
// for by Shutdown until DrainTimeout, then counted in Abandoned, and in
// AbandonedRunning until it returns. Before v1.22.0 Shutdown stopped
// waiting for it without counting it.
func TestServer_ShutdownCountsAServeHeldOutsideARequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		files := heldCloseFiles{memFileProvider: newMemFileProvider(), g: g}
		files.addFile("f", []byte("data"))
		srv := NewServer(ServerOptions{FileProvider: files, DrainTimeout: time.Second})
		c, served := serveLoopback(t, srv, DialOptions{})
		if _, err := c.FileOpen(context.Background(), "f"); err != nil {
			t.Fatal(err)
		}
		_ = c.Abort(context.Background())
		<-g.entered // Serve is in FileProvider.Close at the association's end
		start := time.Now()
		err := srv.Shutdown(context.Background())
		if d := time.Since(start); d != time.Second || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown = %v after %v, want DeadlineExceeded at DrainTimeout 1s", err, d)
		}
		select {
		case err := <-served:
			t.Fatalf("Serve returned (%v) while FileProvider.Close is held", err)
		default:
		}
		if a, r := srv.Abandoned(), srv.AbandonedRunning(); a != 1 || r != 1 {
			t.Errorf("Abandoned %d, AbandonedRunning %d; want the held Serve counted: 1, 1", a, r)
		}
		// A second Shutdown does not count it again.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = srv.Shutdown(ctx)
		if a := srv.Abandoned(); a != 1 {
			t.Errorf("Abandoned %d after a second Shutdown, want 1", a)
		}
		close(g.open)
		_ = waitServe(t, served)
		if a, r := srv.Abandoned(), srv.AbandonedRunning(); a != 1 || r != 0 {
			t.Errorf("after Serve returned: Abandoned %d, AbandonedRunning %d; want 1, 0", a, r)
		}
	})
}

// An Authenticator that has not returned at AssociationTimeout is
// counted then in Abandoned, and in AbandonedRunning until it returns;
// its peer is disconnected and a late accept refuses. Shutdown does not
// count its Serve again. Before v1.22.0 the miss was counted nowhere.
func TestServer_AuthenticatorPastAssociationTimeoutCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		srv := NewServer(ServerOptions{
			AssociationTimeout: time.Second,
			DrainTimeout:       time.Second,
			Authenticate: func(context.Context, *AuthContext) (AuthResult, error) {
				g.hold()
				return AuthResult{Accept: true}, nil
			},
		})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		cl, sv := loopbackPair()
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), sv) }()
		dialed := make(chan error, 1)
		go func() {
			_, err := NewClient(context.Background(), cl, DialOptions{})
			dialed <- err
		}()
		<-g.entered
		if a := srv.Abandoned(); a != 0 {
			t.Fatalf("Abandoned %d before the association timeout, want 0", a)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if a, r := srv.Abandoned(), srv.AbandonedRunning(); a != 1 || r != 1 {
			t.Errorf("at the association timeout: Abandoned %d, AbandonedRunning %d; want 1, 1", a, r)
		}
		if err := <-dialed; err == nil {
			t.Error("the peer whose Authenticator missed its bound associated")
		}
		_ = srv.Shutdown(context.Background())
		if a := srv.Abandoned(); a != 1 {
			t.Errorf("Abandoned %d after Shutdown, want the Serve counted once", a)
		}
		close(g.open)
		if err := waitServe(t, served); !errors.Is(err, ErrDecisionEnded) {
			t.Errorf("Serve = %v, want the late accept refused (ErrDecisionEnded)", err)
		}
		if r := srv.AbandonedRunning(); r != 0 {
			t.Errorf("AbandonedRunning %d after Serve returned, want 0", r)
		}
	})
}

// An Authenticator that returns in time is not counted, also when the
// association timeout passes later.
func TestServer_AuthenticatorInTimeNotCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{
			AssociationTimeout: time.Second,
			Authenticate: func(context.Context, *AuthContext) (AuthResult, error) {
				return AuthResult{Accept: true}, nil
			},
		})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		c, served := serveLoopback(t, srv, DialOptions{})
		time.Sleep(time.Hour)
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = c.Close(context.Background())
		_ = waitServe(t, served)
		if a := srv.Abandoned(); a != 0 {
			t.Errorf("Abandoned %d, want 0", a)
		}
	})
}

// A negative AssociationTimeout means the default (30s): a peer that
// connects and stays silent is disconnected then. Before v1.22.0 a
// negative value disabled the limit and Serve waited for good.
func TestServer_NegativeAssociationTimeoutMeansTheDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{AssociationTimeout: -1})
		cl, sv := loopbackPair()
		type result struct {
			err  error
			took time.Duration
		}
		served := make(chan result, 1)
		start := time.Now()
		go func() {
			err := srv.Serve(context.Background(), sv)
			served <- result{err, time.Since(start)}
		}()
		time.Sleep(time.Hour)
		synctest.Wait()
		select {
		case r := <-served:
			if !errors.Is(r.err, context.DeadlineExceeded) || r.took != defaultAssociationTimeout {
				t.Errorf("Serve = %v after %v, want DeadlineExceeded at %v", r.err, r.took, defaultAssociationTimeout)
			}
		default:
			_ = cl.Close()
			<-served
			t.Fatal("Serve still waited for a silent peer an hour later (AssociationTimeout -1)")
		}
	})
}
