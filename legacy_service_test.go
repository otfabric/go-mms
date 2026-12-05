// SPDX-License-Identifier: MIT

package mms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"

	"github.com/otfabric/go-mms/internal/asn1util"
)

// legacyRequests are the requests of the LegacyServiceUnknown tests: an
// InitializeJournal and a GetDomainAttributes that succeed, a
// GetDomainAttributes that fails, and an Identify, which the option does
// not concern.
var legacyRequests = []struct {
	tag         int
	constructed bool
	body        string // hex
	svc         Service
}{
	{asn1util.TagNumInitializeJournal, true, "a00ba1091a024c441a034a4e4c", ServiceInitializeJournal},
	{asn1util.TagNumGetDomainAttributes, false, "4c44", ServiceGetDomainAttributes}, // "LD"
	{asn1util.TagNumGetDomainAttributes, false, "5858", ServiceGetDomainAttributes}, // "XX": object-non-existent
	{asn1util.TagNumIdentify, false, "", ServiceIdentify},
}

// requestLogLine is one "mms: request" or "mms: request failed" line.
type requestLogLine struct {
	Msg     string `json:"msg"`
	Service string `json:"service"`
}

// TestLegacyServiceUnknown_Serve: with ServerOptions.LegacyServiceUnknown
// the server reports InitializeJournal and GetDomainAttributes as
// ServiceUnknown in its request events and request log lines, as before
// v1.13.0, on success and on failure; the Authorizer and the security
// events still name the service. Without it (the default) the request
// events carry the service's own value, as since v1.13.0. Other services
// are reported alike either way.
func TestLegacyServiceUnknown_Serve(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "legacy"}[legacy], func(t *testing.T) {
			ev := &eventLog{}
			sec := &securityLog{}
			var mu sync.Mutex
			var asked []Service
			var logs bytes.Buffer
			srv := spyServer(t, ServerOptions{
				Metrics:              ev,
				SecurityEvents:       sec.observe,
				LegacyServiceUnknown: legacy,
				Logger:               slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
				Authorize: func(_ context.Context, req AuthorizationRequest) error {
					mu.Lock()
					defer mu.Unlock()
					asked = append(asked, req.Service)
					return nil
				},
			}, &effects{})
			c, serveErr, err := dialServer(t, srv, DialOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for i, r := range legacyRequests {
				id := c.nextInvokeID()
				_, err := c.sendConfirmed(context.Background(), id, confReq(t, id, r.tag, r.constructed, hx(t, r.body)))
				if (i == 2) != (err != nil) {
					t.Fatalf("request %d (%s): err = %v", i, r.svc, err)
				}
			}
			if err := waitServeAfterClose(t, c, serveErr); err != nil {
				t.Fatal(err)
			}

			want := make([]Service, len(legacyRequests))
			for i, r := range legacyRequests {
				want[i] = r.svc
				if legacy && r.svc != ServiceIdentify {
					want[i] = ServiceUnknown
				}
			}
			srv.flushLanes()
			ev.mu.Lock()
			var got []Service
			for _, e := range ev.requests {
				got = append(got, e.Service)
			}
			ev.mu.Unlock()
			if !slices.Equal(got, want) {
				t.Fatalf("request events: Service = %v, want %v", got, want)
			}

			srv.flushLanes()
			var lines []string
			for _, l := range bytes.Split(logs.Bytes(), []byte("\n")) {
				var line requestLogLine
				if json.Unmarshal(l, &line) == nil && (line.Msg == "mms: request" || line.Msg == "mms: request failed") {
					lines = append(lines, line.Service)
				}
			}
			var wantLines []string
			for _, s := range want {
				wantLines = append(wantLines, s.String())
			}
			if !slices.Equal(lines, wantLines) {
				t.Fatalf("request log lines: service = %v, want %v", lines, wantLines)
			}

			// The Authorizer and the security events name the service
			// itself, with the option too.
			var own []Service
			for _, r := range legacyRequests {
				own = append(own, r.svc)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(asked, own) {
				t.Fatalf("Authorizer asked for %v, want %v", asked, own)
			}
			var decided []Service
			srv.flushLanes()
			for _, e := range sec.of(SecurityDecision) {
				decided = append(decided, e.Service)
			}
			if !slices.Equal(decided, own) {
				t.Fatalf("decision events: Service = %v, want %v", decided, own)
			}
		})
	}
}

// TestLegacyServiceUnknown_CallbackExited: a request whose callback
// called runtime.Goexit is reported by the end of the association; with
// LegacyServiceUnknown its request event carries ServiceUnknown, as
// before v1.13.0, while the callback-exited security event names the
// service.
func TestLegacyServiceUnknown_CallbackExited(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "legacy"}[legacy], func(t *testing.T) {
			ev := &eventLog{}
			sec := &securityLog{}
			g := &goexitOnce{}
			srv := spyServer(t, ServerOptions{
				Metrics:              ev,
				SecurityEvents:       sec.observe,
				LegacyServiceUnknown: legacy,
				Authorize: func(context.Context, AuthorizationRequest) error {
					g.maybe()
					return nil
				},
			}, &effects{})
			clientConn, outcome := startServe(t, srv)
			c, err := NewClient(context.Background(), clientConn, DialOptions{})
			if err != nil {
				t.Fatal(err)
			}
			id := c.nextInvokeID()
			if _, err := c.sendConfirmed(context.Background(), id, confReq(t, id, asn1util.TagNumGetDomainAttributes, false, []byte("LD"))); err == nil {
				t.Fatal("request answered after the callback called runtime.Goexit")
			}
			if o := waitOutcome(t, outcome); o.returned {
				t.Fatalf("Serve returned %v", o.err)
			}
			want := ServiceGetDomainAttributes
			if legacy {
				want = ServiceUnknown
			}
			srv.flushLanes()
			ev.mu.Lock()
			requests := slices.Clone(ev.requests)
			ev.mu.Unlock()
			if len(requests) != 1 || requests[0].Service != want || !errors.Is(requests[0].Err, ErrCallbackExited) {
				t.Fatalf("request events = %+v, want one with Service %s", requests, want)
			}
			srv.flushLanes()
			if e := sec.of(SecurityCallbackExited); len(e) != 1 || e[0].Service != ServiceGetDomainAttributes {
				t.Fatalf("callback-exited events = %+v", e)
			}
		})
	}
}

// TestLegacyServiceUnknown_ReportedService: the mapping, service by
// service: only InitializeJournal and GetDomainAttributes change, and
// only with the option.
func TestLegacyServiceUnknown_ReportedService(t *testing.T) {
	plain, legacy := NewServer(ServerOptions{}), NewServer(ServerOptions{LegacyServiceUnknown: true})
	for s := Service(0); s <= ServiceGetDomainAttributes; s++ {
		if got := plain.reportedService(s); got != s {
			t.Errorf("default: %s reported as %s", s, got)
		}
		want := s
		if s == ServiceInitializeJournal || s == ServiceGetDomainAttributes {
			want = ServiceUnknown
		}
		if got := legacy.reportedService(s); got != want {
			t.Errorf("legacy: %s reported as %s, want %s", s, got, want)
		}
	}
}
