// SPDX-License-Identifier: MIT

package iso

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// OBS-R03: a log handler that blocks neither delays nor drops a security
// event, and the losses of the two are counted apart. Before v1.27.0 both
// shared one queue, one goroutine and one count: no refusal was delivered
// while the handler blocked.
func TestListener_BlockedLoggerDoesNotHoldSecurityEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &blockingHandler{release: make(chan struct{})}
		var events atomic.Int64
		pl := newPipeListener(1)
		l := NewListener(pl, WithHandshakeTimeout(time.Hour), WithLogger(slog.New(h)),
			WithConnectionAuthorizer(func(context.Context, ConnectionRequest) error { return errors.New("refused") }),
			WithSecurityEvents(func(e SecurityEvent) {
				if e.Kind == ConnectionRefused {
					events.Add(1)
				}
			}))
		startAcceptLoop(l)
		const n = 400
		for range n {
			<-opening(t, pl, nil)
			synctest.Wait()
		}
		st := l.Stats()
		if events.Load() != n || st.DroppedSecurityEvents != 0 {
			t.Errorf("%d of %d refusals delivered while the log handler blocks, %+v; want all at once", events.Load(), n, st)
		}
		if st.DroppedLogRecords == 0 || st.DroppedEvents != st.DroppedLogRecords {
			t.Errorf("%+v; want the dropped log records counted, and nothing else", st)
		}
		close(h.release)
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// OBS-R03: a SecurityEvents function that blocks under a flood of refusals
// keeps at most lane.Length events, counts the rest as security events, and
// holds no log record back; Close ends both within one handshake timeout
// and counts the call it left.
func TestListener_SecurityEventFloodBoundedAndCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		h := &blockingHandler{release: make(chan struct{})}
		close(h.release)
		pl := newPipeListener(1)
		l := NewListener(pl, WithHandshakeTimeout(openingTimeout), WithLogger(slog.New(h)),
			WithConnectionAuthorizer(func(context.Context, ConnectionRequest) error { return errors.New("refused") }),
			WithSecurityEvents(func(SecurityEvent) { <-release }))
		startAcceptLoop(l)
		const n = 400
		for range n {
			<-opening(t, pl, nil)
			synctest.Wait()
		}
		// One runs, 256 wait.
		if st := l.Stats(); st.DroppedSecurityEvents != n-257 || st.DroppedLogRecords != 0 {
			t.Errorf("%+v; want %d security events dropped and no log record", st, n-257)
		}
		start := time.Now()
		_ = l.Close()
		st := l.Stats()
		if d := time.Since(start); d != openingTimeout || st.DroppedSecurityEvents != n-1 || st.AbandonedEvents != 1 || st.AbandonedEventsRunning != 1 {
			t.Errorf("Close took %v, %+v; want %v, %d dropped, one call abandoned and running", d, st, openingTimeout, n-1)
		}
		close(release)
		synctest.Wait()
		if st := l.Stats(); st.AbandonedEventsRunning != 0 {
			t.Errorf("%+v after the function returned", st)
		}
	})
}
