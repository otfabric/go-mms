// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// sendFailingCloseHeld is a closeHeldTransport whose Send fails once
// failSend is set.
type sendFailingCloseHeld struct {
	*closeHeldTransport
	failSend atomic.Bool
}

func (t *sendFailingCloseHeld) Send(ctx context.Context, b []byte) error {
	if t.failSend.Load() {
		return errors.New("send failed")
	}
	return t.closeHeldTransport.Send(ctx, b)
}

// servedCloseHeld associates a client with srv over a closeHeldTransport
// and returns them with Serve's result.
func servedCloseHeld(t *testing.T, srv *Server) (*Client, *sendFailingCloseHeld, <-chan error) {
	t.Helper()
	cl, sv := loopbackPair()
	st := &sendFailingCloseHeld{closeHeldTransport: newCloseHeldTransport(sv)}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(context.Background(), st) }()
	c, err := NewClient(context.Background(), cl, DialOptions{})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c, st, served
}

func identifyAnything(context.Context, IdentifyRequest) (*ServerIdentity, error) {
	return &ServerIdentity{}, nil
}

// TestShutdown_TransportCloseHeldReturnsAtItsBound: Shutdown of an idle
// association whose custom Transport's Close does not return returns at
// its bound (DrainTimeout, before its context and the Close's own
// second), and counts the Close in Abandoned and, until it returns,
// AbandonedRunning. Serve has returned. Before, Shutdown waited for that
// Close without a bound.
func TestShutdown_TransportCloseHeldReturnsAtItsBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const drain = 500 * time.Millisecond
		srv := NewServer(ServerOptions{DrainTimeout: drain})
		srv.HandleIdentify(identifyAnything)
		c, st, served := servedCloseHeld(t, srv)
		defer func() { _ = c.Abort(context.Background()) }()
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		st.armed.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		start := time.Now()
		ret := make(chan error, 1)
		go func() { ret <- srv.Shutdown(ctx) }()
		returned := false
		select {
		case err := <-ret:
			returned = true
			if d := time.Since(start); d != drain {
				t.Errorf("Shutdown returned after %v, want its bound, DrainTimeout (%v)", d, drain)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Shutdown = %v, want the bound's DeadlineExceeded", err)
			}
		case <-time.After(time.Hour):
			t.Errorf("Shutdown (DrainTimeout %v) has not returned an hour later: it waits for the transport's Close without a bound; Abandoned %d", drain, srv.Abandoned())
		}
		serveReturned := false
		if returned {
			if a, r := srv.Abandoned(), srv.AbandonedRunning(); a != 1 || r != 1 {
				t.Errorf("Abandoned %d, AbandonedRunning %d at Shutdown's return; want the held Close counted: 1, 1", a, r)
			}
			select {
			case <-served: //nolint:errcheck // only its return is awaited
				serveReturned = true
			default:
				t.Error("Serve has not returned after Shutdown")
			}
		}
		st.free()
		if !returned {
			<-ret //nolint:errcheck // only its return is awaited
		}
		if !serveReturned {
			<-served //nolint:errcheck // only its return is awaited
		}
		synctest.Wait()
		if a, r := srv.Abandoned(), srv.AbandonedRunning(); returned && (a != 1 || r != 0) {
			t.Errorf("after the Close returned: Abandoned %d, AbandonedRunning %d; want 1, 0", a, r)
		}
	})
}

// TestShutdown_BusyAssociationWithTransportCloseHeld: an association
// still handling a request at the bound is closed without waiting for
// the Close: Shutdown returns at its bound, the Serve is counted then,
// and the Close a second after it started (closeTimeout). Before,
// Shutdown sent the ABRT and then waited for the Close without a bound.
func TestShutdown_BusyAssociationWithTransportCloseHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{DrainTimeout: time.Second})
		handler := make(chan struct{})
		entered := make(chan struct{})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			close(entered)
			<-handler
			return &ServerIdentity{}, nil
		})
		c, st, served := servedCloseHeld(t, srv)
		defer func() { _ = c.Abort(context.Background()) }()
		go func() { _, _ = c.Identify(context.Background()) }()
		<-entered
		st.armed.Store(true)
		start := time.Now()
		ret := make(chan error, 1)
		go func() { ret <- srv.Shutdown(context.Background()) }()
		returned := false
		select {
		case <-ret: //nolint:errcheck // only its return is awaited
			returned = true
			if d := time.Since(start); d != time.Second {
				t.Errorf("Shutdown returned after %v, want DrainTimeout (1s)", d)
			}
		case <-time.After(time.Hour):
			t.Errorf("Shutdown has not returned an hour later: it waits for the transport's Close without a bound")
		}
		if returned {
			synctest.Wait()
			if a, r := srv.Abandoned(), srv.AbandonedRunning(); a != 1 || r != 1 {
				t.Errorf("at Shutdown's return: Abandoned %d, AbandonedRunning %d; want the Serve: 1, 1", a, r)
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if a, r := srv.Abandoned(), srv.AbandonedRunning(); a != 2 || r != 2 {
				t.Errorf("a second later: Abandoned %d, AbandonedRunning %d; want the Serve and the Close: 2, 2", a, r)
			}
		}
		close(handler)
		st.free()
		if !returned {
			<-ret //nolint:errcheck // only its return is awaited
		}
		<-served //nolint:errcheck // only its return is awaited
		synctest.Wait()
		if r := srv.AbandonedRunning(); r != 0 {
			t.Errorf("AbandonedRunning %d after both returned, want 0", r)
		}
	})
}

// TestServerConnAbort_TransportCloseHeldBoundedAndCounted: ServerConn.Abort
// with a context without a deadline returns a second after it closed a
// transport whose Close does not return, with an error matching
// context.DeadlineExceeded; the Close is counted in Abandoned and
// AbandonedRunning until it returns, and Serve has returned. Before,
// Abort waited for that Close without a bound.
func TestServerConnAbort_TransportCloseHeldBoundedAndCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		srv.HandleIdentify(identifyAnything)
		c, st, served := servedCloseHeld(t, srv)
		defer func() {
			_ = c.Abort(context.Background())
			_ = srv.Shutdown(context.Background())
		}()
		if _, err := c.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		conns := srv.Connections()
		if len(conns) != 1 {
			t.Fatalf("%d connections, want 1", len(conns))
		}
		st.armed.Store(true)
		start := time.Now()
		ret := make(chan error, 1)
		go func() { ret <- conns[0].Abort(context.Background()) }()
		returned := false
		select {
		case err := <-ret:
			returned = true
			if d := time.Since(start); d != time.Second {
				t.Errorf("Abort returned after %v, want a second", d)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Abort = %v, want DeadlineExceeded", err)
			}
		case <-time.After(time.Hour):
			t.Errorf("Abort has not returned an hour later: it waits for the transport's Close without a bound")
		}
		if returned {
			synctest.Wait()
			if a, r := srv.Abandoned(), srv.AbandonedRunning(); a != 1 || r != 1 {
				t.Errorf("Abandoned %d, AbandonedRunning %d; want 1, 1", a, r)
			}
			select {
			case <-served: //nolint:errcheck // only its return is awaited
				served = nil
			default:
				t.Error("Serve has not returned after Abort")
			}
		}
		st.free()
		if !returned {
			<-ret //nolint:errcheck // only its return is awaited
		}
		if served != nil {
			<-served //nolint:errcheck // only its return is awaited
		}
		synctest.Wait()
		if r := srv.AbandonedRunning(); r != 0 {
			t.Errorf("AbandonedRunning %d after the Close returned, want 0", r)
		}
	})
}

// TestServer_FailedWriteWithTransportCloseHeld: a response write that
// fails closes the transport; a Close that does not return holds Serve a
// second (closeTimeout), then is counted in Abandoned and
// AbandonedRunning until it returns. Before, Serve waited for that Close
// without a bound, holding its association.
func TestServer_FailedWriteWithTransportCloseHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		srv.HandleIdentify(identifyAnything)
		c, st, served := servedCloseHeld(t, srv)
		defer func() {
			st.free()
			_ = c.Abort(context.Background())
			_ = srv.Shutdown(context.Background())
		}()
		st.armed.Store(true)
		st.failSend.Store(true)
		start := time.Now()
		go func() { _, _ = c.Identify(context.Background()) }()
		returned := false
		select {
		case err := <-served:
			returned = true
			if d := time.Since(start); d != time.Second {
				t.Errorf("Serve returned after %v, want a second", d)
			}
			if err == nil {
				t.Error("Serve = nil after a failed write")
			}
		case <-time.After(time.Hour):
			t.Error("Serve has not returned an hour after a failed write: it waits for the transport's Close")
		}
		if returned {
			synctest.Wait()
			if a, r := srv.Abandoned(), srv.AbandonedRunning(); a != 1 || r != 1 {
				t.Errorf("Abandoned %d, AbandonedRunning %d; want 1, 1", a, r)
			}
		}
		st.free()
		if !returned {
			<-served //nolint:errcheck // only its return is awaited
		}
		synctest.Wait()
		if r := srv.AbandonedRunning(); r != 0 {
			t.Errorf("AbandonedRunning %d after the Close returned, want 0", r)
		}
	})
}

// pduLimitExitTransport is a Transport whose MaxMMSPDU calls
// runtime.Goexit, before the association's connection exists.
type pduLimitExitTransport struct {
	Transport
	closed atomic.Bool
}

func (t *pduLimitExitTransport) MaxMMSPDU() int { runtime.Goexit(); return 0 }

func (t *pduLimitExitTransport) Close() error {
	t.closed.Store(true)
	return t.Transport.Close()
}

// TestServe_GoexitBeforeTheConnectionClosesTheTransport: a transport
// method that calls runtime.Goexit before the association's connection
// exists still has its transport closed.
func TestServe_GoexitBeforeTheConnectionClosesTheTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, sv := loopbackPair()
		tr := &pduLimitExitTransport{Transport: sv}
		srv := NewServer(ServerOptions{})
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			_ = srv.Serve(context.Background(), tr)
		}()
		<-ended
		if !tr.closed.Load() {
			t.Error("transport not closed after runtime.Goexit")
		}
	})
}
