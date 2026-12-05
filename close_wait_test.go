// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A slow observation callback that is running when Close is called, and
// still running when the association has been released, is waited for:
// Close delivers everything queued behind it within its bound and
// discards nothing. At v1.20.0 Close discarded the queue at once.
func TestClose_SlowCallbackRunningDeliversTheQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var arm atomic.Bool
		var calls atomic.Int64
		c, served := obsDial(t, identifyServer(t), 64, DialOptions{RawHook: func(string, []byte) {
			calls.Add(1)
			if arm.Load() {
				time.Sleep(10 * time.Millisecond) // slow, not blocked
			}
		}})
		arm.Store(true)
		for range 4 {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait() // the delivery goroutine is in the slow hook
		if c.obs.app.mark() == 0 {
			t.Fatal("no callback running when Close is called")
		}
		start := time.Now()
		if err := c.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if d := time.Since(start); d >= defaultDrainTimeout {
			t.Errorf("Close took %v, want less than the drain bound", d)
		}
		st, obs := c.CloseStats(), c.ObservationStats()
		if st.DiscardedObservations != 0 || st.Abandoned != 0 || obs.Dropped != 0 {
			t.Errorf("CloseStats = %+v, ObservationStats = %+v, want nothing discarded or abandoned", st, obs)
		}
		// 2 association units + 4 requests and responses + Conclude
		// request and response + RLRQ and RLRE.
		if n := calls.Load(); n != 14 {
			t.Errorf("RawHook called %d times, want 14", n)
		}
		_ = waitServe(t, served)
	})
}

// A blocked observation callback is waited for until Close's bound: then
// what is still queued is discarded and the callback abandoned, both
// counted, and Close returns. At v1.20.0 Close returned at once.
func TestClose_BlockedCallbackAbandonedAtTheBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const bound = 300 * time.Millisecond
		g := newGate()
		var arm atomic.Bool
		c, served := obsDial(t, identifyServer(t), 64, DialOptions{DrainTimeout: bound, RawHook: func(string, []byte) {
			if arm.Load() {
				g.hold()
			}
		}})
		arm.Store(true)
		for range 4 {
			if _, err := c.Identify(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		<-g.entered
		synctest.Wait()
		start := time.Now()
		_ = c.Close(context.Background())
		if d := time.Since(start); d != bound {
			t.Errorf("Close returned after %v, want the drain bound %v", d, bound)
		}
		st := c.CloseStats()
		if st.DiscardedObservations == 0 || st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("CloseStats = %+v, want observations discarded and the callback abandoned and running", st)
		}
		arm.Store(false)
		close(g.open)
		<-c.obs.done
		if st := c.CloseStats(); st.Running != 0 {
			t.Errorf("CloseStats after the callback returned = %+v, want none running", st)
		}
		_ = waitServe(t, served)
	})
}

// Close called from an observation callback cannot wait for that
// callback: it returns at its bound, with the callback counted as
// abandoned, and does not deadlock. Abort called there returns at once.
func TestClose_FromTheCallbackReturnsAtTheBound(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*Client) error
		want time.Duration
	}{
		{"Close", func(c *Client) error { return c.Close(context.Background()) }, 300 * time.Millisecond},
		{"Abort", func(c *Client) error { return c.Abort(context.Background()) }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var client atomic.Pointer[Client]
				var once atomic.Bool
				took := make(chan time.Duration, 1)
				c, served := obsDial(t, identifyServer(t), 64, DialOptions{DrainTimeout: 300 * time.Millisecond, RawHook: func(string, []byte) {
					if c := client.Load(); c != nil && once.CompareAndSwap(false, true) {
						start := time.Now()
						_ = tc.stop(c)
						took <- time.Since(start)
					}
				}})
				client.Store(c)
				_, _ = c.Identify(context.Background()) // its hook closes the client
				if d := <-took; d != tc.want {
					t.Errorf("%s from the callback returned after %v, want %v", tc.name, d, tc.want)
				}
				<-c.obs.done
				if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 0 {
					t.Errorf("CloseStats = %+v, want the calling callback abandoned once, none running", st)
				}
				_ = waitServe(t, served)
			})
		})
	}
}
