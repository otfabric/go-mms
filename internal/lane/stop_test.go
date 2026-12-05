// SPDX-License-Identifier: MIT

package lane

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Stop on a lane that is not running returns at once; a function put
// after Stop is dropped, counted, and never runs.
func TestLane_StopIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lane
		if n, a := l.Stop(context.Background()); n != 0 || a {
			t.Errorf("Stop on an idle lane = %d, %v; want 0, false", n, a)
		}
		ran := false
		if l.Put(func() { ran = true }) {
			t.Error("Put after Stop queued the function")
		}
		synctest.Wait()
		if ran || l.Dropped() != 1 {
			t.Errorf("after Stop: ran %v, Dropped %d; want false, 1", ran, l.Dropped())
		}
		select {
		case <-l.Flush():
		default:
			t.Error("Flush after Stop did not return at once")
		}
	})
}

// Stop waits for what is queued while it runs within its context: every
// function runs, none is discarded or abandoned.
func TestLane_StopDrainsWithinItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lane
		var ran atomic.Int64
		for range 10 {
			l.Put(func() {
				time.Sleep(10 * time.Millisecond)
				ran.Add(1)
			})
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		start := time.Now()
		n, a := l.Stop(ctx)
		if d := time.Since(start); d != 100*time.Millisecond {
			t.Errorf("Stop returned after %v, want 100ms (the ten functions)", d)
		}
		if n != 0 || a || ran.Load() != 10 || l.Dropped() != 0 || l.Abandoned() != 0 {
			t.Errorf("Stop = %d, %v; ran %d, Dropped %d, Abandoned %d; want everything run", n, a, ran.Load(), l.Dropped(), l.Abandoned())
		}
	})
}

// At its context's end Stop discards what is queued and abandons the
// function running: both are counted, Running shows the abandoned one
// until it returns, and nothing queued before Stop runs after it.
func TestLane_StopDiscardsAndAbandonsAtItsBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lane
		release := make(chan struct{})
		entered := make(chan struct{})
		var after atomic.Int64
		l.Put(func() {
			close(entered)
			<-release
		})
		for range 4 {
			l.Put(func() { after.Add(1) })
		}
		<-entered
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		n, a := l.Stop(ctx)
		if d := time.Since(start); d != 300*time.Millisecond {
			t.Errorf("Stop returned after %v, want its bound 300ms", d)
		}
		if n != 4 || !a {
			t.Errorf("Stop = %d, %v; want 4 discarded and the running one abandoned", n, a)
		}
		if l.Dropped() != 4 || l.Abandoned() != 1 || l.Running() != 1 {
			t.Errorf("Dropped %d, Abandoned %d, Running %d; want 4, 1, 1", l.Dropped(), l.Abandoned(), l.Running())
		}
		// A second Stop counts the same function only once.
		cctx, ccancel := context.WithCancel(context.Background())
		ccancel()
		if n, a := l.Stop(cctx); n != 0 || a || l.Abandoned() != 1 {
			t.Errorf("second Stop = %d, %v, Abandoned %d; want 0, false, 1", n, a, l.Abandoned())
		}
		close(release)
		synctest.Wait()
		if after.Load() != 0 {
			t.Errorf("%d functions discarded by Stop ran after it", after.Load())
		}
		if l.Running() != 0 || l.Abandoned() != 1 {
			t.Errorf("after the function returned: Running %d, Abandoned %d; want 0, 1", l.Running(), l.Abandoned())
		}
	})
}

// A function that Stop abandoned and that then calls runtime.Goexit is
// counted as dropped, leaves Running, and the lane's goroutine ends.
func TestLane_StopAbandonedGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lane
		release := make(chan struct{})
		entered := make(chan struct{})
		l.Put(func() {
			close(entered)
			<-release
			runtime.Goexit()
		})
		<-entered
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, a := l.Stop(ctx); !a {
			t.Fatal("Stop with an ended context did not abandon the running function")
		}
		close(release)
		synctest.Wait()
		if l.Running() != 0 || l.Dropped() != 1 {
			t.Errorf("Running %d, Dropped %d; want 0, 1 (the Goexit)", l.Running(), l.Dropped())
		}
		l.mu.Lock()
		running := l.running
		l.mu.Unlock()
		if running {
			t.Error("the lane's goroutine still runs after the abandoned function ended")
		}
	})
}
