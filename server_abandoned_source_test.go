// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// heldBySlowDecision associates from host, sends one request that a holds
// past AuthorizeTimeout, and returns the client and its Serve's result.
func heldBySlowDecision(t *testing.T, srv *Server, host string, port int) (*Client, <-chan error) {
	t.Helper()
	c, served, err := dialFrom(t, srv, host, port)
	if err != nil {
		t.Fatalf("association from %s:%d: %v", host, port, err)
	}
	if _, err := c.Identify(context.Background()); !isAccessDenied(err) {
		t.Fatalf("Identify = %v, want a refusal at AuthorizeTimeout", err)
	}
	return c, served
}

func newSlowDecisionServer() (*Server, *heldAuthorizer) {
	a := newHeldAuthorizer()
	srv := NewServer(ServerOptions{Authorize: a.authorize, MaxAssociations: 4, MaxAssociationsPerSource: 2, AuthorizeTimeout: time.Second})
	srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
	a.hold.Store(true)
	return srv, a
}

// TestAuthorizer_AbandonedCallsStayInTheirSourcesShare: the abandoned
// Authorizer calls of one source never take more than its share, whether
// its associations stay open or end: the source is
// refused, and other sources are served. When the calls return, the share
// is given back and nothing stays counted.
func TestAuthorizer_AbandonedCallsStayInTheirSourcesShare(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  bool
	}{{"associations open", false}, {"associations ended", true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv, a := newSlowDecisionServer()
				defer func() {
					a.free()
					_ = srv.Shutdown(context.Background())
				}()
				var open []*Client
				for port := range 2 {
					c, served := heldBySlowDecision(t, srv, "192.0.2.1", 1000+port)
					if !tc.end {
						open = append(open, c)
						continue
					}
					if err := c.Close(context.Background()); err != nil {
						t.Fatal(err)
					}
					<-served //nolint:errcheck // only its return is awaited
				}
				if associatesFrom(t, srv, "192.0.2.1", 1010) {
					t.Error("the source associated beyond its share, which its abandoned calls hold")
				}
				a.hold.Store(false)
				var others []*Client
				for _, host := range []string{"192.0.2.2", "192.0.2.3"} {
					c, _, err := dialFrom(t, srv, host, 1000)
					if err != nil {
						t.Fatalf("%s refused while another source's calls hold its share: %v", host, err)
					}
					if _, err := c.Identify(context.Background()); err != nil {
						t.Errorf("Identify from %s: %v", host, err)
					}
					others = append(others, c)
				}
				if n := srv.AbandonedRunning(); n != 2 {
					t.Errorf("AbandonedRunning %d, want 2", n)
				}
				a.free()
				synctest.Wait()
				for _, c := range append(open, others...) {
					_ = c.Close(context.Background())
				}
				synctest.Wait()
				if !associatesFrom(t, srv, "192.0.2.1", 1020) {
					t.Error("the share was not given back when the calls returned")
				}
				synctest.Wait()
				srv.connsMu.RLock()
				defer srv.connsMu.RUnlock()
				if srv.associations != 0 || len(srv.perSource) != 0 || srv.held != 0 || srv.stuck != 0 || len(srv.stuckBy) != 0 {
					t.Errorf("left counted: places %d, per source %v, held %d, stuck %d, by source %v",
						srv.associations, srv.perSource, srv.held, srv.stuck, srv.stuckBy)
				}
			})
		})
	}
}

// TestServer_PlaceOfAConnection: a connection holds one place, of
// MaxAssociations and of its source, from its first slot or abandoned call
// to the end of the last, in whatever order they end, and a call returned
// twice counts once.
func TestServer_PlaceOfAConnection(t *testing.T) {
	srv := NewServer(ServerOptions{MaxAssociations: 4, MaxAssociationsPerSource: 2})
	sc := &ServerConn{source: sourceKeyOf("192.0.2.1:1000")}
	want := func(step string, places, stuck, transfers int) {
		t.Helper()
		if srv.associations != places || srv.perSource[sc.source] != places || srv.stuck != stuck || srv.stuckBy[sc.source] != transfers {
			t.Errorf("%s: places %d (source %d), stuck %d (source %d); want %d, %d, %d", step,
				srv.associations, srv.perSource[sc.source], srv.stuck, srv.stuckBy[sc.source], places, stuck, transfers)
		}
	}
	if limit, _ := srv.takeSlot(sc); limit != "" {
		t.Fatalf("takeSlot refused by %s", limit)
	}
	want("slot", 1, 0, 0)
	decision := srv.abandonWork(sc, heldDecision)
	send := srv.abandonCall(sc)()
	closing := srv.abandonClose(sc, nil)()
	want("slot and three calls", 1, 1, 1)
	srv.releaseSlot(sc)
	srv.releaseSlot(sc)
	want("slot given back", 1, 1, 1)
	decision()
	decision()
	want("decision returned", 1, 1, 1)
	send()
	want("Send returned", 1, 0, 0)
	closing()
	want("Close returned", 0, 0, 0)
	late := srv.abandonWork(sc, heldDecision) // a refused connection's
	want("call without a slot", 1, 1, 0)
	late()
	want("and returned", 0, 0, 0)
	if len(srv.perSource) != 0 || len(srv.stuckBy) != 0 {
		t.Errorf("sources kept: %v, %v", srv.perSource, srv.stuckBy)
	}
}

// TestServe_SourceWithStuckTransfersRefusedUnread: once connections whose
// transport's Receive or Send did not return hold a source's share, a
// further connection of that source is refused with nothing read or sent,
// so that it cannot be one more; another source still associates.
func TestServe_SourceWithStuckTransfersRefusedUnread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{MaxAssociations: 4, MaxAssociationsPerSource: 2})
		var returned []func()
		for range 2 {
			returned = append(returned, srv.abandonCall(&ServerConn{source: sourceKeyOf("192.0.2.1:1000")})())
		}
		cl, sv := loopbackPair()
		defer func() { _ = cl.Close() }()
		addr := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 1001}
		if err := srv.Serve(context.Background(), sourceTransport{sv, addr}); !errors.Is(err, ErrLimitReached) {
			t.Errorf("Serve = %v, want ErrLimitReached at once", err)
		}
		if !associatesFrom(t, srv, "192.0.2.2", 1000) {
			t.Error("another source was refused")
		}
		for _, r := range returned {
			r()
		}
		if !associatesFrom(t, srv, "192.0.2.1", 1002) {
			t.Error("the source was refused after the calls returned")
		}
	})
}

// slowCloseFileProvider holds each Close until release is closed.
type slowCloseFileProvider struct {
	*memFileProvider
	release chan struct{}
}

func (p slowCloseFileProvider) Close(context.Context, FileHandle) error {
	<-p.release
	return nil
}

// TestServer_FileCloseAtTheEndStaysInTheShare: an association that ended
// keeps its place, in its source's share, while the FileProvider closes
// the files it left open: a source that repeats that is refused at its
// share, and another source is served.
func TestServer_FileCloseAtTheEndStaysInTheShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fp := slowCloseFileProvider{newMemFileProvider(), make(chan struct{})}
		fp.addFile("a.txt", []byte("a"))
		srv := NewServer(ServerOptions{MaxAssociations: 4, MaxAssociationsPerSource: 2, FileProvider: fp})
		var ended []<-chan error
		for port := range 2 {
			c, served, err := dialFrom(t, srv, "192.0.2.1", 1000+port)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.FileOpen(context.Background(), "a.txt"); err != nil {
				t.Fatal(err)
			}
			_ = c.Abort(context.Background())
			synctest.Wait()
			ended = append(ended, served)
		}
		if associatesFrom(t, srv, "192.0.2.1", 1010) {
			t.Error("the source associated beyond its share, which the closes of its files hold")
		}
		if !associatesFrom(t, srv, "192.0.2.2", 1000) {
			t.Error("another source was refused")
		}
		close(fp.release)
		for _, served := range ended {
			_ = waitServe(t, served)
		}
		if !associatesFrom(t, srv, "192.0.2.1", 1020) {
			t.Error("the share was not given back when the files were closed")
		}
	})
}
