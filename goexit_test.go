// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// serveOutcome is what happened to one Serve call.
type serveOutcome struct {
	returned bool
	err      error
}

// startServe runs srv.Serve on one end of a loopback pair and returns a
// client end and the outcome of Serve, which a runtime.Goexit in a
// callback ends without a return.
func startServe(t *testing.T, srv *Server) (Transport, <-chan serveOutcome) {
	t.Helper()
	clientConn, serverConn := loopbackPair()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	out := make(chan serveOutcome, 1)
	go func() {
		var o serveOutcome
		defer func() { out <- o }()
		o.err = srv.Serve(context.Background(), serverConn)
		o.returned = true
	}()
	return clientConn, out
}

func waitOutcome(t *testing.T, ch <-chan serveOutcome) serveOutcome {
	t.Helper()
	select {
	case o := <-ch:
		return o
	case <-time.After(5 * time.Second):
		t.Fatal("Serve's goroutine did not end")
		return serveOutcome{}
	}
}

// goexitOnce calls runtime.Goexit the first time it is called.
type goexitOnce struct{ done atomic.Bool }

func (g *goexitOnce) maybe() {
	if g.done.CompareAndSwap(false, true) {
		runtime.Goexit()
	}
}

// exitMetrics calls runtime.Goexit in its first ObserveRequest or
// ObserveConnection of the state named, and records every event.
type exitMetrics struct {
	eventLog
	g       goexitOnce
	onState ConnectionState
	onReq   bool
}

func (m *exitMetrics) ObserveRequest(ev RequestEvent) {
	m.eventLog.ObserveRequest(ev)
	if m.onReq {
		m.g.maybe()
	}
}

func (m *exitMetrics) ObserveConnection(ev ConnectionEvent) {
	m.eventLog.ObserveConnection(ev)
	if !m.onReq && ev.State == m.onState {
		m.g.maybe()
	}
}

// TestGoexit_ServerCallbacks: a callback on the goroutine of Serve that
// calls runtime.Goexit ends that association only: the transport is
// closed, its MaxAssociations slot is given back, the end is reported
// with ErrCallbackExited, the request in hand has no effect beyond the
// callback, and the next association is served.
func TestGoexit_ServerCallbacks(t *testing.T) {
	type tc struct {
		opts    func(fx *effects, g *goexitOnce) ServerOptions
		setup   func(srv *Server, g *goexitOnce)
		call    func(c *Client) error
		assoc   bool // the Goexit is during the association
		metrics *exitMetrics
		effects []string
		// answered: the Goexit comes after the answer was written.
		answered bool
	}
	read := func(c *Client) error {
		_, err := c.Read(context.Background(), ReadRequest{DomainID: "LD", ItemID: "V"})
		return err
	}
	cases := map[string]tc{
		"Authenticator": {
			opts: func(_ *effects, g *goexitOnce) ServerOptions {
				return ServerOptions{Authenticate: func(context.Context, *AuthContext) (AuthResult, error) {
					g.maybe()
					return AuthResult{Accept: true}, nil
				}}
			},
			assoc: true,
		},
		"Authorizer": {
			opts: func(_ *effects, g *goexitOnce) ServerOptions {
				return ServerOptions{Authorize: func(context.Context, AuthorizationRequest) error {
					g.maybe()
					return nil
				}}
			},
			call: func(c *Client) error {
				_, err := c.Write(context.Background(), WriteRequest{DomainID: "LD", ItemID: "V", Value: NewInteger(1)})
				return err
			},
		},
		"Variable.Read": {
			setup: func(srv *Server, g *goexitOnce) {
				_ = srv.SetVariableRead("LD", "V", func(context.Context) (*Value, error) { g.maybe(); return NewInteger(1), nil })
			},
			call: read,
		},
		"Identify handler": {
			setup: func(srv *Server, g *goexitOnce) {
				srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
					g.maybe()
					return &ServerIdentity{}, nil
				})
			},
			call: func(c *Client) error { _, err := c.Identify(context.Background()); return err },
		},
		"Status handler": {
			setup: func(srv *Server, g *goexitOnce) {
				srv.HandleStatus(func(context.Context, StatusRequest) (*ServerStatus, error) {
					g.maybe()
					return &ServerStatus{}, nil
				})
			},
			call: func(c *Client) error { _, err := c.Status(context.Background()); return err },
		},
		"FileProvider": {
			opts: func(fx *effects, g *goexitOnce) ServerOptions {
				return ServerOptions{FileProvider: exitFiles{spyFiles: spyFiles{memFileProvider: newMemFileProvider(), fx: fx}, g: g}}
			},
			call: func(c *Client) error {
				_, err := c.FileDirectory(context.Background(), FileDirectoryRequest{})
				return err
			},
			effects: []string{"Files.List"},
		},
		"JournalProvider": {
			opts: func(fx *effects, g *goexitOnce) ServerOptions {
				return ServerOptions{JournalProvider: exitJournals{spyJournals: spyJournals{memJournalProvider: newMemJournalProvider(), fx: fx}, g: g}}
			},
			call: func(c *Client) error {
				_, err := c.GetNameList(context.Background(), NameListRequest{ObjectClass: ObjectClassJournal, Scope: ObjectScopeDomain, DomainID: "LD"})
				return err
			},
			effects: []string{"Journals.ListJournals"},
		},
		"Metrics.ObserveRequest": {
			metrics:  &exitMetrics{onReq: true},
			call:     read,
			effects:  []string{"V.Read"},
			answered: true,
		},
		"Metrics.ObserveConnection": {
			metrics: &exitMetrics{onState: ConnectionEstablished},
			assoc:   true,
		},
		"SecurityEvents": {
			opts: func(_ *effects, g *goexitOnce) ServerOptions {
				return ServerOptions{SecurityEvents: func(e SecurityEvent) {
					if e.Kind == SecurityDecision {
						g.maybe()
					}
				}, Authorize: func(context.Context, AuthorizationRequest) error { return nil }}
			},
			call: read,
		},
	}
	for name, k := range cases {
		t.Run(name, func(t *testing.T) {
			fx := &effects{}
			g := &goexitOnce{}
			sec := &securityLog{}
			var opts ServerOptions
			if k.opts != nil {
				opts = k.opts(fx, g)
			}
			if opts.SecurityEvents == nil {
				opts.SecurityEvents = sec.observe
			}
			ev := k.metrics
			if ev == nil {
				ev = &exitMetrics{onState: -1}
			}
			opts.Metrics = ev
			opts.MaxAssociations = 1
			srv := spyServer(t, opts, fx)
			// spyServer replaced the providers; put the exiting ones back.
			if opts.FileProvider != nil {
				srv.fileProvider = opts.FileProvider
			}
			if opts.JournalProvider != nil {
				srv.journalProvider = opts.JournalProvider
			}
			if k.setup != nil {
				k.setup(srv, g)
			}

			clientConn, outcome := startServe(t, srv)
			c, err := NewClient(context.Background(), clientConn, DialOptions{})
			switch {
			case k.assoc && k.metrics == nil:
				if err == nil {
					t.Fatal("association accepted")
				}
			case err != nil:
				t.Fatalf("NewClient: %v", err)
			default:
				if k.call != nil {
					if err := k.call(c); (err == nil) != k.answered {
						t.Fatalf("request: err = %v, answered %v", err, k.answered)
					}
				}
				select {
				case <-c.Done():
				case <-time.After(5 * time.Second):
					t.Fatal("client association did not end")
				}
			}
			if o := waitOutcome(t, outcome); o.returned {
				t.Fatalf("Serve returned %v", o.err)
			}
			if got := fx.list(); !slices.Equal(got, k.effects) {
				t.Fatalf("effects = %v, want %v", got, k.effects)
			}
			if !g.done.Load() && (k.metrics == nil || !k.metrics.g.done.Load()) {
				t.Fatal("the callback was not called")
			}

			// The end is reported.
			ev.mu.Lock()
			conns := slices.Clone(ev.conns)
			ev.mu.Unlock()
			last := conns[len(conns)-1]
			if !errors.Is(last.Err, ErrCallbackExited) || !errors.Is(last.Err, ErrCallbackFailed) || last.AssociationID == 0 {
				t.Fatalf("last connection event = %+v", last)
			}
			if name != "SecurityEvents" {
				if e := sec.of(SecurityCallbackExited); len(e) != 1 || !errors.Is(e[0].Err, ErrCallbackExited) {
					t.Fatalf("callback-exited events = %+v (kinds %v)", e, sec.kinds())
				}
			}

			// The slot was given back: the next association is served.
			clientConn2, outcome2 := startServe(t, srv)
			c2, err := NewClient(context.Background(), clientConn2, DialOptions{})
			if err != nil {
				t.Fatalf("second association: %v", err)
			}
			if _, err := c2.Read(context.Background(), ReadRequest{DomainID: "LD", ItemID: "V"}); err != nil && name != "Variable.Read" {
				t.Fatalf("second association read: %v", err)
			}
			if err := c2.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			if o := waitOutcome(t, outcome2); !o.returned || o.err != nil {
				t.Fatalf("second Serve = %+v", o)
			}
		})
	}
}

type exitFiles struct {
	spyFiles
	g *goexitOnce
}

func (p exitFiles) List(ctx context.Context, req FileListRequest) (*FileListResult, error) {
	r, err := p.spyFiles.List(ctx, req)
	p.g.maybe()
	return r, err
}

type exitJournals struct {
	spyJournals
	g *goexitOnce
}

func (p exitJournals) ListJournals(ctx context.Context, domain string) ([]string, error) {
	r, err := p.spyJournals.ListJournals(ctx, domain)
	p.g.maybe()
	return r, err
}

// establishedSignal sends on ch when the server has registered an
// association (its ConnectionEstablished event follows the registration).
type establishedSignal struct {
	NopMetrics
	ch chan struct{}
}

func (m *establishedSignal) ObserveConnection(ev ConnectionEvent) {
	if ev.State == ConnectionEstablished {
		m.ch <- struct{}{}
	}
}

// goexitReceive is a Transport whose Receive calls runtime.Goexit once
// armed.
type goexitReceive struct {
	Transport
	armed atomic.Bool
}

func (g *goexitReceive) Receive(ctx context.Context) ([]byte, error) {
	data, err := g.Transport.Receive(ctx)
	if g.armed.Load() {
		runtime.Goexit()
	}
	return data, err
}

// TestGoexit_ClientCallbacks: a Transport whose Receive calls
// runtime.Goexit on the reader ends the association with
// ErrCallbackExited, instead of leaving it without a reader; a callback
// on the report delivery or the observation goroutine ends only that
// goroutine, which is restarted, and the association goes on.
func TestGoexit_ClientCallbacks(t *testing.T) {
	report := func(t *testing.T, srv *Server) {
		t.Helper()
		if err := srv.Broadcast(context.Background(), &InformationReportRequest{
			ListName: &ObjectName{Scope: ObjectScopeVMD, ItemID: "RPT"}, Values: []*Value{NewInteger(1)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	ended := func(t *testing.T, c *Client) {
		t.Helper()
		select {
		case <-c.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("association did not end")
		}
		if err := c.Err(); !errors.Is(err, ErrCallbackExited) || !errors.Is(err, ErrClosed) {
			t.Fatalf("Err = %v", err)
		}
		if _, err := c.Identify(context.Background()); !errors.Is(err, ErrClosed) {
			t.Fatalf("request after the end: %v", err)
		}
	}
	// newServer returns a server and a channel that receives when the
	// server has registered an association. The server writes the AARE,
	// which ends NewClient, before it registers the association for
	// Broadcast; a report broadcast in between reaches no one.
	newServer := func() (*Server, <-chan struct{}) {
		est := &establishedSignal{ch: make(chan struct{}, 1)}
		srv := NewServer(ServerOptions{Metrics: est})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		return srv, est.ch
	}
	associated := func(t *testing.T, est <-chan struct{}) {
		t.Helper()
		select {
		case <-est:
		case <-time.After(5 * time.Second):
			t.Fatal("the server did not register the association")
		}
	}

	t.Run("Transport Receive on the reader", func(t *testing.T) {
		srv, est := newServer()
		clientConn, serverConn := loopbackPair()
		go func() { _ = srv.Serve(context.Background(), serverConn) }()
		t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
		tr := &goexitReceive{Transport: clientConn}
		c, err := NewClient(context.Background(), tr, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		associated(t, est)
		tr.armed.Store(true)
		report(t, srv)
		ended(t, c)
	})
	// Since v1.19.0 the interceptor runs on the report delivery
	// goroutine: a Goexit ends only that goroutine, which the client
	// restarts; the association goes on. At v1.18.0 it ran on the reader
	// and ended the association.
	t.Run("InformationReportInterceptor on the delivery goroutine", func(t *testing.T) {
		srv, est := newServer()
		c, _, err := dialServer(t, srv, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		associated(t, est)
		got := make(chan struct{}, 4)
		g := &goexitOnce{}
		c.SetInformationReportInterceptor(func(*InformationReportIndication) bool {
			g.maybe()
			got <- struct{}{}
			return true
		})
		report(t, srv)
		report(t, srv)
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("the report after the Goexit was not intercepted")
		}
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatalf("association after the Goexit: %v", err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
	// Since v1.18.0 the RawHook runs on the observation goroutine in both
	// directions: a Goexit ends only that goroutine, which the client
	// restarts and counts; the association goes on. At v1.17.0, with the
	// default options, it ended the association.
	t.Run("RawHook on the observation goroutine", func(t *testing.T) {
		srv, _ := newServer()
		var armed atomic.Bool
		c, _, err := dialServer(t, srv, DialOptions{RawHook: func(string, []byte) {
			if armed.Load() {
				runtime.Goexit()
			}
		}})
		if err != nil {
			t.Fatal(err)
		}
		armed.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := c.Identify(ctx); err != nil {
			t.Fatalf("Identify = %v", err)
		}
		if err := c.FlushObservations(ctx); err != nil {
			t.Fatal(err)
		}
		if n := c.ObservationStats().Exited; n != 2 {
			t.Errorf("Exited = %d, want 2 (the request and its response)", n)
		}
		armed.Store(false)
		if _, err := c.Identify(ctx); err != nil {
			t.Fatalf("association after the Goexit: %v", err)
		}
		if err := c.Close(ctx); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("InformationReportHandler on the delivery goroutine", func(t *testing.T) {
		srv, est := newServer()
		c, _, err := dialServer(t, srv, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		associated(t, est)
		got := make(chan struct{}, 4)
		g := &goexitOnce{}
		c.OnInformationReport(func(*InformationReportIndication) {
			g.maybe()
			got <- struct{}{}
		})
		report(t, srv)
		report(t, srv)
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("the report after the Goexit was not delivered")
		}
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatalf("association after the Goexit: %v", err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}
