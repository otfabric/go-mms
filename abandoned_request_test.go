// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-mms/internal/codec"
)

// TestAbandonedRequestTimeoutEndsAssociation: with
// MMSOptions.AbandonedRequestTimeout, a request whose caller gave up and
// that the server never answers ends the association, so that the
// request waiting for its slot fails instead of waiting for good.
func TestAbandonedRequestTimeoutEndsAssociation(t *testing.T) {
	opts := defaultDialOptions()
	opts.MMS.AbandonedRequestTimeout = 50 * time.Millisecond
	c, srv, _ := limitClient(t, 1, opts)
	ctx := context.Background()

	actx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	abandoned := make(chan error, 1)
	go func() { _, err := c.Identify(actx); abandoned <- err }()
	srv.handleDataRequest(ctx) // read, never answered
	if err := <-abandoned; !errors.Is(err, ErrInvokeTimeout) {
		t.Fatalf("abandoned Identify = %v, want ErrInvokeTimeout", err)
	}

	next := make(chan error, 1)
	go func() { _, err := c.Identify(ctx); next <- err }()
	waitWaiting(t, c, 1)

	select {
	case err := <-next:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("waiting Identify = %v, want ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting Identify still waits after AbandonedRequestTimeout")
	}
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("association not ended")
	}
	if err := c.Err(); !errors.Is(err, ErrClosed) || !errors.Is(err, ErrInvokeTimeout) {
		t.Fatalf("Err() = %v, want ErrClosed and ErrInvokeTimeout", err)
	}
	if st := c.AbandonedRequestStats(); st != (AbandonedRequestStats{Abandoned: 1, Unanswered: 1, TimedOut: true}) {
		t.Errorf("AbandonedRequestStats = %+v", st)
	}
}

// TestAbandonedRequestTimeoutAnsweredInTime: a late response that
// arrives before AbandonedRequestTimeout frees the slot and the
// association stays up.
func TestAbandonedRequestTimeoutAnsweredInTime(t *testing.T) {
	opts := defaultDialOptions()
	opts.MMS.AbandonedRequestTimeout = 300 * time.Millisecond
	c, srv, _ := limitClient(t, 1, opts)
	ctx := context.Background()

	actx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	abandoned := make(chan error, 1)
	go func() { _, err := c.Identify(actx); abandoned <- err }()
	lateID, _, _ := srv.handleDataRequest(ctx)
	if err := <-abandoned; !errors.Is(err, ErrInvokeTimeout) {
		t.Fatalf("abandoned Identify = %v, want ErrInvokeTimeout", err)
	}
	srv.sendIdentifyResponse(ctx, lateID)

	next := make(chan error, 1)
	go func() { _, err := c.Identify(ctx); next <- err }()
	id, _, _ := srv.handleDataRequest(ctx)
	srv.sendIdentifyResponse(ctx, id)
	if err := <-next; err != nil {
		t.Fatalf("next Identify: %v", err)
	}

	time.Sleep(400 * time.Millisecond) // past the timeout of the answered request
	if err := c.Err(); err != nil {
		t.Fatalf("association ended after an answered request: %v", err)
	}
	if st := c.AbandonedRequestStats(); st != (AbandonedRequestStats{Abandoned: 1, AnsweredLate: 1}) {
		t.Errorf("AbandonedRequestStats = %+v, want one abandoned request answered late", st)
	}
}

// abandonOne sends an Identify that the server reads and never answers,
// and returns when its caller gave up, after d.
func abandonOne(t *testing.T, c *Client, srv *mockServer, d time.Duration) codec.InvokeID {
	t.Helper()
	actx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	abandoned := make(chan error, 1)
	go func() { _, err := c.Identify(actx); abandoned <- err }()
	id, _, _ := srv.handleDataRequest(context.Background())
	if err := <-abandoned; !errors.Is(err, ErrInvokeTimeout) {
		t.Fatalf("abandoned Identify = %v, want ErrInvokeTimeout", err)
	}
	return id
}

// With AbandonedRequestTimeout zero, a server that never answers a
// request whose caller gave up holds the request window for 30s, not
// longer: the association then ends, the request waiting for the slot
// fails with ErrClosed, nothing more is sent, and Err reports the reason.
// In v1.23.0 zero meant no bound and the waiting request waited for good.
func TestAbandonedRequest_SilentServerHoldsTheWindowOnlyUntilTheBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, srv, mt := limitClient(t, 1, defaultDialOptions())
		abandonOne(t, c, srv, time.Second)
		abandonedAt := time.Now()

		next := make(chan error, 1)
		go func() { _, err := c.Identify(context.Background()); next <- err }()
		synctest.Wait()
		if n := c.tracker.WaitingCount(); n != 1 {
			t.Fatalf("waiting = %d, want 1", n)
		}

		time.Sleep(defaultAbandonedRequestTimeout - time.Nanosecond)
		synctest.Wait()
		select {
		case err := <-next:
			t.Fatalf("waiting Identify ended before the bound: %v", err)
		default:
		}
		if err := c.Err(); err != nil {
			t.Fatalf("association ended before the bound: %v", err)
		}
		if st := c.AbandonedRequestStats(); st != (AbandonedRequestStats{Abandoned: 1, Outstanding: 1}) {
			t.Errorf("before the bound: %+v", st)
		}

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		select {
		case err := <-next:
			if !errors.Is(err, ErrClosed) {
				t.Errorf("waiting Identify = %v, want ErrClosed", err)
			}
		default:
			t.Fatal("waiting Identify still waits after the bound")
		}
		if got := time.Since(abandonedAt); got != defaultAbandonedRequestTimeout {
			t.Errorf("the association ended %v after the request was abandoned, want %v", got, defaultAbandonedRequestTimeout)
		}
		select {
		case <-c.Done():
		default:
			t.Fatal("association not ended at the bound")
		}
		if err := c.Err(); !errors.Is(err, ErrClosed) || !errors.Is(err, ErrInvokeTimeout) {
			t.Errorf("Err = %v, want ErrClosed and ErrInvokeTimeout", err)
		}
		if n := len(mt.toServer); n != 0 {
			t.Errorf("%d PDUs sent past the window", n)
		}
		if st := c.AbandonedRequestStats(); st != (AbandonedRequestStats{Abandoned: 1, Unanswered: 1, TimedOut: true}) {
			t.Errorf("after the bound: %+v", st)
		}
	})
}

// A late response to an abandoned request that arrives after the bound
// completes no request: the association has ended, the request that
// waited for the slot fails with ErrClosed and not with that response,
// and the abandoned request is counted unanswered. A new request on a
// fresh association, with the same invoke ID, gets only its own answer.
// In v1.23.0 the association did not end at the bound, so the late
// response freed the slot and the waiting request waited until then.
func TestAbandonedRequest_LateAnswerNeverCompletesANewerRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, srv, mt := limitClient(t, 1, defaultDialOptions())
		srv.vendor = "late"
		lateID := abandonOne(t, c, srv, time.Second)

		waiting := make(chan error, 1)
		go func() {
			id, err := c.Identify(context.Background())
			if err == nil {
				err = fmt.Errorf("answered with vendor %q", id.Vendor)
			}
			waiting <- err
		}()
		time.Sleep(defaultAbandonedRequestTimeout)
		synctest.Wait()
		srv.sendIdentifyResponse(context.Background(), lateID) // after the bound
		synctest.Wait()

		select {
		case err := <-waiting:
			if !errors.Is(err, ErrClosed) {
				t.Errorf("waiting Identify = %v, want ErrClosed", err)
			}
		default:
			t.Fatal("waiting Identify still waits after the bound")
		}
		if n := len(mt.toServer); n != 0 {
			t.Errorf("%d PDUs sent on the ended association", n)
		}
		if st := c.AbandonedRequestStats(); st.Abandoned != 1 || st.Unanswered != 1 || st.AnsweredLate != 0 || !st.TimedOut {
			t.Errorf("%+v, want the abandoned request unanswered at the bound", st)
		}

		c2, srv2, _ := limitClient(t, 1, defaultDialOptions())
		srv2.vendor = "own"
		answered := make(chan *ServerIdentity, 1)
		go func() {
			id, err := c2.Identify(context.Background())
			if err != nil {
				t.Errorf("Identify on the fresh association: %v", err)
			}
			answered <- id
		}()
		id, _, _ := srv2.handleDataRequest(context.Background())
		if id != lateID {
			t.Fatalf("invoke ID %d on the fresh association, want the reused %d", id, lateID)
		}
		srv2.sendIdentifyResponse(context.Background(), id)
		if got := <-answered; got == nil || got.Vendor != "own" {
			t.Errorf("Identify = %+v, want its own answer (vendor own)", got)
		}
		if st := c2.AbandonedRequestStats(); st != (AbandonedRequestStats{}) {
			t.Errorf("fresh association: %+v, want zero", st)
		}
	})
}

// The requests outstanding never exceed the negotiated
// max-services-outstanding-calling: not while abandoned requests hold
// every slot, and not right after the bound, when the association ends
// and the waiting requests fail instead of being sent. In v1.23.0 the
// waiting requests waited for good.
func TestAbandonedRequest_OutstandingNeverExceedsTheNegotiatedLimit(t *testing.T) {
	const limit, waiters = 2, 3
	synctest.Test(t, func(t *testing.T) {
		c, srv, mt := limitClient(t, limit, defaultDialOptions())
		if got := c.Negotiated().MaxOutCalling; got != limit {
			t.Fatalf("MaxOutCalling = %d, want %d", got, limit)
		}
		actx, cancel := context.WithTimeout(context.Background(), time.Second)
		abandoned := make(chan error, limit)
		for range limit {
			go func() { _, err := c.Identify(actx); abandoned <- err }()
		}
		for range limit {
			srv.handleDataRequest(context.Background())
		}
		for range limit {
			if err := <-abandoned; !errors.Is(err, ErrInvokeTimeout) {
				t.Fatalf("abandoned Identify = %v, want ErrInvokeTimeout", err)
			}
		}
		cancel()

		results := make(chan error, waiters)
		for range waiters {
			go func() { _, err := c.Identify(context.Background()); results <- err }()
		}
		check := func(when string) {
			t.Helper()
			// What the server has read and not answered, plus what is
			// sent and not read yet.
			if atServer := limit + len(mt.toServer); atServer > limit {
				t.Errorf("%s: %d requests outstanding at the server, limit %d", when, atServer, limit)
			}
			if n := c.tracker.PendingCount(); n > limit {
				t.Errorf("%s: %d requests pending at the client, limit %d", when, n, limit)
			}
		}
		synctest.Wait()
		check("abandoned requests hold every slot")
		if n := c.tracker.WaitingCount(); n != waiters {
			t.Errorf("waiting = %d, want %d", n, waiters)
		}

		time.Sleep(defaultAbandonedRequestTimeout - time.Nanosecond) // from the abandonment
		synctest.Wait()
		check("just before the bound")
		if st := c.AbandonedRequestStats(); st.Outstanding != limit || c.Err() != nil {
			t.Fatalf("just before the bound: %+v, Err %v", st, c.Err())
		}

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		check("right after the bound")
		for range waiters {
			select {
			case err := <-results:
				if !errors.Is(err, ErrClosed) {
					t.Errorf("waiting Identify = %v, want ErrClosed", err)
				}
			default:
				t.Fatal("a waiting Identify still waits after the bound")
			}
		}
		if n := c.tracker.PendingCount(); n != 0 {
			t.Errorf("%d requests pending after the association ended", n)
		}
		if st := c.AbandonedRequestStats(); st != (AbandonedRequestStats{Abandoned: limit, Unanswered: limit, TimedOut: true}) {
			t.Errorf("after the bound: %+v", st)
		}
	})
}

// A request that was answered or ended before its caller's give-up is
// noticed is not abandoned: nothing is counted and no bound is started,
// so the association stays up past it.
func TestAbandonedRequest_AnsweredBeforeTheGiveUpIsNotWatched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, srv, _ := limitClient(t, 1, defaultDialOptions())
		done := make(chan error, 1)
		go func() { _, err := c.Identify(context.Background()); done <- err }()
		id, _, _ := srv.handleDataRequest(context.Background())
		srv.sendIdentifyResponse(context.Background(), id)
		if err := <-done; err != nil {
			t.Fatalf("Identify: %v", err)
		}
		c.watchAbandoned(id) // as when the caller's context ended as the answer arrived
		time.Sleep(2 * defaultAbandonedRequestTimeout)
		synctest.Wait()
		if err := c.Err(); err != nil {
			t.Fatalf("association ended for an answered request: %v", err)
		}
		if st := c.AbandonedRequestStats(); st != (AbandonedRequestStats{}) {
			t.Errorf("AbandonedRequestStats = %+v, want zero", st)
		}
	})
}
