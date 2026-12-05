// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// sendReport has the server send one InformationReport to its only
// association.
func sendReport(t *testing.T, srv *Server) {
	t.Helper()
	conns := srv.Connections()
	if len(conns) != 1 {
		t.Fatalf("%d connections", len(conns))
	}
	if err := conns[0].SendInformationReport(context.Background(), &InformationReportRequest{
		Variables: []ObjectName{{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "v"}},
		Values:    []*Value{NewInteger(1)},
	}); err != nil {
		t.Fatalf("SendInformationReport: %v", err)
	}
}

// C4, L10: a report handler may end the association. Since v1.18.0 the
// handler runs on the report delivery goroutine, so the reader reads the
// Conclude-Response and Close from the handler succeeds. Abort returns at
// once; Close, which waits for a running callback within its bounds and
// cannot tell that it is its caller, returns at its context with the
// handler counted as abandoned (from v1.21.0; before, at once). At
// v1.17.0, with the default options, the handler ran on the reader and
// Close ended only at its context with an error.
func TestReportHandlerEndsAssociation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		end     func(*Client, context.Context) error
		wantErr error
		took    time.Duration
	}{
		{"Abort", (*Client).Abort, nil, 0},
		{"Close", (*Client).Close, nil, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewServer(ServerOptions{})
				c, served := serveLoopback(t, srv, DialOptions{})
				type result struct {
					err     error
					elapsed time.Duration
				}
				done := make(chan result, 1)
				c.OnInformationReport(func(*InformationReportIndication) {
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					defer cancel()
					start := time.Now()
					err := tc.end(c, ctx)
					done <- result{err, time.Since(start)}
				})
				synctest.Wait() // the association is registered
				sendReport(t, srv)

				var r result
				select {
				case r = <-done:
				case <-time.After(time.Minute):
					t.Fatalf("%s from the report handler did not return", tc.name)
				}
				if tc.wantErr == nil && r.err != nil || tc.wantErr != nil && !errors.Is(r.err, tc.wantErr) {
					t.Errorf("%s = %v, want %v", tc.name, r.err, tc.wantErr)
				}
				if r.elapsed != tc.took {
					t.Errorf("%s took %v, want %v", tc.name, r.elapsed, tc.took)
				}
				<-c.Done()
				_ = waitServe(t, served)
			})
		})
	}
}
