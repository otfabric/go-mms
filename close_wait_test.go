// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"runtime"
	"strings"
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

// Close called from an observation callback recognises it and does not
// wait for it: Close returns once the association is released, the
// calling callback is counted as abandoned, and the observations queued
// behind it (the release's and the ConnectionClosed observation) are
// still delivered after it returns. Abort returns at once as before, and
// discards what is queued behind the callback.
func TestClose_FromTheCallbackDoesNotWaitForItself(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*Client) error
	}{
		{"Close", func(c *Client) error { return c.Close(context.Background()) }},
		{"Abort", func(c *Client) error { return c.Abort(context.Background()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var client atomic.Pointer[Client]
				var once atomic.Bool
				took := make(chan time.Duration, 1)
				closed := make(chan struct{})
				c, served := obsDial(t, identifyServer(t), 64, DialOptions{
					DrainTimeout: 300 * time.Millisecond,
					Metrics:      closedNotifier{closed: closed},
					RawHook: func(string, []byte) {
						if c := client.Load(); c != nil && once.CompareAndSwap(false, true) {
							start := time.Now()
							_ = tc.stop(c)
							took <- time.Since(start)
						}
					},
				})
				client.Store(c)
				_, _ = c.Identify(context.Background()) // its hook closes the client
				if d := <-took; d != 0 {
					t.Errorf("%s from the callback returned after %v, want at once", tc.name, d)
				}
				<-c.obs.done
				if tc.name == "Close" {
					// Delivered behind the calling callback. Abort, as
					// before, discards it behind the callback it abandons.
					select {
					case <-closed:
					default:
						t.Error("the ConnectionClosed observation was not delivered")
					}
				}
				st := c.CloseStats()
				if st.Abandoned != 1 || st.Running != 0 || tc.name == "Close" && st.DiscardedObservations != 0 {
					t.Errorf("CloseStats = %+v, want the calling callback abandoned once, none running, nothing discarded", st)
				}
				_ = waitServe(t, served)
			})
		})
	}
}

// closedNotifier closes closed at the ConnectionClosed observation.
type closedNotifier struct {
	NopMetrics
	closed chan struct{}
}

func (n closedNotifier) ObserveConnection(ev ConnectionEvent) {
	if ev.State == ConnectionClosed {
		close(n.closed)
	}
}

// Close of one client called from a callback of another is not told
// apart from Close called from its own: it does not wait for the callback
// its own delivery goroutine runs, counts it as abandoned, and drains
// behind it once it returns, within its bounds.
func TestClose_FromAnotherClientsCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		var armB atomic.Bool
		b, servedB := obsDial(t, identifyServer(t), 64, DialOptions{DrainTimeout: 300 * time.Millisecond, RawHook: func(string, []byte) {
			if armB.Load() {
				g.hold()
			}
		}})
		armB.Store(true)
		if _, err := b.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-g.entered // B's delivery goroutine is in its hook
		var armA, once atomic.Bool
		took := make(chan time.Duration, 1)
		a, servedA := obsDial(t, identifyServer(t), 64, DialOptions{RawHook: func(string, []byte) {
			if armA.Load() && once.CompareAndSwap(false, true) {
				start := time.Now()
				_ = b.Close(context.Background())
				took <- time.Since(start)
			}
		}})
		armA.Store(true)
		if _, err := a.Identify(context.Background()); err != nil {
			t.Fatal(err)
		}
		if d := <-took; d != 0 {
			t.Errorf("B's Close from A's callback returned after %v, want at once", d)
		}
		if st := b.CloseStats(); st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("B's CloseStats = %+v, want its running hook abandoned", st)
		}
		armB.Store(false)
		close(g.open)
		<-b.obs.done
		if st := b.CloseStats(); st.Running != 0 || st.DiscardedObservations != 0 {
			t.Errorf("B's CloseStats after its hook returned = %+v, want nothing running or discarded", st)
		}
		_ = a.Close(context.Background())
		_ = waitServe(t, servedA)
		_ = waitServe(t, servedB)
	})
}

// onCallbackGoroutine finds runApp at any depth of the goroutine that it
// called, and nowhere else: not outside it, and not on a goroutine that
// application code started. Run it also with -gcflags=all=-l.
func TestOnCallbackGoroutine(t *testing.T) {
	if onCallbackGoroutine() {
		t.Fatal("true outside runApp")
	}
	var a appAccount
	var direct, deep, other bool
	var deepen func(int) bool
	deepen = func(n int) bool {
		if n == 0 {
			return onCallbackGoroutine()
		}
		return deepen(n - 1)
	}
	a.run(func() {
		direct = onCallbackGoroutine()
		deep = deepen(500) // beyond the first 64 frames
		done := make(chan bool)
		go func() { done <- onCallbackGoroutine() }()
		other = <-done
	})
	if !direct || !deep || other {
		t.Errorf("direct %v, deep %v, other goroutine %v; want true, true, false", direct, deep, other)
	}
}

// runApp keeps its //go:noinline directive: onCallbackGoroutine compares
// frame entries with runApp's, which an inlined runApp would not have.
func TestRunAppNotInlined(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "app_account.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "runApp" || fn.Doc == nil {
			continue
		}
		for _, c := range fn.Doc.List {
			if c.Text == "//go:noinline" {
				return
			}
		}
	}
	t.Fatal("runApp has no //go:noinline directive")
}

// Close called from a callback bounds the drain behind it by its
// context's deadline when that is earlier than DrainTimeout: a callback
// that blocks behind the caller is then abandoned, and what is still
// queued is discarded, both counted. With a context that has ended
// already, the drain ends at once.
func TestClose_FromTheCallbackDrainBoundedByItsContext(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newGate()
			var client atomic.Pointer[Client]
			var calls atomic.Int64
			var start time.Time
			c, served := obsDial(t, identifyServer(t), 64, DialOptions{RawHook: func(string, []byte) {
				c := client.Load()
				if c == nil {
					return
				}
				switch calls.Add(1) {
				case 1:
					ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
					defer cancel()
					start = time.Now()
					_ = c.Close(ctx)
				case 2:
					g.hold() // behind the caller
				}
			}})
			client.Store(c)
			_, _ = c.Identify(context.Background()) // its hook closes the client
			<-g.entered
			synctest.Wait()
			if st := c.CloseStats(); st.Abandoned != 1 {
				t.Errorf("CloseStats = %+v before the bound, want the caller abandoned", st)
			}
			time.Sleep(100*time.Millisecond - time.Since(start))
			synctest.Wait()
			if st := c.CloseStats(); st.Abandoned != 2 || st.Running != 1 {
				t.Errorf("CloseStats = %+v at the context's deadline, want the blocked callback abandoned too", st)
			}
			close(g.open)
			<-c.obs.done
			_ = waitServe(t, served)
		})
	})
	t.Run("cancelled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var client atomic.Pointer[Client]
			var once atomic.Bool
			took := make(chan time.Duration, 1)
			c, served := obsDial(t, identifyServer(t), 64, DialOptions{RawHook: func(string, []byte) {
				if c := client.Load(); c != nil && once.CompareAndSwap(false, true) {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					start := time.Now()
					_ = c.Close(ctx)
					took <- time.Since(start)
				}
			}})
			client.Store(c)
			_, _ = c.Identify(context.Background())
			if d := <-took; d != 0 {
				t.Errorf("Close from the callback with an ended context took %v", d)
			}
			<-c.obs.done // the drain behind the caller ended
			synctest.Wait()
			if st := c.CloseStats(); st.Running != 0 {
				t.Errorf("CloseStats = %+v, want nothing running", st)
			}
			_ = waitServe(t, served)
		})
	})
}

// goroutineStacks returns the stack of every goroutine, one per element.
func goroutineStacks() []string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Split(string(buf[:n]), "\n\n")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// libraryGoroutines returns the goroutines running code of the client
// other than those whose stack contains one of the except fragments.
func libraryGoroutines(except ...string) []string {
	var out []string
next:
	for _, g := range goroutineStacks() {
		if !strings.Contains(g, "go-mms.(*Client)") {
			continue
		}
		for _, e := range except {
			if strings.Contains(g, e) {
				continue next
			}
		}
		out = append(out, g)
	}
	return out
}

// C11: Close called from a callback that goes on after Close returned
// leaves no goroutine of the library behind besides the callback's own,
// while the drain behind the callback is bounded: a timer ends it at
// DrainTimeout. Before v1.23.0 a library goroutine waited for that bound
// after Close returned.
func TestClose_FromTheCallbackLeavesNoLibraryGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const bound = 2 * time.Second
		g := newGate()
		var client atomic.Pointer[Client]
		var once atomic.Bool
		returned := make(chan struct{})
		c, served := obsDial(t, identifyServer(t), 64, DialOptions{DrainTimeout: bound, RawHook: func(string, []byte) {
			if cl := client.Load(); cl != nil && once.CompareAndSwap(false, true) {
				_ = cl.Close(context.Background())
				close(returned)
				g.hold() // the callback goes on after Close returned
			}
		}})
		client.Store(c)
		_, _ = c.Identify(context.Background())
		<-returned
		<-g.entered
		_ = waitServe(t, served)
		synctest.Wait()
		if lib := libraryGoroutines("(*gate).hold", "go-mms.Test"); len(lib) > 0 {
			t.Errorf("after Close returned from the callback, %d goroutines of the client remain besides the callback's:\n%s", len(lib), lib[0])
		}
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("CloseStats = %+v, want the calling callback abandoned and running", st)
		}
		time.Sleep(bound)
		synctest.Wait()
		close(g.open)
		<-c.obs.done
		if st := c.CloseStats(); st.Running != 0 {
			t.Errorf("CloseStats = %+v after the callback returned, want nothing running", st)
		}
	})
}

// C4: a callback that calls Close through a goroutine it waits for is not
// recognised (runApp is not on the closing goroutine). Close then waits
// for the callback only within DrainTimeout and counts it as abandoned:
// a false negative of the self-recognition is bounded and counted.
func TestClose_FromAGoroutineTheCallbackWaitsForIsBoundedAndCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const bound = 300 * time.Millisecond
		var client atomic.Pointer[Client]
		var once atomic.Bool
		took := make(chan time.Duration, 1)
		c, served := obsDial(t, identifyServer(t), 64, DialOptions{DrainTimeout: bound, RawHook: func(string, []byte) {
			cl := client.Load()
			if cl == nil || !once.CompareAndSwap(false, true) {
				return
			}
			done := make(chan struct{})
			go func() {
				start := time.Now()
				_ = cl.Close(context.Background())
				took <- time.Since(start)
				close(done)
			}()
			<-done // the callback waits for the goroutine that closes
		}})
		client.Store(c)
		_, _ = c.Identify(context.Background())
		if d := <-took; d != bound {
			t.Errorf("Close from a goroutine the callback waits for returned after %v, want the drain bound %v", d, bound)
		}
		if st := c.CloseStats(); st.Abandoned < 1 {
			t.Errorf("CloseStats = %+v: the callback Close waited for is not counted as abandoned", st)
		}
		<-c.obs.done
		synctest.Wait()
		if st := c.CloseStats(); st.Running != 0 {
			t.Errorf("CloseStats after the callback returned = %+v, want none running", st)
		}
		_ = waitServe(t, served)
	})
}

// C4: Close called from a callback 2000 frames deep is recognised: the
// walk of the stack goes on until the stack ends. Close returns at once
// and counts the calling callback as abandoned.
func TestClose_FromADeepCallbackStack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var client atomic.Pointer[Client]
		var once atomic.Bool
		took := make(chan time.Duration, 1)
		var deep func(n int, cl *Client)
		deep = func(n int, cl *Client) {
			if n > 0 {
				deep(n-1, cl)
				return
			}
			start := time.Now()
			_ = cl.Close(context.Background())
			took <- time.Since(start)
		}
		c, served := obsDial(t, identifyServer(t), 64, DialOptions{DrainTimeout: time.Hour, RawHook: func(string, []byte) {
			if cl := client.Load(); cl != nil && once.CompareAndSwap(false, true) {
				deep(2000, cl)
			}
		}})
		client.Store(c)
		_, _ = c.Identify(context.Background())
		if d := <-took; d != 0 {
			t.Errorf("Close from a callback 2000 frames deep returned after %v, want at once", d)
		}
		<-c.obs.done
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 0 {
			t.Errorf("CloseStats = %+v, want the calling callback abandoned once", st)
		}
		_ = waitServe(t, served)
	})
}
