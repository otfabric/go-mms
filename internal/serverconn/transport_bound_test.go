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
		testHookBound = func(w *watchedCall) {
			p.free()
			<-w.done
		}
		defer func() { testHookBound = nil }()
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
		if err := c.sendBounded(ctx, []byte{1}); !errors.Is(err, context.Canceled) {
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
// transport Close does not return is abandoned at 2*idleAbortTimeout and
// counted until it returns; receive returns ErrIdle. Before v1.25.0
// receive waited for the Close without a bound.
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
		if d := time.Since(start); d != time.Second+2*idleAbortTimeout {
			t.Errorf("receive returned after %v, want IdleTimeout and twice the abort's bound", d)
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
		testHookBound = func(w *watchedCall) {
			p.free()
			<-w.done
		}
		defer func() { testHookBound = nil }()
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
