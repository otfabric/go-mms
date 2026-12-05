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

// sourceTransport is a Transport with a remote address.
type sourceTransport struct {
	Transport
	addr net.Addr
}

func (a sourceTransport) RemoteAddr() net.Addr { return a.addr }

// dialFrom associates a client with srv over a loopback whose server end
// reports the remote address host:port.
func dialFrom(t *testing.T, srv *Server, host string, port int) (*Client, <-chan error, error) {
	t.Helper()
	cl, sv := loopbackPair()
	served := make(chan error, 1)
	addr := &net.TCPAddr{IP: net.ParseIP(host), Port: port}
	go func() { served <- srv.Serve(context.Background(), sourceTransport{sv, addr}) }()
	c, err := NewClient(context.Background(), cl, DialOptions{})
	if err != nil {
		_ = cl.Close()
	}
	return c, served, err
}

// MaxAssociationsPerSource refuses one more association from a source
// that holds that many, as MaxAssociations does, while other sources are
// served; a source that ends one may associate again. A share of
// MaxAssociations or more lets one source hold every slot.
func TestServer_MaxAssociationsPerSource(t *testing.T) {
	t.Run("limited", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			srv := NewServer(ServerOptions{MaxAssociationsPerSource: 2})
			srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
			var held []*Client
			for port := range 2 {
				c, _, err := dialFrom(t, srv, "192.0.2.1", 1000+port)
				if err != nil {
					t.Fatalf("association %d from the source: %v", port+1, err)
				}
				held = append(held, c)
			}
			_, served, err := dialFrom(t, srv, "192.0.2.1", 1002)
			var se *ServiceError
			if !errors.As(err, &se) || se.Class != ErrorClassResource {
				t.Errorf("third association from the source = %v, want a resource refusal", err)
			}
			if err := <-served; !errors.Is(err, ErrLimitReached) {
				t.Errorf("its Serve = %v, want ErrLimitReached", err)
			}
			other, _, err := dialFrom(t, srv, "192.0.2.2", 1000)
			if err != nil {
				t.Fatalf("association from another source: %v", err)
			}
			if _, err := other.Identify(context.Background()); err != nil {
				t.Errorf("Identify from another source: %v", err)
			}
			if err := held[0].Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			synctest.Wait() // its Serve returned and gave back the slot
			again, _, err := dialFrom(t, srv, "192.0.2.1", 1003)
			if err != nil {
				t.Fatalf("association from the source after one ended: %v", err)
			}
			for _, c := range []*Client{held[1], other, again} {
				_ = c.Close(context.Background())
			}
			_ = srv.Shutdown(context.Background())
		})
	})
	t.Run("every slot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// A share of MaxAssociations or more lets one source take
			// every slot: the choice is the caller's.
			srv := NewServer(ServerOptions{MaxAssociations: 3, MaxAssociationsPerSource: 3})
			var held []*Client
			for port := range 3 {
				c, _, err := dialFrom(t, srv, "192.0.2.1", 1000+port)
				if err != nil {
					t.Fatalf("association %d from one source: %v", port+1, err)
				}
				held = append(held, c)
			}
			if _, _, err := dialFrom(t, srv, "192.0.2.2", 1000); !errors.Is(err, ErrAssociationFailed) {
				t.Errorf("another source when one holds every slot = %v, want a refusal", err)
			}
			for _, c := range held {
				_ = c.Close(context.Background())
			}
			_ = srv.Shutdown(context.Background())
		})
	})
}

// With the default options one source holds at most 8 associations at a
// time: the next one from it is refused, while another source is still
// served a day later. Before v1.21.2 one source could take every
// MaxAssociations slot (100) and keep them while it sent nothing.
func TestServer_DefaultSourceShareLeavesSlotsForOtherSources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		var held []*Client
		refused := 0
		for port := range srv.maxAssociations {
			c, _, err := dialFrom(t, srv, "198.51.100.7", 2000+port)
			if err != nil {
				var se *ServiceError
				if !errors.As(err, &se) || se.Class != ErrorClassResource {
					t.Fatalf("association %d from one source = %v, want a resource refusal", port+1, err)
				}
				refused++
				continue
			}
			held = append(held, c)
		}
		if len(held) != defaultMaxAssociationsPerSource || refused != srv.maxAssociations-defaultMaxAssociationsPerSource {
			t.Errorf("one source of %d tries: %d associated, %d refused; want %d associated", srv.maxAssociations, len(held), refused, defaultMaxAssociationsPerSource)
		}
		time.Sleep(24 * time.Hour) // the source sends nothing
		synctest.Wait()
		other, _, err := dialFrom(t, srv, "203.0.113.9", 3000)
		if err != nil {
			t.Fatalf("another source while one holds its share idle for a day: %v", err)
		}
		if _, err := other.Identify(context.Background()); err != nil {
			t.Errorf("Identify from another source: %v", err)
		}
		_ = other.Close(context.Background())
		for _, c := range held {
			_ = c.Abort(context.Background())
		}
		_ = srv.Shutdown(context.Background())
	})
}

// IPv6 sources share by their /64: two addresses of one /64 count as one
// source, another /64 as another. An IPv4-mapped IPv6 address is its
// IPv4 address.
func TestServer_SourceShareGroupsIPv6By64(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{MaxAssociationsPerSource: 2})
		var held []*Client
		for i, host := range []string{"2001:db8::1", "2001:db8::2"} {
			c, _, err := dialFrom(t, srv, host, 1000+i)
			if err != nil {
				t.Fatalf("association from %s: %v", host, err)
			}
			held = append(held, c)
		}
		if _, _, err := dialFrom(t, srv, "2001:db8::ffff", 1002); !errors.Is(err, ErrAssociationFailed) {
			t.Errorf("a third address of the /64 = %v, want a refusal", err)
		}
		c, _, err := dialFrom(t, srv, "2001:db8:0:1::1", 1003)
		if err != nil {
			t.Errorf("another /64: %v", err)
		} else {
			held = append(held, c)
		}
		for _, c := range held {
			_ = c.Close(context.Background())
		}
		_ = srv.Shutdown(context.Background())
	})
}

// The option sets the server's per-source limit; zero and negative values
// mean the default, 8: no value removes it.
func TestServerOptions_MaxAssociationsPerSource(t *testing.T) {
	for v, want := range map[int]int{0: defaultMaxAssociationsPerSource, -1: defaultMaxAssociationsPerSource, 3: 3, 1000: 1000} {
		if got := NewServer(ServerOptions{MaxAssociationsPerSource: v}).maxPerSource; got != want {
			t.Errorf("MaxAssociationsPerSource %d: maxPerSource %d, want %d", v, got, want)
		}
	}
	for remote, want := range map[string]string{
		"192.0.2.1:102":           "192.0.2.1",
		"[::ffff:192.0.2.1]:102":  "192.0.2.1",
		"[2001:db8::1]:102":       "2001:db8::/64",
		"[2001:db8::2:3:4:5]:102": "2001:db8::/64",
		"[fe80::1%eth0]:102":      "fe80::/64",
		"[2001:db8:0:1::1]:102":   "2001:db8:0:1::/64",
		"pipe":                    "pipe",
		"host.example:102":        "host.example",
	} {
		if got := sourceOf(remote); got != want {
			t.Errorf("sourceOf(%q) = %q, want %q", remote, got, want)
		}
	}
}

// IdleTimeout aborts an association whose peer sends nothing for that
// long, and only then: requests keep it. Without it (the default) an idle
// association stays.
func TestServer_IdleTimeout(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			srv := NewServer(ServerOptions{IdleTimeout: time.Second})
			srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
			c, served := serveLoopback(t, srv, DialOptions{})
			start := time.Now()
			for range 5 {
				time.Sleep(600 * time.Millisecond)
				if _, err := c.Identify(context.Background()); err != nil {
					t.Fatalf("Identify within the idle timeout: %v", err)
				}
			}
			active := time.Now()
			err := <-served
			if d := time.Since(active); d != time.Second {
				t.Errorf("Serve returned %v after the last request, want IdleTimeout (1s); %v in all", d, time.Since(start))
			}
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrClosed) {
				t.Errorf("Serve = %v, want DeadlineExceeded and ErrClosed", err)
			}
			<-c.Done()
			if err := c.Err(); err == nil {
				t.Error("client not told the association ended")
			}
			_ = c.Close(context.Background())
		})
	})
	t.Run("default", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			srv := identifyServer(t)
			c, served := serveLoopback(t, srv, DialOptions{})
			time.Sleep(time.Hour)
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatalf("Identify after an hour without an idle timeout: %v", err)
			}
			_ = c.Close(context.Background())
			_ = waitServe(t, served)
		})
	})
}
