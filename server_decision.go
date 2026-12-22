// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultAuthorizeTimeout is the bound of a call of the [Authorizer] when
// [ServerOptions.AuthorizeTimeout] is zero. Since v1.25.0.
const DefaultAuthorizeTimeout = 5 * time.Second

// MaxAuthorizeTimeout is the largest [ServerOptions.AuthorizeTimeout]:
// [ServerOptions.Validate] refuses a larger one. Since v1.25.0.
const MaxAuthorizeTimeout = time.Minute

// ErrDecisionTimedOut is matched by the reason of a request the server
// refused without the [Authorizer]'s decision: the Authorizer had not
// returned within [ServerOptions.AuthorizeTimeout], or it was not called
// because a call of it for the same association that had not returned
// within its bound still ran. Such a request is refused like any other
// (ServiceError access, object-access-denied). Since v1.25.0.
var ErrDecisionTimedOut = errors.New("mms: the authorizer did not decide within its bound")

// AuthorizerStats counts the calls of the [Authorizer] that the server
// did not wait for; see [ServerOptions.AuthorizeTimeout]. Since v1.25.0.
type AuthorizerStats struct {
	// Abandoned counts the calls that had not returned within their
	// bound: their request was refused. It only grows; each is also
	// counted in [Server.Abandoned].
	Abandoned uint64
	// Running is the number of the calls counted in Abandoned that have
	// not returned yet; each is also counted in [Server.AbandonedRunning]
	// and keeps its association's place of
	// [ServerOptions.MaxAssociations] and of its source's
	// MaxAssociationsPerSource until it returns, also after the
	// association ended.
	Running int
	// Late counts the abandoned calls that have returned since: their
	// decision was discarded.
	Late uint64
	// NotCalled counts the requests refused without calling the
	// Authorizer, because an abandoned call for their association still
	// ran.
	NotCalled uint64
}

// AuthorizerStats returns the counts of the calls of the [Authorizer]
// that the server did not wait for. Since v1.25.0.
func (s *Server) AuthorizerStats() AuthorizerStats {
	return AuthorizerStats{
		Abandoned: s.authAbandoned.Load(),
		Running:   int(s.authRunning.Load()),
		Late:      s.authLate.Load(),
		NotCalled: s.authNotCalled.Load(),
	}
}

// authorizeTimeout resolves ServerOptions.AuthorizeTimeout; Validate
// refuses the values it does not take.
func authorizeTimeout(d time.Duration) time.Duration {
	if d <= 0 || d > MaxAuthorizeTimeout {
		return DefaultAuthorizeTimeout
	}
	return d
}

// decisionTimeoutError is the reason of a request refused without the
// Authorizer's decision.
type decisionTimeoutError struct {
	bound     time.Duration
	notCalled bool
}

func (e *decisionTimeoutError) Error() string {
	if e.notCalled {
		return fmt.Sprintf("mms: the authorizer was not called: a call of it for this association that did not return within %v still runs", e.bound)
	}
	return fmt.Sprintf("mms: the authorizer did not return within %v", e.bound)
}

func (e *decisionTimeoutError) Is(target error) bool { return target == ErrDecisionTimedOut }

// The states of a decisionCall.
const (
	decisionRunning int32 = iota
	decisionReturned
	decisionAbandoned
)

// decisionCall is one call of the Authorizer on a goroutine of its own.
// done is closed when the goroutine ended; exited is set before, when the
// Authorizer called runtime.Goexit.
type decisionCall struct {
	state    atomic.Int32
	done     chan struct{}
	recorded chan struct{} // closed once the abandonment is recorded
	reason   error
	exited   bool
	release  func()
}

// callAuthorizer asks the Authorizer about req on a goroutine of its own
// and waits for it until ctx ends or s.authorizeTimeout has passed. A
// call that has not returned by then is abandoned: counted, keeping the
// place of sc until it returns (abandonWork), recorded on sc
// so that the association's next requests are refused without calling it
// again, and its decision discarded when it comes. The reason is then an
// error matching ErrDecisionTimedOut at the bound, ErrDecisionEnded when
// ctx ended first. An Authorizer that calls runtime.Goexit ends the
// calling goroutine, as when it ran there.
func (s *Server) callAuthorizer(ctx context.Context, sc *ServerConn, req AuthorizationRequest) error {
	dctx, cancel := context.WithTimeoutCause(ctx, s.authorizeTimeout, errAuthorizeBound)
	defer cancel()
	call := &decisionCall{done: make(chan struct{}), recorded: make(chan struct{})}
	go func() {
		returned := false
		defer func() {
			call.exited = !returned
			if !call.state.CompareAndSwap(decisionRunning, decisionReturned) {
				// Abandoned: its decision is discarded.
				<-call.recorded
				s.authRunning.Add(-1)
				s.authLate.Add(1)
				call.release()
			}
			close(call.done)
		}()
		if cbErr := guard(s.logger, "Authorizer", func() { call.reason = s.authorizer(dctx, req) }); cbErr != nil {
			call.reason = cbErr
		}
		returned = true
	}()
	select {
	case <-call.done:
	case <-dctx.Done():
		if testHookAuthorizeBound != nil {
			testHookAuthorizeBound()
		}
		if call.state.CompareAndSwap(decisionRunning, decisionAbandoned) {
			s.authAbandoned.Add(1)
			s.authRunning.Add(1)
			call.release = s.abandonWork(sc, heldDecision)
			close(call.recorded)
			if sc != nil {
				sc.authPending = call.done
			}
			if errors.Is(context.Cause(dctx), errAuthorizeBound) {
				s.logger.Warn("mms: authorizer did not return within AuthorizeTimeout; request refused", "service", req.Service.String(), "invoke_id", req.InvokeID, "authorize_timeout", s.authorizeTimeout)
				return &decisionTimeoutError{bound: s.authorizeTimeout}
			}
			return fmt.Errorf("%w: %w", ErrDecisionEnded, context.Cause(dctx))
		}
		<-call.done // it returned as the bound came
	}
	if call.exited {
		runtime.Goexit()
	}
	return call.reason
}

// authorizerPending reports whether an abandoned call of the Authorizer
// for sc still runs.
func (sc *ServerConn) authorizerPending() bool {
	if sc == nil || sc.authPending == nil {
		return false
	}
	select {
	case <-sc.authPending:
		sc.authPending = nil
		return false
	default:
		return true
	}
}

// errAuthorizeBound is the cause of the context of an Authorizer call
// that AuthorizeTimeout ended. It matches context.DeadlineExceeded.
var errAuthorizeBound = fmt.Errorf("authorizer not returned within ServerOptions.AuthorizeTimeout: %w", context.DeadlineExceeded)

// testHookAuthorizeBound, when set by a test, runs when an Authorizer
// call's bound ended, before the call is abandoned.
var testHookAuthorizeBound func()

// abandonWork records application code the server stopped waiting for
// that still runs (an Authorizer call, a call of a custom Transport): it
// is counted in Abandoned and AbandonedRunning, and keeps the place of sc
// (nil: a connection without a source), its source's share included, also
// after its association ended. A connection that holds no place, because
// it was refused, takes one, even beyond the limits: the call runs
// already. The returned function is called once the code has returned.
func (s *Server) abandonWork(sc *ServerConn, k heldCall) (returned func()) {
	if sc == nil {
		sc = &ServerConn{source: sourceKeyOf("")}
	}
	s.abandoned.Add(1)
	s.connsMu.Lock()
	s.held++
	s.callLocked(sc, 1, k)
	s.connsMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.connsMu.Lock()
			s.held--
			s.callLocked(sc, -1, k)
			s.connsMu.Unlock()
		})
	}
}

// abandonCall is abandonWork as serverconn calls it for a call of sc's
// transport other than its Close.
func (s *Server) abandonCall(sc *ServerConn) func() (returned func()) {
	return func() func() { return s.abandonWork(sc, heldTransfer) }
}

// heldWork returns the number of abandoned calls that still run.
func (s *Server) heldWork() int {
	s.connsMu.RLock()
	defer s.connsMu.RUnlock()
	return s.held
}
