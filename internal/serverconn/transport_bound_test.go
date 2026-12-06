// SPDX-License-Identifier: MIT

package serverconn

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

// heldPeer is a transport whose Send (holdSend) or Close (holdClose)
// ignores its context and Close until release is closed. Receive returns
// when its context ends or the transport is closed.
type heldPeer struct {
	holdSend, holdClose bool
	release             chan struct{}
	freed               sync.Once
	closed              chan struct{}
	closeOnce           sync.Once
	sendEntered         chan struct{}
	sendOnce            sync.Once
	sendErr             error
	exitSend            bool
}

func newHeldPeer() *heldPeer {
	return &heldPeer{release: make(chan struct{}), closed: make(chan struct{}), sendEntered: make(chan struct{})}
}

func (p *heldPeer) free() { p.freed.Do(func() { close(p.release) }) }

func (p *heldPeer) Send(context.Context, []byte) error {
	p.sendOnce.Do(func() { close(p.sendEntered) })
	if p.exitSend {
		runtime.Goexit()
	}
	if p.holdSend {
		<-p.release
	}
	return p.sendErr
}

func (p *heldPeer) Receive(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.closed:
		return nil, errors.New("transport closed")
	}
}

func (p *heldPeer) Close() error {
	if p.holdClose {
		<-p.release
	}
	p.closeOnce.Do(func() { close(p.closed) })
	return nil
}

func (p *heldPeer) isClosed() bool {
	select {
	case <-p.closed:
		return true
	default:
		return false
	}
}

// abandonCount is an MMSOptions.Abandon that counts.
type abandonCount struct{ total, running atomic.Int64 }

func (a *abandonCount) abandon() func() {
	a.total.Add(1)
	a.running.Add(1)
	return func() { a.running.Add(-1) }
}

func boundConn(p Transport, a *abandonCount, opts MMSOptions) *Conn {
	opts.Abandon = a.abandon
	return New(p, discardLogger(), nopHandler, opts)
}

// TestWrite_SendIgnoringCancellationAbandonedAtBound: a write whose Send
// ignores its context and Close returns at the write timeout with an
// error matching ErrSendAbandoned and DeadlineExceeded; the Send is
// counted until it returns, the transport is closed, and the send lock
// stays with the abandoned Send, so a later write fails within its own
// bound. Before v1.25.0 the write waited for the Send without a bound.
func TestWrite_SendIgnoringCancellationAbandonedAtBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHeldPeer()
		p.holdSend = true
		defer p.free()
		var a abandonCount
		c := boundConn(p, &a, MMSOptions{WriteTimeout: time.Second})
		start := time.Now()
		err := c.write(context.Background(), []byte{1})
		if !errors.Is(err, ErrSendAbandoned) || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("write = %v, want ErrSendAbandoned and DeadlineExceeded", err)
		}
		if d := time.Since(start); d != time.Second {
			t.Errorf("write returned after %v, want the write timeout (1s)", d)
		}
		if !p.isClosed() {
			t.Error("transport not closed after the abandoned Send")
		}
		if a.total.Load() != 1 || a.running.Load() != 1 {
			t.Errorf("abandoned %d, running %d; want 1, 1", a.total.Load(), a.running.Load())
		}
		if err := c.write(context.Background(), []byte{2}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a later write = %v, want its own bound", err)
		}
		p.free()
		synctest.Wait()
		if a.total.Load() != 1 || a.running.Load() != 0 {
			t.Errorf("after the Send returned: abandoned %d, running %d; want 1, 0", a.total.Load(), a.running.Load())
		}
	})
}

// TestWrite_SendReturningAtTheBoundNotAbandoned: a Send that returns as
// the bound passes, before it is abandoned, is not counted and its
// result stands.
func TestWrite_SendReturningAtTheBoundNotAbandoned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHeldPeer()
		p.holdSend = true
		var a abandonCount
		c := boundConn(p, &a, MMSOptions{WriteTimeout: time.Second})
		hook := func(w *watchedCall) {
			p.free()
			<-w.done
		}
		testHookBound.Store(&hook)
		defer testHookBound.Store(nil)
		if err := c.write(context.Background(), []byte{1}); err != nil {
			t.Errorf("write = %v, want the Send's nil", err)
		}
		if a.total.Load() != 0 {
			t.Errorf("abandoned %d, want 0", a.total.Load())
		}
	})
}

// TestWrite_ExpiredBoundWritesNothing: a write whose bound has passed
// before its Send starts does not call Send.
func TestWrite_ExpiredBoundWritesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHeldPeer()
		var a abandonCount
		c := boundConn(p, &a, MMSOptions{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c.sendSem <- struct{}{} // as acquire does
		if err := c.sendBounded(ctx, 0, []byte{1}); !errors.Is(err, context.Canceled) {
			t.Errorf("sendBounded = %v, want Canceled", err)
		}
		select {
		case <-p.sendEntered:
			t.Error("Send called after the bound passed")
		default:
		}
		select {
		case c.sendSem <- struct{}{}:
		default:
			t.Error("the send lock was not given back")
		}
	})
}

// TestWrite_SendGoexitEndsTheCaller: a Send that calls runtime.Goexit
// ends the goroutine that wrote, as when it ran there.
func TestWrite_SendGoexitEndsTheCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHeldPeer()
		p.exitSend = true
		c := boundConn(p, &abandonCount{}, MMSOptions{})
		returned := make(chan bool, 1)
		go func() {
			ok := false
			defer func() { returned <- ok }()
			_ = c.write(context.Background(), []byte{1})
			ok = true
		}()
		if <-returned {
			t.Error("write returned after its Send called runtime.Goexit")
		}
	})
}

// TestReceive_IdleAbortSendIgnoringCancellation: with IdleTimeout, an
// ABRT whose Send ignores its context and Close is abandoned at
// idleAbortTimeout and counted; the transport is closed and receive
// returns ErrIdle. Before v1.25.0 receive waited for that Send without a
// bound.
func TestReceive_IdleAbortSendIgnoringCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHeldPeer()
		p.holdSend = true
		defer p.free()
		var a abandonCount
		c := boundConn(p, &a, MMSOptions{IdleTimeout: time.Second})
		start := time.Now()
		_, err := c.receive(context.Background())
		if !errors.Is(err, ErrIdle) {
			t.Errorf("receive = %v, want ErrIdle", err)
		}
		if d := time.Since(start); d != time.Second+idleAbortTimeout {
			t.Errorf("receive returned after %v, want IdleTimeout and the ABRT's bound", d)
		}
		if !p.isClosed() || a.total.Load() != 1 || a.running.Load() != 1 {
			t.Errorf("closed %v, abandoned %d, running %d; want true, 1, 1", p.isClosed(), a.total.Load(), a.running.Load())
		}
		p.free()
		synctest.Wait()
		if a.running.Load() != 0 {
			t.Errorf("running %d after the Send returned, want 0", a.running.Load())
		}
	})
}

// TestReceive_IdleAbortCloseIgnoringCancellation: an idle abort whose
// transport Close does not return is abandoned idleAbortTimeout after it
// started (the ABRT went out at once) and counted until it returns;
// receive returns ErrIdle. Before v1.25.0 receive waited for the Close
// without a bound; in v1.25.0 it waited 2*idleAbortTimeout for the ABRT
// and the Close together.
func TestReceive_IdleAbortCloseIgnoringCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHeldPeer()
		p.holdClose = true
		defer p.free()
		var a abandonCount
		c := boundConn(p, &a, MMSOptions{IdleTimeout: time.Second})
		start := time.Now()
		_, err := c.receive(context.Background())
		if !errors.Is(err, ErrIdle) {
			t.Errorf("receive = %v, want ErrIdle", err)
		}
		if d := time.Since(start); d != time.Second+idleAbortTimeout {
			t.Errorf("receive returned after %v, want IdleTimeout and the Close's bound", d)
		}
		if a.total.Load() != 1 || a.running.Load() != 1 {
			t.Errorf("abandoned %d, running %d; want 1, 1", a.total.Load(), a.running.Load())
		}
		p.free()
		synctest.Wait()
		if a.running.Load() != 0 {
			t.Errorf("running %d after the Close returned, want 0", a.running.Load())
		}
	})
}

// TestReceive_IdleAbortEndingAtTheBoundNotAbandoned: an idle abort that
// ends as its bound passes, before it is abandoned, is not counted.
func TestReceive_IdleAbortEndingAtTheBoundNotAbandoned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHeldPeer()
		p.holdClose = true
		var a abandonCount
		c := boundConn(p, &a, MMSOptions{IdleTimeout: time.Second})
		hook := func(w *watchedCall) {
			p.free()
			<-w.done
		}
		testHookBound.Store(&hook)
		defer testHookBound.Store(nil)
		if _, err := c.receive(context.Background()); !errors.Is(err, ErrIdle) {
			t.Errorf("receive = %v, want ErrIdle", err)
		}
		if a.total.Load() != 0 {
			t.Errorf("abandoned %d, want 0", a.total.Load())
		}
	})
}

// TestReceive_AbandonedWithoutAccount: without MMSOptions.Abandon an
// abandoned call is still let go.
func TestReceive_AbandonedWithoutAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHeldPeer()
		p.holdSend = true
		defer p.free()
		c := New(p, discardLogger(), nopHandler, MMSOptions{WriteTimeout: time.Second})
		if err := c.write(context.Background(), []byte{1}); !errors.Is(err, ErrSendAbandoned) {
			t.Errorf("write = %v, want ErrSendAbandoned", err)
		}
		p.free()
		synctest.Wait()
	})
}

// TestSendUnconfirmed_SendIgnoringCancellationAbandoned: an unsolicited
// send whose Send ignores its context and Close returns at the caller's
// deadline, and the Send is abandoned at the write's bound, counted until
// it returns. Before v1.25.0 its goroutine stayed without a count.
func TestSendUnconfirmed_SendIgnoringCancellationAbandoned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHeldPeer()
		p.holdSend = true
		defer p.free()
		var a abandonCount
		c := boundConn(p, &a, MMSOptions{WriteTimeout: 2 * time.Second})
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := c.SendUnconfirmed(ctx, []byte{0xa0, 0x00}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("SendUnconfirmed = %v, want DeadlineExceeded", err)
		}
		synctest.Wait()
		if a.total.Load() != 1 || a.running.Load() != 1 || !p.isClosed() {
			t.Errorf("abandoned %d, running %d, closed %v; want 1, 1, true", a.total.Load(), a.running.Load(), p.isClosed())
		}
		p.free()
		synctest.Wait()
		if a.running.Load() != 0 {
			t.Errorf("running %d after the Send returned, want 0", a.running.Load())
		}
	})
}

// deadlineSendPeer is a transport whose Send returns, with its context's
// error, 5ms after its context ended: it honours its deadline, as a
// write with that deadline on a connection does.
type deadlineSendPeer struct{ *heldPeer }

func (p *deadlineSendPeer) Send(ctx context.Context, _ []byte) error {
	<-ctx.Done()
	time.Sleep(5 * time.Millisecond)
	return ctx.Err()
}

// TestWrite_SendHonouringItsDeadlineNotAbandoned: a Send that returns
// shortly after its own deadline is not counted as abandoned: its
// deadline is sendLead before the write's bound. The write fails with
// the Send's error and closes the transport. Before, the Send's deadline
// was the bound itself, and such a Send was counted.
func TestWrite_SendHonouringItsDeadlineNotAbandoned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &deadlineSendPeer{heldPeer: newHeldPeer()}
		var a abandonCount
		c := boundConn(p, &a, MMSOptions{WriteTimeout: time.Second})
		start := time.Now()
		err := c.write(context.Background(), []byte{1})
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrSendAbandoned) {
			t.Errorf("write = %v, want the Send's DeadlineExceeded, not abandoned", err)
		}
		if d := time.Since(start); d != time.Second-sendLead+5*time.Millisecond {
			t.Errorf("write returned after %v, want sendLead before its bound and the Send's 5ms", d)
		}
		if a.total.Load() != 0 {
			t.Errorf("abandoned %d, want 0", a.total.Load())
		}
		if !p.isClosed() {
			t.Error("transport not closed after the failed write")
		}
	})
}

// TestCloseWithin_HeldCloseAbandonedAtTheWaitsBound: a Close that does
// not return is abandoned when the wait for it ends, counted once also
// when it is waited for again and at its own bound, until it returns.
func TestCloseWithin_HeldCloseAbandonedAtTheWaitsBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHeldPeer()
		p.holdClose = true
		defer p.free()
		var a abandonCount
		c := boundConn(p, &a, MMSOptions{})
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := c.CloseWithin(ctx)
		if !errors.Is(err, ErrCloseNotReturned) || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("CloseWithin = %v, want ErrCloseNotReturned and DeadlineExceeded", err)
		}
		if d := time.Since(start); d != 300*time.Millisecond {
			t.Errorf("CloseWithin returned after %v, want its context's 300ms", d)
		}
		if a.total.Load() != 1 || a.running.Load() != 1 {
			t.Errorf("abandoned %d, running %d; want 1, 1", a.total.Load(), a.running.Load())
		}
		if err := c.Close(); !errors.Is(err, ErrCloseNotReturned) {
			t.Errorf("Close again = %v, want ErrCloseNotReturned at once", err)
		}
		if d := time.Since(start); d != 300*time.Millisecond {
			t.Errorf("Close again returned after %v, want at once", d)
		}
		time.Sleep(closeTimeout)
		synctest.Wait()
		if a.total.Load() != 1 {
			t.Errorf("abandoned %d after the Close's own bound, want 1", a.total.Load())
		}
		p.free()
		synctest.Wait()
		if a.running.Load() != 0 {
			t.Errorf("running %d after the Close returned, want 0", a.running.Load())
		}
	})
}

// TestCloseWithin_EndedContextLeavesTheCountToTheBound: with its context
// ended before the wait, CloseWithin returns at once without counting a
// Close that has just started; one that has not returned closeTimeout
// after it started is counted then, with nobody waiting.
func TestCloseWithin_EndedContextLeavesTheCountToTheBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newHeldPeer()
		p.holdClose = true
		defer p.free()
		var a abandonCount
		c := boundConn(p, &a, MMSOptions{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := c.CloseWithin(ctx); !errors.Is(err, ErrCloseNotReturned) || !errors.Is(err, context.Canceled) {
			t.Errorf("CloseWithin = %v, want ErrCloseNotReturned and Canceled", err)
		}
		synctest.Wait()
		if a.total.Load() != 0 {
			t.Errorf("abandoned %d before the Close's bound, want 0", a.total.Load())
		}
		time.Sleep(closeTimeout)
		synctest.Wait()
		if a.total.Load() != 1 || a.running.Load() != 1 {
			t.Errorf("abandoned %d, running %d at the Close's bound; want 1, 1", a.total.Load(), a.running.Load())
		}
		p.free()
		synctest.Wait()
		if a.running.Load() != 0 {
			t.Errorf("running %d after the Close returned, want 0", a.running.Load())
		}
	})
}

// closeResultPeer is a transport whose Close returns err, or calls
// runtime.Goexit when exit is set.
type closeResultPeer struct {
	*heldPeer
	err   error
	exit  bool
	calls atomic.Int64
}

func (p *closeResultPeer) Close() error {
	p.calls.Add(1)
	if p.exit {
		runtime.Goexit()
	}
	return p.err
}

// TestCloseWithin_OnceWithItsResult: the transport is closed once; every
// wait returns the Close's error, and a Close that calls runtime.Goexit
// ends only its own goroutine. Nothing is written once the Close started.
func TestCloseWithin_OnceWithItsResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		closeErr := errors.New("close failed")
		p := &closeResultPeer{heldPeer: newHeldPeer(), err: closeErr}
		var a abandonCount
		c := boundConn(p, &a, MMSOptions{})
		c.StartClose()
		for range 2 {
			if err := c.CloseWithin(context.Background()); !errors.Is(err, closeErr) {
				t.Errorf("CloseWithin = %v, want the Close's error", err)
			}
		}
		if n := p.calls.Load(); n != 1 {
			t.Errorf("Close called %d times, want 1", n)
		}
		if err := c.write(context.Background(), []byte{1}); !errors.Is(err, ErrClosing) {
			t.Errorf("write after the Close started = %v, want ErrClosing", err)
		}
		select {
		case <-p.sendEntered:
			t.Error("Send called after the Close started")
		default:
		}

		ex := &closeResultPeer{heldPeer: newHeldPeer(), exit: true}
		c = boundConn(ex, &a, MMSOptions{})
		if err := c.Close(); err == nil || errors.Is(err, ErrCloseNotReturned) {
			t.Errorf("Close with runtime.Goexit = %v, want its own error", err)
		}
		if a.total.Load() != 0 {
			t.Errorf("abandoned %d, want 0", a.total.Load())
		}
	})
}

// TestWriteContext: a write's context ends sendLead before its bound, or
// halfway when less time is left; the bound is the earliest of the write
// timeout, the caller's deadline and the deadline given.
func TestWriteContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(newHeldPeer(), discardLogger(), nopHandler, MMSOptions{WriteTimeout: time.Second})
		short, cancelShort := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancelShort()
		now := time.Now()
		for _, tc := range []struct {
			name     string
			ctx      context.Context
			deadline time.Time
			bound    time.Duration
		}{
			{"write timeout", context.Background(), time.Time{}, time.Second},
			{"caller's deadline", short, time.Time{}, 30 * time.Millisecond},
			{"deadline given", context.Background(), now.Add(500 * time.Millisecond), 500 * time.Millisecond},
		} {
			wctx, cancel, lead := c.writeContext(tc.ctx, tc.deadline)
			if want := min(sendLead, tc.bound/2); lead != want {
				t.Errorf("%s: lead %v, want %v", tc.name, lead, want)
			}
			if dl, _ := wctx.Deadline(); !dl.Equal(now.Add(tc.bound - lead)) {
				t.Errorf("%s: deadline %v, want %v", tc.name, dl, now.Add(tc.bound-lead))
			}
			cancel()
		}
		expired, cancelExpired := context.WithDeadline(context.Background(), now.Add(-time.Second))
		defer cancelExpired()
		if _, cancel, lead := c.writeContext(expired, time.Time{}); lead != 0 {
			t.Errorf("past bound: lead %v, want 0", lead)
		} else {
			cancel()
		}
	})
}
