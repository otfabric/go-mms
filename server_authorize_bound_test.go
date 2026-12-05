// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// heldAuthorizer holds its calls while hold is set, ignoring ctx, until
// release is closed; it counts its calls and allows.
type heldAuthorizer struct {
	hold    atomic.Bool
	calls   atomic.Int64
	entered chan struct{}
	once    sync.Once
	release chan struct{}
	freed   sync.Once
}

func newHeldAuthorizer() *heldAuthorizer {
	return &heldAuthorizer{entered: make(chan struct{}), release: make(chan struct{})}
}

func (a *heldAuthorizer) free() { a.freed.Do(func() { close(a.release) }) }

func (a *heldAuthorizer) authorize(context.Context, AuthorizationRequest) error {
	a.calls.Add(1)
	if a.hold.Load() {
		a.once.Do(func() { close(a.entered) })
		<-a.release
	}
	return nil
}

// isAccessDenied reports whether err is a ServiceError access,
// object-access-denied.
func isAccessDenied(err error) bool {
	var se *ServiceError
	return errors.As(err, &se) && se.Class == ErrorClassAccess && se.Code == 3
}

// TestAuthorizer_BoundRefusesAndCounts: an Authorizer that ignores its
// context and does not return within AuthorizeTimeout (default 5s)
// refuses its request at the bound (access, object-access-denied) with
// a reason matching ErrDecisionTimedOut; the call is counted in
// AuthorizerStats, Abandoned and AbandonedRunning; the association's
// next request is refused without calling the Authorizer while the call
// runs; once it returns, its decision is discarded, the counts settle,
// and the Authorizer is asked again. Before v1.25.0 the request stayed
// unanswered for as long as the Authorizer ran.
func TestAuthorizer_BoundRefusesAndCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newHeldAuthorizer()
		var events []SecurityEvent
		var mu sync.Mutex
		srv := NewServer(ServerOptions{Authorize: a.authorize, SecurityEvents: func(e SecurityEvent) {
			if e.Kind == SecurityDecision {
				mu.Lock()
				events = append(events, e)
				mu.Unlock()
			}
		}})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		c, served := serveLoopback(t, srv, DialOptions{})
		defer func() {
			a.free()
			_ = c.Close(context.Background())
			<-served //nolint:errcheck // only its return is awaited
			_ = srv.Shutdown(context.Background())
		}()
		a.hold.Store(true)
		res := make(chan error, 1)
		start := time.Now()
		go func() { _, err := c.Identify(context.Background()); res <- err }()
		<-a.entered
		time.Sleep(time.Hour)
		synctest.Wait()
		var err error
		select {
		case err = <-res:
		default:
			t.Fatalf("an Authorizer that has not returned for an hour: the request is unanswered; Abandoned %d", srv.Abandoned())
		}
		if !isAccessDenied(err) {
			t.Errorf("Identify = %v, want ServiceError access/object-access-denied", err)
		}
		if d := time.Since(start); d > time.Hour {
			t.Errorf("answered after %v", d)
		}
		if st := srv.AuthorizerStats(); st != (AuthorizerStats{Abandoned: 1, Running: 1}) {
			t.Errorf("AuthorizerStats = %+v, want Abandoned 1, Running 1", st)
		}
		if ab, r := srv.Abandoned(), srv.AbandonedRunning(); ab != 1 || r != 1 {
			t.Errorf("Abandoned %d, AbandonedRunning %d; want 1, 1", ab, r)
		}
		srv.flushLanes()
		mu.Lock()
		if len(events) != 1 || !errors.Is(events[0].Err, ErrDecisionTimedOut) {
			t.Errorf("decision events %+v, want one refusal matching ErrDecisionTimedOut", events)
		}
		mu.Unlock()

		// The next request while the call runs: refused at once, not asked.
		if _, err := c.Identify(context.Background()); !isAccessDenied(err) {
			t.Errorf("Identify while the abandoned call runs = %v, want a refusal", err)
		}
		if n := a.calls.Load(); n != 1 {
			t.Errorf("Authorizer called %d times, want 1", n)
		}
		if st := srv.AuthorizerStats(); st.NotCalled != 1 {
			t.Errorf("AuthorizerStats = %+v, want NotCalled 1", st)
		}

		a.hold.Store(false)
		a.free()
		synctest.Wait()
		if st := srv.AuthorizerStats(); st != (AuthorizerStats{Abandoned: 1, Late: 1, NotCalled: 1}) {
			t.Errorf("AuthorizerStats after the call returned = %+v", st)
		}
		if r := srv.AbandonedRunning(); r != 0 {
			t.Errorf("AbandonedRunning %d after the call returned, want 0", r)
		}
		if _, err := c.Identify(context.Background()); err != nil {
			t.Errorf("Identify after the call returned = %v, want it asked and allowed", err)
		}
		if n := a.calls.Load(); n != 2 {
			t.Errorf("Authorizer called %d times, want 2", n)
		}
	})
}

// TestAuthorizer_AbandonedCallHoldsCapacity: an abandoned Authorizer call
// holds a place of MaxAssociations until it returns, also after its
// association ended: with MaxAssociations 2, one more association fits
// beside it, not two; when it returns its place is given back.
func TestAuthorizer_AbandonedCallHoldsCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newHeldAuthorizer()
		srv := NewServer(ServerOptions{Authorize: a.authorize, MaxAssociations: 2, AuthorizeTimeout: time.Second})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		c, served, err := dialFrom(t, srv, "192.0.2.1", 1000)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			a.free()
			_ = srv.Shutdown(context.Background())
		}()
		a.hold.Store(true)
		if _, err := c.Identify(context.Background()); !isAccessDenied(err) {
			t.Fatalf("Identify = %v, want a refusal at AuthorizeTimeout", err)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-served //nolint:errcheck // only its return is awaited
		a.hold.Store(false)
		b, _, err := dialFrom(t, srv, "192.0.2.2", 1000)
		if err != nil {
			t.Fatalf("one association beside the abandoned call: %v", err)
		}
		if associatesFrom(t, srv, "192.0.2.3", 1000) {
			t.Error("two associations fitted beside the abandoned call with MaxAssociations 2")
		}
		_ = b.Abort(context.Background())
		a.free()
		synctest.Wait()
		if !associatesFrom(t, srv, "192.0.2.3", 1001) {
			t.Error("the abandoned call's place was not given back when it returned")
		}
	})
}

// TestAuthorizer_ReturningAtTheBoundStands: a call that returns as the
// bound passes, before it is abandoned, decides: its allow stands and
// nothing is counted.
func TestAuthorizer_ReturningAtTheBoundStands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newHeldAuthorizer()
		srv := NewServer(ServerOptions{Authorize: a.authorize, AuthorizeTimeout: time.Second})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		c, served := serveLoopback(t, srv, DialOptions{})
		defer func() {
			a.free()
			_ = c.Close(context.Background())
			<-served //nolint:errcheck // only its return is awaited
		}()
		var hooked atomic.Bool
		testHookAuthorizeBound = func() {
			hooked.Store(true)
			a.free()
			synctest.Wait() // the call has returned
		}
		defer func() { testHookAuthorizeBound = nil }()
		a.hold.Store(true)
		if _, err := c.Identify(context.Background()); err != nil {
			t.Errorf("Identify = %v, want the decision that came at the bound", err)
		}
		if !hooked.Load() {
			t.Fatal("the bound was not reached")
		}
		if st := srv.AuthorizerStats(); st != (AuthorizerStats{}) {
			t.Errorf("AuthorizerStats = %+v, want nothing counted", st)
		}
	})
}

// TestAuthorizer_ShutdownEndsTheWait: Shutdown, which ends the handlers'
// context when it stops waiting, ends the wait for an Authorizer before
// its bound: the request is refused (ErrDecisionEnded) and the call is
// counted until it returns.
func TestAuthorizer_ShutdownEndsTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newHeldAuthorizer()
		srv := NewServer(ServerOptions{Authorize: a.authorize, AuthorizeTimeout: time.Minute, DrainTimeout: time.Second})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		c, served := serveLoopback(t, srv, DialOptions{})
		defer func() {
			a.free()
			_ = c.Abort(context.Background())
		}()
		a.hold.Store(true)
		go func() { _, _ = c.Identify(context.Background()) }()
		<-a.entered
		start := time.Now()
		_ = srv.Shutdown(context.Background())
		if err := waitServe(t, served); err == nil {
			t.Error("Serve returned nil after Shutdown")
		}
		if d := time.Since(start); d >= time.Minute {
			t.Errorf("Serve returned %v after Shutdown, want before the AuthorizeTimeout", d)
		}
		if st := srv.AuthorizerStats(); st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("AuthorizerStats = %+v, want the call abandoned and running", st)
		}
	})
}

// TestAuthorizer_GoexitStillEndsTheAssociation: an Authorizer that calls
// runtime.Goexit, now on a goroutine of its own, still ends its
// association, as before.
func TestAuthorizer_GoexitStillEndsTheAssociation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{Authorize: func(context.Context, AuthorizationRequest) error {
			runtime.Goexit()
			return nil
		}})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
		c, _ := serveLoopback(t, srv, DialOptions{})
		defer func() { _ = c.Abort(context.Background()) }()
		if _, err := c.Identify(context.Background()); !errors.Is(err, ErrClosed) {
			t.Errorf("Identify = %v, want the association ended", err)
		}
		if st := srv.AuthorizerStats(); st != (AuthorizerStats{}) {
			t.Errorf("AuthorizerStats = %+v, want nothing abandoned", st)
		}
	})
}

// TestServerOptions_AuthorizeTimeout: zero means DefaultAuthorizeTimeout;
// a negative value or one above MaxAuthorizeTimeout is refused, so no
// value waits without a bound.
func TestServerOptions_AuthorizeTimeout(t *testing.T) {
	for _, tc := range []struct {
		d        time.Duration
		rejected bool
		want     time.Duration
	}{
		{0, false, DefaultAuthorizeTimeout},
		{time.Second, false, time.Second},
		{MaxAuthorizeTimeout, false, MaxAuthorizeTimeout},
		{MaxAuthorizeTimeout + 1, true, DefaultAuthorizeTimeout},
		{-1, true, DefaultAuthorizeTimeout},
	} {
		opts := ServerOptions{AuthorizeTimeout: tc.d}
		if err := opts.Validate(); errors.Is(err, ErrInvalidArgument) != tc.rejected {
			t.Errorf("AuthorizeTimeout %v: Validate = %v, want rejected %v", tc.d, err, tc.rejected)
		}
		if got := NewServer(opts).authorizeTimeout; got != tc.want {
			t.Errorf("AuthorizeTimeout %v: bound %v, want %v", tc.d, got, tc.want)
		}
	}
}

// TestDecisionTimeoutError: the reasons name the bound.
func TestDecisionTimeoutError(t *testing.T) {
	for _, e := range []*decisionTimeoutError{{bound: time.Second}, {bound: time.Second, notCalled: true}} {
		if !errors.Is(e, ErrDecisionTimedOut) || e.Error() == "" {
			t.Errorf("%#v: %q", e, e.Error())
		}
	}
}
