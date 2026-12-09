// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// closeHeldTransport is a Transport whose Close, once armed, does not
// return until release is closed; entered is closed when it is first
// held.
type closeHeldTransport struct {
	Transport
	armed   atomic.Bool
	once    atomic.Bool
	entered chan struct{}
	release chan struct{}
	freed   sync.Once
}

// free lets a held Close return.
func (t *closeHeldTransport) free() { t.freed.Do(func() { close(t.release) }) }

func newCloseHeldTransport(tr Transport) *closeHeldTransport {
	return &closeHeldTransport{Transport: tr, entered: make(chan struct{}), release: make(chan struct{})}
}

func (t *closeHeldTransport) Close() error {
	if t.armed.Load() {
		if t.once.CompareAndSwap(false, true) {
			close(t.entered)
		}
		<-t.release
	}
	return t.Transport.Close()
}

// goroutinesWith returns the stacks of the goroutines, other than the
// caller's, that hold every fragment of with.
func goroutinesWith(with ...string) []string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	var out []string
	for i, g := range strings.Split(string(buf), "\n\n") {
		if i == 0 {
			continue
		}
		ok := true
		for _, f := range with {
			ok = ok && strings.Contains(g, f)
		}
		if ok {
			out = append(out, g)
		}
	}
	return out
}

// TestAbandonedRequestTimeout_HeldTransportCloseBoundedAndCounted: when
// AbandonedRequestTimeout ends the association and the Transport's Close
// does not return, the timer goroutine is not held in it, the association
// has ended (Done closed, Err names the timeout), and the Close is
// abandoned and counted in CloseStats at DrainTimeout, until it returns.
// Before v1.25.0 the timer goroutine called Close inline and cancelled the
// reader only after it: Done stayed open and nothing was counted.
func TestAbandonedRequestTimeout_HeldTransportCloseBoundedAndCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		srv := NewServer(ServerOptions{})
		srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
			g.hold()
			return &ServerIdentity{}, nil
		})
		cl, sv := loopbackPair()
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), sv) }()
		tr := newCloseHeldTransport(cl)
		c, err := NewClient(context.Background(), tr, DialOptions{MMS: MMSOptions{AbandonedRequestTimeout: 30 * time.Second}, DrainTimeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		var opened sync.Once
		defer func() {
			// Also after a failed assertion: nothing stays held.
			tr.free()
			opened.Do(func() { close(g.open) })
			_ = c.Close(context.Background())
			_ = srv.Shutdown(context.Background())
			<-served //nolint:errcheck // only its return is awaited
		}()
		tr.armed.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, _ = c.Identify(ctx)
		cancel()
		<-g.entered

		time.Sleep(31 * time.Second)
		synctest.Wait()
		select {
		case <-tr.entered:
		default:
			t.Fatal("the Transport's Close was not called when AbandonedRequestTimeout ended the association")
		}
		if held := goroutinesWith("closeHeldTransport", "watchAbandoned"); len(held) > 0 {
			t.Errorf("the AbandonedRequestTimeout timer goroutine is held in the Transport's Close:\n%s", held[0])
		}
		select {
		case <-c.Done():
		default:
			t.Fatal("the association ended at AbandonedRequestTimeout but Done is open while the Transport's Close runs")
		}
		if err := c.Err(); !errors.Is(err, ErrInvokeTimeout) || !errors.Is(err, ErrClosed) {
			t.Errorf("Err() = %v, want ErrInvokeTimeout and ErrClosed", err)
		}
		if st := c.CloseStats(); st.Abandoned != 0 || st.Running != 0 {
			t.Errorf("CloseStats before DrainTimeout = %+v, want nothing abandoned yet", st)
		}

		time.Sleep(5 * time.Second)
		synctest.Wait()
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("CloseStats at DrainTimeout = %+v, want the held Close abandoned and running", st)
		}

		tr.free()
		synctest.Wait()
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 0 {
			t.Errorf("CloseStats after the Close returned = %+v, want Abandoned 1, Running 0", st)
		}
	})
}

// TestReaderEnd_HeldTransportCloseDoesNotHoldDone: when the peer ends
// the connection and the Transport's Close does not return, the reader
// still ends (Done closed, Err set) and the Close is abandoned and counted
// at DrainTimeout. Before v1.25.0 the reader called Close inline and Done
// stayed open until it returned.
func TestReaderEnd_HeldTransportCloseDoesNotHoldDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cl, sv := loopbackPair()
		srv := NewServer(ServerOptions{})
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), sv) }()
		tr := newCloseHeldTransport(cl)
		c, err := NewClient(context.Background(), tr, DialOptions{DrainTimeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			tr.free()
			_ = c.Close(context.Background())
			<-served //nolint:errcheck // only its return is awaited
		}()
		tr.armed.Store(true)
		_ = sv.Close() // the peer goes away
		synctest.Wait()
		select {
		case <-tr.entered:
		default:
			t.Fatal("the Transport's Close was not called when the reader ended")
		}
		select {
		case <-c.Done():
		default:
			t.Fatal("the reader ended but Done is open while the Transport's Close runs")
		}
		if err := c.Err(); !errors.Is(err, ErrClosed) {
			t.Errorf("Err() = %v, want ErrClosed", err)
		}
		if held := goroutinesWith("closeHeldTransport", "readerLoop"); len(held) > 0 {
			t.Errorf("the reader is held in the Transport's Close:\n%s", held[0])
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("CloseStats at DrainTimeout = %+v, want the held Close abandoned and running", st)
		}
		tr.free()
		synctest.Wait()
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 0 {
			t.Errorf("CloseStats after the Close returned = %+v, want Abandoned 1, Running 0", st)
		}
	})
}

// TestReaderEnd_HeldTransportCloseLeavesOnlyItsGoroutine: while a
// Transport's Close that the end of the association started does not
// return, the only goroutine of the library left for it is the one that
// runs it: no other waits for it. Before, a second goroutine waited for
// the Close only to stop the DrainTimeout timer.
func TestReaderEnd_HeldTransportCloseLeavesOnlyItsGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cl, sv := loopbackPair()
		srv := NewServer(ServerOptions{})
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), sv) }()
		tr := newCloseHeldTransport(cl)
		c, err := NewClient(context.Background(), tr, DialOptions{DrainTimeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			tr.free()
			_ = c.Close(context.Background())
			<-served //nolint:errcheck // only its return is awaited
		}()
		tr.armed.Store(true)
		_ = sv.Close() // the peer goes away
		synctest.Wait()
		<-tr.entered
		// The goroutine that runs the Close names endTransport when
		// closeConn is inlined; any other one waits beside it.
		for _, g := range goroutinesWith("endTransport") {
			if !strings.Contains(g, "closeHeldTransport") {
				t.Errorf("a goroutine waits for the held Close beside the one that runs it:\n%s", g)
			}
		}
		if n := len(goroutinesWith("closeHeldTransport")); n != 1 {
			t.Errorf("%d goroutines in the held Close, want 1", n)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("CloseStats at DrainTimeout = %+v, want the held Close abandoned and running", st)
		}
	})
}

// TestCloseOverdue: at the bound of endTransport a Close that has returned
// is not counted, one that has not is.
func TestCloseOverdue(t *testing.T) {
	c := unitClient(newMockTransport())
	returned := make(chan struct{})
	close(returned)
	c.closeOverdue(returned)
	if c.shutdown.transportClose.Load() {
		t.Error("a Close that returned was counted as abandoned")
	}
	c.closeOverdue(make(chan struct{}))
	if !c.shutdown.transportClose.Load() {
		t.Error("a Close that had not returned was not counted")
	}
}

// TestAbortAfterConclude_EndedContextClosesTransport: when the context of
// the abort after a refused Conclude ends, the transport is closed.
func TestAbortAfterConclude_EndedContextClosesTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mt := newMockTransport()
		c := unitClient(mt)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c.abortAfterConclude(ctx)
		synctest.Wait() // the AfterFunc and the Close it starts have run
		mt.mu.Lock()
		defer mt.mu.Unlock()
		if !mt.closed {
			t.Error("transport not closed after the abort's context ended")
		}
	})
}
