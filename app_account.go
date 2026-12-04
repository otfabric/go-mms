// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"log/slog"
	"sync/atomic"
)

// appAccount accounts the application code that one library goroutine
// runs: the client's reader or its report delivery goroutine. Only that
// goroutine calls enter and leave, and its callbacks do not nest.
//
// Close and Abort take a mark when they start. An operation that was
// already running then may be the one that called them, directly or
// through a goroutine it waits for, so they never wait for it: when it is
// still running at their join, it is abandoned. It stays accounted (the
// abandoned bit) until it returns; the library has already invalidated
// what it could change (the association is closed). An operation that
// starts after the mark, such as the Closed observation, is waited for
// within the caller's context, and abandoned past it. No goroutine
// identity is involved.
//
// The state is one word: the number of operations entered, shifted left
// by two, then the abandoned bit and the running bit.
type appAccount struct {
	state     atomic.Uint64
	abandoned atomic.Uint64 // operations abandoned so far, returned or not
	started   *waker        // fired when an operation starts; may be nil
}

const (
	appRunning   uint64 = 1 << 0
	appAbandoned uint64 = 1 << 1
	appSeqShift         = 2
)

// enter records that the goroutine starts running application code.
func (a *appAccount) enter() {
	seq := a.state.Load() >> appSeqShift
	a.state.Store((seq+1)<<appSeqShift | appRunning)
	a.started.fire()
}

// leave records that the application code returned or ended. An
// abandoned operation's account is released here.
func (a *appAccount) leave() {
	seq := a.state.Load() >> appSeqShift
	a.state.Store(seq << appSeqShift)
}

// mark returns the operation running now, or 0 when none runs.
func (a *appAccount) mark() uint64 {
	s := a.state.Load()
	if s&appRunning == 0 {
		return 0
	}
	return s &^ appAbandoned
}

// abandon reports whether the operation of mark m is still running, and
// then marks it abandoned. A zero mark abandons nothing.
func (a *appAccount) abandon(m uint64) bool {
	if m == 0 {
		return false
	}
	for {
		s := a.state.Load()
		if s&^appAbandoned != m {
			return false // returned, or another operation runs
		}
		if s&appAbandoned != 0 {
			return true
		}
		if a.state.CompareAndSwap(s, s|appAbandoned) {
			a.abandoned.Add(1)
			return true
		}
	}
}

// holdsAbandoned reports whether an abandoned operation is still running.
func (a *appAccount) holdsAbandoned() bool {
	return a.state.Load()&appAbandoned != 0
}

// run calls fn as application code of the accounted goroutine.
func (a *appAccount) run(fn func()) {
	a.enter()
	defer a.leave()
	fn()
}

// waker lets one waiter learn that application code started. Close and
// Abort are its only waiters, and only one of them gets past the closed
// flag, so one waiter at a time.
type waker struct {
	ch atomic.Pointer[chan struct{}]
}

// arm returns a channel that fire closes.
func (w *waker) arm() <-chan struct{} {
	ch := make(chan struct{})
	w.ch.Store(&ch)
	return ch
}

func (w *waker) fire() {
	if w == nil || w.ch.Load() == nil {
		return
	}
	if p := w.ch.Swap(nil); p != nil {
		close(*p)
	}
}

// logAccount counts the calls into the application's slog.Handler that
// are in flight, on any goroutine of the client.
type logAccount struct {
	inflight atomic.Int64
	started  *waker
}

func (a *logAccount) enter() {
	a.inflight.Add(1)
	a.started.fire()
}

func (a *logAccount) leave() { a.inflight.Add(-1) }

// accountedHandler calls the application's slog.Handler with the call
// counted in a logAccount, so that Close and Abort can tell a reader that
// is logging (application code) from one that is ending.
type accountedHandler struct {
	h slog.Handler
	a *logAccount
}

func (x accountedHandler) Enabled(ctx context.Context, level slog.Level) bool {
	x.a.enter()
	defer x.a.leave()
	return x.h.Enabled(ctx, level)
}

func (x accountedHandler) Handle(ctx context.Context, r slog.Record) error {
	x.a.enter()
	defer x.a.leave()
	return x.h.Handle(ctx, r)
}

func (x accountedHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	x.a.enter()
	defer x.a.leave()
	return accountedHandler{h: x.h.WithAttrs(attrs), a: x.a}
}

func (x accountedHandler) WithGroup(name string) slog.Handler {
	x.a.enter()
	defer x.a.leave()
	return accountedHandler{h: x.h.WithGroup(name), a: x.a}
}
