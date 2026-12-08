// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"testing"
	"testing/synctest"
)

// TestServerOptions_ShareBelowMaxAssociations: Validate refuses an
// explicit MaxAssociationsPerSource of MaxAssociations or more when
// MaxAssociations (zero means 100) is above 1, whatever else is set, and
// names both options; MaxAssociations 1 and smaller shares are taken.
// Before v1.25.0 every share was taken.
func TestServerOptions_ShareBelowMaxAssociations(t *testing.T) {
	accept := func(context.Context, *AuthContext) (AuthResult, error) { return AuthResult{Accept: true}, nil }
	for _, tc := range []struct {
		name         string
		opts         ServerOptions
		wantRejected bool
	}{
		{"default total, share 100", ServerOptions{MaxAssociationsPerSource: 100}, true},
		{"default total, share 99", ServerOptions{MaxAssociationsPerSource: 99}, false},
		{"total 3, share 3", ServerOptions{MaxAssociations: 3, MaxAssociationsPerSource: 3}, true},
		{"total 3, share 4", ServerOptions{MaxAssociations: 3, MaxAssociationsPerSource: 4}, true},
		{"total 3, share 2", ServerOptions{MaxAssociations: 3, MaxAssociationsPerSource: 2}, false},
		{"total 2, share 2", ServerOptions{MaxAssociations: 2, MaxAssociationsPerSource: 2}, true},
		{"total 2, share 1", ServerOptions{MaxAssociations: 2, MaxAssociationsPerSource: 1}, false},
		{"total 3, share 3, Authenticator", ServerOptions{MaxAssociations: 3, MaxAssociationsPerSource: 3, Authenticate: accept}, true},
		{"total 3, share 3, IdleTimeout", ServerOptions{MaxAssociations: 3, MaxAssociationsPerSource: 3, IdleTimeout: 1}, true},
		{"total 1, share 1", ServerOptions{MaxAssociations: 1, MaxAssociationsPerSource: 1}, false},
		{"total 1, share 5", ServerOptions{MaxAssociations: 1, MaxAssociationsPerSource: 5}, false},
		{"total 1, default share", ServerOptions{MaxAssociations: 1}, false},
		{"refuse every association, share 5", ServerOptions{MaxAssociations: -1, MaxAssociationsPerSource: 5}, false},
		{"defaults", ServerOptions{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.opts.Validate()
			if !tc.wantRejected {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "MaxAssociationsPerSource") || !strings.Contains(err.Error(), "MaxAssociations ") {
				t.Fatalf("Validate = %v, want ErrInvalidArgument naming MaxAssociationsPerSource and MaxAssociations", err)
			}
			srv := NewServer(tc.opts)
			cl, sv := loopbackPair()
			if serr := srv.Serve(context.Background(), sv); !errors.Is(serr, ErrInvalidArgument) {
				t.Errorf("Serve = %v, want the Validate error", serr)
			}
			_ = cl.Close()
		})
	}
}

// TestServer_DefaultShareBelowSmallLimits: with the default share and a
// MaxAssociations from 2 to 9, one IPv4 source holds min(8,
// MaxAssociations-1) associations; the next from it is refused and
// another source is still served. Before v1.25.0 the default share was 8
// whatever MaxAssociations was, so up to a MaxAssociations of 8 one source
// held every slot.
func TestServer_DefaultShareBelowSmallLimits(t *testing.T) {
	for total := 2; total <= 9; total++ {
		t.Run(fmt.Sprint(total), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewServer(ServerOptions{MaxAssociations: total})
				srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
				want := min(defaultMaxAssociationsPerSource, total-1)
				var held []*Client
				defer func() {
					for _, c := range held {
						_ = c.Abort(context.Background())
					}
					_ = srv.Shutdown(context.Background())
				}()
				for port := range total {
					c, _, err := dialFrom(t, srv, "192.0.2.1", 1000+port)
					if err != nil {
						if port != want {
							t.Fatalf("association %d from one source of MaxAssociations %d: %v; want %d associated", port+1, total, err, want)
						}
						var se *ServiceError
						if !errors.As(err, &se) || se.Class != ErrorClassResource {
							t.Fatalf("association %d from one source = %v, want a resource refusal", port+1, err)
						}
						break
					}
					held = append(held, c)
				}
				if len(held) != want {
					t.Fatalf("one source of MaxAssociations %d holds %d associations, want %d", total, len(held), want)
				}
				other, _, err := dialFrom(t, srv, "192.0.2.2", 1000)
				if err != nil {
					t.Fatalf("another source while the first holds its share: %v", err)
				}
				held = append(held, other)
				if _, err := other.Identify(context.Background()); err != nil {
					t.Errorf("Identify from another source: %v", err)
				}
			})
		})
	}
}

// TestServer_DefaultShareIPv6By64: with MaxAssociations 3 and the default
// share (2), addresses of one IPv6 /64 hold two associations together, and
// another /64 is still served. Before v1.25.0 the /64 took all 3.
func TestServer_DefaultShareIPv6By64(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{MaxAssociations: 3})
		var held []*Client
		defer func() {
			for _, c := range held {
				_ = c.Abort(context.Background())
			}
			_ = srv.Shutdown(context.Background())
		}()
		for i, host := range []string{"2001:db8::1", "2001:db8::2"} {
			c, _, err := dialFrom(t, srv, host, 1000+i)
			if err != nil {
				t.Fatalf("association from %s: %v", host, err)
			}
			held = append(held, c)
		}
		c, _, err := dialFrom(t, srv, "2001:db8::3", 1002)
		if err == nil {
			held = append(held, c)
			t.Fatal("a third address of the /64 associated: the /64 holds every slot")
		}
		c, _, err = dialFrom(t, srv, "2001:db8:0:1::1", 1003)
		if err != nil {
			t.Fatalf("another /64: %v", err)
		}
		held = append(held, c)
	})
}

// TestServer_ShareCountsAssociationsInAuthentication: the slot is taken
// before the Authenticator runs, so associations of one source that wait
// for their authentication count against its share: with MaxAssociations
// 3 (share 2), a third from that source is refused while two wait, and
// another source is authenticated and served. Before v1.25.0 the third
// took the last slot and the other source was refused.
func TestServer_ShareCountsAssociationsInAuthentication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var opened bool
		srv := NewServer(ServerOptions{
			MaxAssociations: 3,
			Authenticate: func(_ context.Context, a *AuthContext) (AuthResult, error) {
				if tcp, ok := a.RemoteAddr.(*net.TCPAddr); ok && tcp.IP.Equal(net.ParseIP("192.0.2.1")) {
					g.hold() // ignores ctx
				}
				return AuthResult{Accept: true}, nil
			},
		})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		type dialed struct {
			c   *Client
			err error
		}
		pending := make(chan dialed, 3)
		defer func() {
			if !opened {
				close(g.open)
			}
			synctest.Wait()
			for len(pending) > 0 {
				if d := <-pending; d.c != nil {
					_ = d.c.Abort(context.Background())
				}
			}
			_ = srv.Shutdown(context.Background())
		}()
		for port := range 2 {
			go func() {
				c, _, err := dialFrom(t, srv, "192.0.2.1", 1000+port)
				pending <- dialed{c, err}
			}()
		}
		<-g.entered
		synctest.Wait() // both wait in the Authenticator
		third, _, err := dialFrom(t, srv, "192.0.2.1", 1002)
		if err == nil {
			_ = third.Abort(context.Background())
			t.Error("a third association of a source whose two wait for authentication associated")
		}
		other, _, err := dialFrom(t, srv, "192.0.2.2", 1000)
		if err != nil {
			t.Fatalf("another source while one source's associations wait for authentication: %v", err)
		}
		defer func() { _ = other.Abort(context.Background()) }()
		if _, err := other.Identify(context.Background()); err != nil {
			t.Errorf("Identify from another source: %v", err)
		}
	})
}

// TestServer_ShareHoldsForAuthenticatedSources: an Authenticator does not
// lift the share: with MaxAssociations 3 and every association
// authenticated, one source holds 2, its third is refused, and another
// source is served. Before v1.25.0 the source held all 3.
func TestServer_ShareHoldsForAuthenticatedSources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{
			MaxAssociations: 3,
			Authenticate: func(context.Context, *AuthContext) (AuthResult, error) {
				return AuthResult{Accept: true, Token: "user"}, nil
			},
		})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		var held []*Client
		defer func() {
			for _, c := range held {
				_ = c.Abort(context.Background())
			}
			_ = srv.Shutdown(context.Background())
		}()
		for port := range 2 {
			c, _, err := dialFrom(t, srv, "192.0.2.1", 1000+port)
			if err != nil {
				t.Fatalf("authenticated association %d: %v", port+1, err)
			}
			held = append(held, c)
		}
		c, _, err := dialFrom(t, srv, "192.0.2.1", 1002)
		if err == nil {
			held = append(held, c)
			t.Fatal("an authenticated source took every slot")
		}
		other, _, err := dialFrom(t, srv, "192.0.2.2", 1000)
		if err != nil {
			t.Fatalf("another source: %v", err)
		}
		held = append(held, other)
	})
}

// TestServer_OneAssociationServer: with MaxAssociations 1 the one
// association is its source's (no share is below 1), and the next one,
// from any source, is refused by MaxAssociations.
func TestServer_OneAssociationServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{MaxAssociations: 1})
		if srv.maxPerSource != 1 {
			t.Errorf("share %d, want 1", srv.maxPerSource)
		}
		c, _, err := dialFrom(t, srv, "192.0.2.1", 1000)
		if err != nil {
			t.Fatalf("the one association: %v", err)
		}
		defer func() {
			_ = c.Abort(context.Background())
			_ = srv.Shutdown(context.Background())
		}()
		_, served, err := dialFrom(t, srv, "192.0.2.2", 1000)
		if err == nil {
			t.Fatal("a second association of a server of one associated")
		}
		if serr := <-served; !errors.Is(serr, ErrLimitReached) || !strings.Contains(fmt.Sprint(serr), "MaxAssociations (1)") {
			t.Errorf("its Serve = %v, want ErrLimitReached by MaxAssociations", serr)
		}
	})
}

// TestServerOptions_MaxAssociationsLimit: MaxAssociations above
// MaxAssociationsLimit is refused, so that no value removes the bound.
// Before v1.25.0 math.MaxInt was taken.
func TestServerOptions_MaxAssociationsLimit(t *testing.T) {
	for _, tc := range []struct {
		v        int
		rejected bool
	}{{MaxAssociationsLimit, false}, {MaxAssociationsLimit + 1, true}, {math.MaxInt, true}, {-1, false}, {0, false}} {
		err := ServerOptions{MaxAssociations: tc.v}.Validate()
		if got := errors.Is(err, ErrInvalidArgument); got != tc.rejected {
			t.Errorf("MaxAssociations %d: Validate = %v, want rejected %v", tc.v, err, tc.rejected)
		}
	}
}
