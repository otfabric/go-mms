// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
)

// TestServer_ShareCountsEveryConnection: every connection is counted
// against a source, whatever its transport reports. With MaxAssociations
// 3 and a share of 2, a peer's third association is refused, a client from an
// IP address is still served, and the counts per source return to zero
// when the associations end.
func TestServer_ShareCountsEveryConnection(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(Transport) Transport
	}{
		{"transport", func(tr Transport) Transport { return tr }},
		{"RemoteAddrTransport", func(tr Transport) Transport { return sourceTransport{tr, nil} }},
		{"unix", func(tr Transport) Transport { return sourceTransport{tr, &net.UnixAddr{Net: "unix"}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewServer(ServerOptions{MaxAssociations: 3, MaxAssociationsPerSource: 2})
				srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
				var held []*Client
				defer func() {
					for _, c := range held {
						_ = c.Abort(context.Background())
					}
					_ = srv.Shutdown(context.Background())
				}()
				dial := func() (*Client, error) {
					cl, sv := loopbackPair()
					go func() { _ = srv.Serve(context.Background(), tc.wrap(sv)) }()
					c, err := NewClient(context.Background(), cl, DialOptions{})
					if err != nil {
						_ = cl.Close()
					}
					return c, err
				}
				for i := range 2 {
					c, err := dial()
					if err != nil {
						t.Fatalf("association %d of the peer: %v", i+1, err)
					}
					held = append(held, c)
				}
				if c, err := dial(); err == nil {
					held = append(held, c)
					t.Error("the peer's third association was accepted: it holds every slot")
				}
				ip, _, err := dialFrom(t, srv, "192.0.2.1", 1000)
				if err != nil {
					t.Fatalf("a client from an IP address beside the peer: %v", err)
				}
				held = append(held, ip)
				if _, err := ip.Identify(context.Background()); err != nil {
					t.Errorf("Identify from the IP client: %v", err)
				}
				for _, c := range held {
					_ = c.Abort(context.Background())
				}
				held = nil
				synctest.Wait()
				srv.connsMu.RLock()
				n, a := len(srv.perSource), srv.associations
				srv.connsMu.RUnlock()
				if n != 0 || a != 0 {
					t.Errorf("after every association ended: %d sources counted, %d associations; want 0, 0", n, a)
				}
			})
		})
	}
}

// TestSourceKeyOf: a remote address keys its source; the unnamed key is
// apart from every host.
func TestSourceKeyOf(t *testing.T) {
	unnamed := sourceKeyOf("")
	if unnamed.host != "" || !unnamed.unnamed {
		t.Errorf("sourceKeyOf(\"\") = %+v", unnamed)
	}
	for _, remote := range []string{"192.0.2.1:102", "[2001:db8::1]:102", ":102", "host"} {
		k := sourceKeyOf(remote)
		if k == unnamed || k.host != sourceOf(remote) {
			t.Errorf("sourceKeyOf(%q) = %+v, want host %q apart from the unnamed key", remote, k, sourceOf(remote))
		}
	}
}
