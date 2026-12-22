// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// sendHeldTransport is a server Transport with a remote address whose
// Send, once armed, ignores its context and Close until release is closed.
type sendHeldTransport struct {
	Transport
	addr    net.Addr
	armed   atomic.Bool
	entered chan struct{}
	once    sync.Once
	release chan struct{}
	freed   sync.Once
}

func newSendHeldTransport(tr Transport, host string) *sendHeldTransport {
	return &sendHeldTransport{Transport: tr, addr: &net.TCPAddr{IP: net.ParseIP(host), Port: 102},
		entered: make(chan struct{}), release: make(chan struct{})}
}

func (t *sendHeldTransport) RemoteAddr() net.Addr { return t.addr }

func (t *sendHeldTransport) free() { t.freed.Do(func() { close(t.release) }) }

func (t *sendHeldTransport) Send(ctx context.Context, b []byte) error {
	if t.armed.Load() {
		t.once.Do(func() { close(t.entered) })
		<-t.release
		return errors.New("send released")
	}
	return t.Transport.Send(ctx, b)
}

// servedHeld associates a client with srv over a sendHeldTransport from
// host and returns them with Serve's result.
func servedHeld(t *testing.T, srv *Server, host string) (*Client, *sendHeldTransport, <-chan error) {
	t.Helper()
	cl, sv := loopbackPair()
	st := newSendHeldTransport(sv, host)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(context.Background(), st) }()
	c, err := NewClient(context.Background(), cl, DialOptions{})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c, st, served
}

// associatesFrom reports whether an association from host is accepted.
func associatesFrom(t *testing.T, srv *Server, host string, port int) bool {
	t.Helper()
	c, _, err := dialFrom(t, srv, host, port)
	if err != nil {
		return false
	}
	_ = c.Abort(context.Background())
	synctest.Wait()
	return true
}

// TestServer_IdleAbortWithSendIgnoringCancellation: with IdleTimeout, an
// idle association whose transport Send ignores its context and Close
// ends all the same: Serve returns within IdleTimeout and the bounds of
// the ABRT, the Send is counted in Abandoned and AbandonedRunning, and
// the association's one place, of MaxAssociations and of its source's
// share, is given back when it returns. Before v1.25.0 Serve waited for
// the Send without a bound; before v1.28.0 the Send held a place that no
// source was charged for.
func TestServer_IdleAbortWithSendIgnoringCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{IdleTimeout: time.Second, MaxAssociations: 3})
		c, st, served := servedHeld(t, srv, "192.0.2.1")
		defer func() {
			st.free()
			_ = c.Abort(context.Background())
			_ = srv.Shutdown(context.Background())
		}()
		st.armed.Store(true)
		time.Sleep(time.Hour)
		synctest.Wait()
		select {
		case err := <-served:
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrClosed) {
				t.Errorf("Serve = %v, want the idle timeout", err)
			}
		default:
			t.Fatal("an hour after IdleTimeout Serve still waits for the transport's Send")
		}
		src := sourceKeyOf("192.0.2.1:1000")
		if n, m := srv.associations, srv.perSource[src]; n != 1 || m != 1 {
			t.Errorf("%d places held after Serve returned, %d of the source; want 1, 1 for the Send", n, m)
		}
		if a, r := srv.Abandoned(), srv.AbandonedRunning(); a != 1 || r != 1 {
			t.Errorf("Abandoned %d, AbandonedRunning %d; want 1, 1", a, r)
		}
		// The abandoned Send holds one place of the source's share of 2.
		if !associatesFrom(t, srv, "192.0.2.1", 1000) {
			t.Error("the source of the ended association was refused")
		}
		st.free()
		synctest.Wait()
		if r := srv.AbandonedRunning(); r != 0 {
			t.Errorf("AbandonedRunning %d after the Send returned, want 0", r)
		}
		if a := srv.Abandoned(); a != 1 {
			t.Errorf("Abandoned %d after the Send returned, want 1 (cumulative)", a)
		}
		if n, m := srv.associations, srv.perSource[src]; n != 0 || m != 0 {
			t.Errorf("%d places held after the Send returned, %d of the source; want none", n, m)
		}
	})
}

// TestServer_ResponseWriteWithSendIgnoringCancellation: a response whose
// transport Send ignores its context and Close ends the association at
// WriteTimeout: Serve returns, the slot is given back, and the Send is
// counted and holds a place of MaxAssociations until it returns. Before
// v1.25.0 Serve waited for the Send without a bound.
func TestServer_ResponseWriteWithSendIgnoringCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{WriteTimeout: time.Second, MaxAssociations: 2})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		c, st, served := servedHeld(t, srv, "192.0.2.1")
		defer func() {
			st.free()
			_ = c.Abort(context.Background())
			_ = srv.Shutdown(context.Background())
		}()
		st.armed.Store(true)
		identified := make(chan error, 1)
		go func() { _, err := c.Identify(context.Background()); identified <- err }()
		<-st.entered
		time.Sleep(time.Hour)
		synctest.Wait()
		select {
		case err := <-served:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Serve = %v, want the write's bound", err)
			}
		default:
			t.Fatal("an hour after WriteTimeout Serve still waits for the transport's Send")
		}
		if err := <-identified; err == nil {
			t.Error("Identify answered although its response was not written")
		}
		if a, r := srv.Abandoned(), srv.AbandonedRunning(); a != 1 || r != 1 {
			t.Errorf("Abandoned %d, AbandonedRunning %d; want 1, 1", a, r)
		}
		// The slot is free, the abandoned Send holds one place of 2.
		if !associatesFrom(t, srv, "192.0.2.2", 1000) {
			t.Error("no association fits beside the abandoned Send")
		}
		a1, _, err := dialFrom(t, srv, "192.0.2.2", 1001)
		if err != nil {
			t.Fatalf("association beside the abandoned Send: %v", err)
		}
		if associatesFrom(t, srv, "192.0.2.3", 1000) {
			t.Error("a second association fitted while the abandoned Send holds a place of MaxAssociations 2")
		}
		_ = a1.Abort(context.Background())
		st.free()
		synctest.Wait()
		if r := srv.AbandonedRunning(); r != 0 {
			t.Errorf("AbandonedRunning %d after the Send returned, want 0", r)
		}
		if !associatesFrom(t, srv, "192.0.2.3", 1001) {
			t.Error("the place of the abandoned Send was not given back when it returned")
		}
	})
}
