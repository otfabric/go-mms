// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

// gatedEvents holds SecurityEvents of one kind at its gate.
type gatedEvents struct {
	kind SecurityEventKind
	g    *gate
}

func (e gatedEvents) observe(ev SecurityEvent) {
	if ev.Kind == e.kind {
		e.g.hold()
	}
}

// stateMetrics holds ObserveConnection of one state at its gate.
type stateMetrics struct {
	NopMetrics
	state ConnectionState
	g     *gate
}

func (m stateMetrics) ObserveConnection(ev ConnectionEvent) {
	if ev.State == m.state {
		m.g.hold()
	}
}

// With MaxAssociations 1, the application's code that the server calls
// for an association that ended or was refused (its log record,
// SecurityEvent or Metrics event) holds no MaxAssociations slot: while it
// is held, the next peer associates. Before v1.20.0 the record, the event
// and the Metrics call of the end ran with the slot held, so the next
// peer was refused with ErrLimitReached for as long as they were held.
func TestServer_HeldEndOfAssociationCallbackHoldsNoSlot(t *testing.T) {
	type setup struct {
		name string
		// refuse makes the first association's authentication fail.
		refuse bool
		opts   func(*gate) ServerOptions
	}
	for _, tc := range []setup{
		{"log authentication rejected", true, func(g *gate) ServerOptions {
			return ServerOptions{Logger: slog.New(&gatedLog{msg: "mms: authentication rejected", g: g})}
		}},
		{"log association failed", true, func(g *gate) ServerOptions {
			return ServerOptions{Logger: slog.New(&gatedLog{msg: "mms: association failed", g: g})}
		}},
		{"log association ended", false, func(g *gate) ServerOptions {
			return ServerOptions{Logger: slog.New(&gatedLog{msg: "mms: association ended", g: g})}
		}},
		{"SecurityEvents authentication", true, func(g *gate) ServerOptions {
			return ServerOptions{SecurityEvents: gatedEvents{kind: SecurityAuthentication, g: g}.observe}
		}},
		{"SecurityEvents association refused", true, func(g *gate) ServerOptions {
			return ServerOptions{SecurityEvents: gatedEvents{kind: SecurityAssociationRefused, g: g}.observe}
		}},
		{"SecurityEvents association closed", false, func(g *gate) ServerOptions {
			return ServerOptions{SecurityEvents: gatedEvents{kind: SecurityAssociationClosed, g: g}.observe}
		}},
		{"Metrics rejected", true, func(g *gate) ServerOptions {
			return ServerOptions{Metrics: stateMetrics{state: ConnectionRejected, g: g}}
		}},
		{"Metrics closed", false, func(g *gate) ServerOptions {
			return ServerOptions{Metrics: stateMetrics{state: ConnectionClosed, g: g}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGate()
				opts := tc.opts(g)
				opts.MaxAssociations = 1
				first := true
				opts.Authenticate = func(context.Context, *AuthContext) (AuthResult, error) {
					refuse := first && tc.refuse
					first = false
					return AuthResult{Accept: !refuse}, nil
				}
				srv := NewServer(opts)
				srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
					return &ServerIdentity{Vendor: "v", Model: "m", Revision: "r"}, nil
				})
				released := false
				release := func() {
					if !released {
						released = true
						close(g.open)
					}
				}
				defer release()
				c1, served1, err := dialServer(t, srv, DialOptions{})
				if tc.refuse {
					if err == nil {
						t.Fatal("first association accepted")
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					if err := c1.Close(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				<-g.entered // the application's code is held
				synctest.Wait()

				c2, served2, err := dialServer(t, srv, DialOptions{})
				if err != nil {
					t.Fatalf("next association while the end of the first is reported: %v", err)
				}
				if _, err := c2.Identify(context.Background()); err != nil {
					t.Fatal(err)
				}
				_ = c2.Close(context.Background())
				release()
				_ = waitServe(t, served1)
				_ = waitServe(t, served2)
			})
		})
	}
}

// A request handler runs on its association's own goroutine (NEW-3): a
// handler that blocks holds that association only. Another association
// is served meanwhile, and Shutdown returns at DrainTimeout, counting the
// abandoned handler.
func TestServer_HeldHandlerHoldsOnlyItsAssociation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		srv := NewServer(ServerOptions{MaxAssociations: 2, DrainTimeout: 500 * time.Millisecond})
		held := true
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			if held {
				held = false
				g.hold()
			}
			return &ServerIdentity{Vendor: "v", Model: "m", Revision: "r"}, nil
		})
		c1, _, err := dialServerFrom(t, srv, DialOptions{}, "192.0.2.1")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = c1.Identify(context.Background()) }()
		<-g.entered

		c2, _, err := dialServerFrom(t, srv, DialOptions{}, "192.0.2.2")
		if err != nil {
			t.Fatalf("second association while the first's handler is held: %v", err)
		}
		if _, err := c2.Identify(context.Background()); err != nil {
			t.Fatalf("second association's request: %v", err)
		}

		start := time.Now()
		err = srv.Shutdown(context.Background())
		if d := time.Since(start); d != 500*time.Millisecond || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown = %v after %v, want DeadlineExceeded at DrainTimeout", err, d)
		}
		if n := srv.Abandoned(); n != 1 {
			t.Errorf("Abandoned = %d, want the held handler", n)
		}
		close(g.open)
		synctest.Wait()
	})
}

// SecurityEvents runs on a goroutine of its own: one that calls
// runtime.Goexit or panics loses its event, counted in
// DroppedSecurityEvents or logged, and the association goes on. Before
// v1.20.0 a SecurityEvents that called runtime.Goexit ended the
// association it reported.
func TestServer_SecurityEventsGoexitAndPanicOnTheirGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs lockedBuffer
		n := 0
		srv := NewServer(ServerOptions{
			Logger: logs.logger(),
			SecurityEvents: func(e SecurityEvent) {
				if e.Kind != SecurityDecision {
					return
				}
				n++
				switch n {
				case 1:
					runtime.Goexit()
				case 2:
					panic(raised)
				}
			},
			Authorize: func(context.Context, AuthorizationRequest) error { return nil },
		})
		logs.srv.Store(srv)
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			return &ServerIdentity{Vendor: "v", Model: "m", Revision: "r"}, nil
		})
		c, _, err := dialServer(t, srv, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatalf("Identify: %v", err)
			}
		}
		srv.flushLanes()
		if d := srv.DroppedSecurityEvents(); d != 1 {
			t.Errorf("DroppedSecurityEvents = %d, want 1 (the Goexit)", d)
		}
		checkCallbackLog(t, &logs, "SecurityEvents")
		_ = c.Close(context.Background())
	})
}

// heldMetrics holds every ObserveRequest, or every ObserveConnection of
// state, at its gate.
type heldMetrics struct {
	NopMetrics
	onRequest bool
	state     ConnectionState
	g         *gate
}

func (m *heldMetrics) hold() { m.g.hold() }

func (m *heldMetrics) ObserveRequest(RequestEvent) {
	if m.onRequest {
		m.hold()
	}
}

func (m *heldMetrics) ObserveConnection(ev ConnectionEvent) {
	if !m.onRequest && ev.State == m.state {
		m.hold()
	}
}

// A Metrics method that blocks holds no association and no
// MaxAssociations slot: with MaxAssociations 2 and every ObserveRequest
// (or ObserveConnection of an established association) held, more peers
// than the limit each associate, send a request and end, one after the
// other, and one more peer is still served. Before v1.21.0 the server
// called Metrics on the association's goroutine: each held call kept its
// association, and its slot, and the peers beyond the limit were refused.
func TestServer_HeldMetricsHoldsNoAssociation(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    func(*gate) *heldMetrics
	}{
		{"ObserveRequest", func(g *gate) *heldMetrics { return &heldMetrics{onRequest: true, g: g} }},
		{"ObserveConnection established", func(g *gate) *heldMetrics { return &heldMetrics{state: ConnectionEstablished, g: g} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGate()
				defer close(g.open)
				const limit = 2
				srv := NewServer(ServerOptions{MaxAssociations: limit, Metrics: tc.m(g)})
				srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
					return &ServerIdentity{Vendor: "v", Model: "m", Revision: "r"}, nil
				})
				for i := range limit + 2 {
					c, _, err := dialServer(t, srv, DialOptions{})
					if err != nil {
						t.Errorf("peer %d of %d with MaxAssociations %d while Metrics calls are held: %v", i+1, limit+2, limit, err)
						continue
					}
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					_, err = c.Identify(ctx)
					cancel()
					if err != nil {
						t.Errorf("peer %d: Identify while Metrics calls are held: %v", i+1, err)
					}
					_ = c.Abort(context.Background())
					synctest.Wait()
				}
				<-g.entered
			})
		})
	}
}

// A Metrics method that calls runtime.Goexit or panics loses its event,
// counted in DroppedMetricsEvents or logged, and the association goes on.
// Before v1.21.0 a Goexit in it ended the association.
func TestServer_MetricsGoexitOnItsGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{Metrics: &exitMetrics{onReq: true}})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			return &ServerIdentity{Vendor: "v", Model: "m", Revision: "r"}, nil
		})
		c, _, err := dialServer(t, srv, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatalf("Identify: %v", err)
			}
		}
		srv.flushLanes()
		if d := srv.DroppedMetricsEvents(); d != 1 {
			t.Errorf("DroppedMetricsEvents = %d, want 1 (the Goexit)", d)
		}
		_ = c.Close(context.Background())
	})
}
