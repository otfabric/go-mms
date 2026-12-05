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
// served; a source that ends one may associate again. Without it (the
// default) one source may hold every slot.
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
	t.Run("default", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			srv := NewServer(ServerOptions{MaxAssociations: 3})
			var held []*Client
			for port := range 3 {
				c, _, err := dialFrom(t, srv, "192.0.2.1", 1000+port)
				if err != nil {
					t.Fatalf("association %d from one source without a per-source limit: %v", port+1, err)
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

// The option sets the server's per-source limit; zero and negative values
// set none.
func TestServerOptions_MaxAssociationsPerSource(t *testing.T) {
	for v, want := range map[int]int{0: 0, -1: -1, 3: 3} {
		if got := NewServer(ServerOptions{MaxAssociationsPerSource: v}).maxPerSource; got != want {
			t.Errorf("MaxAssociationsPerSource %d: maxPerSource %d, want %d", v, got, want)
		}
	}
	if s := sourceOf("192.0.2.1:102"); s != "192.0.2.1" {
		t.Errorf("sourceOf(host:port) = %q", s)
	}
	if s := sourceOf("pipe"); s != "pipe" {
		t.Errorf("sourceOf(no port) = %q", s)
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
