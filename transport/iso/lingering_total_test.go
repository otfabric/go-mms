// SPDX-License-Identifier: MIT

package iso

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// TestListener_LingeringTotalCountsWhatCloseLeaves: a handshake goroutine
// held in the connection authorizer when Listener.Close ends its opening is
// counted in the gauge Lingering while it runs and in the cumulative
// LingeringTotal for good; TimedOut, which counts only the deadline, stays
// 0. Before v1.25.0 no cumulative counter kept it once it returned.
func TestListener_LingeringTotalCountsWhatCloseLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		pl := newPipeListener(2)
		l := NewListener(pl, WithHandshakeTimeout(time.Hour), WithConnectionAuthorizer(func(context.Context, ConnectionRequest) error {
			close(entered)
			<-release // ignores ctx
			return nil
		}))
		var freed sync.Once
		free := func() { freed.Do(func() { close(release) }) }
		defer free() // also after a failed assertion
		startAcceptLoop(l)
		res := opening(t, pl, nil)
		<-entered
		synctest.Wait()
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		st := l.Stats()
		if st.Lingering != 1 || st.LingeringTotal != 1 || st.TimedOut != 0 {
			t.Fatalf("after Close with the authorizer held: Lingering %d, LingeringTotal %d, TimedOut %d; want 1, 1, 0", st.Lingering, st.LingeringTotal, st.TimedOut)
		}
		free()
		synctest.Wait()
		<-res //nolint:errcheck // only its return is awaited
		st = l.Stats()
		if st.Lingering != 0 || st.LingeringTotal != 1 {
			t.Errorf("after the authorizer returned: Lingering %d, LingeringTotal %d; want 0, 1", st.Lingering, st.LingeringTotal)
		}
	})
}

// TestListener_LingeringTotalCountsTheDeadline: an opening that the
// handshake deadline ends while its authorizer runs is counted in TimedOut
// and in LingeringTotal, and stays counted after the authorizer returns.
func TestListener_LingeringTotalCountsTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		pl := newPipeListener(2)
		l := NewListener(pl, WithHandshakeTimeout(time.Second), WithConnectionAuthorizer(func(context.Context, ConnectionRequest) error {
			close(entered)
			<-release // ignores ctx
			return nil
		}))
		var freed sync.Once
		free := func() { freed.Do(func() { close(release) }) }
		defer func() { _ = l.Close() }()
		defer free() // also after a failed assertion
		startAcceptLoop(l)
		res := opening(t, pl, nil)
		<-entered
		time.Sleep(2 * time.Second)
		synctest.Wait()
		st := l.Stats()
		if st.Lingering != 1 || st.LingeringTotal != 1 || st.TimedOut != 1 {
			t.Fatalf("after the deadline with the authorizer held: Lingering %d, LingeringTotal %d, TimedOut %d; want 1, 1, 1", st.Lingering, st.LingeringTotal, st.TimedOut)
		}
		free()
		synctest.Wait()
		<-res //nolint:errcheck // only its return is awaited
		st = l.Stats()
		if st.Lingering != 0 || st.LingeringTotal != 1 || st.TimedOut != 1 {
			t.Errorf("after the authorizer returned: Lingering %d, LingeringTotal %d, TimedOut %d; want 0, 1, 1", st.Lingering, st.LingeringTotal, st.TimedOut)
		}
	})
}
