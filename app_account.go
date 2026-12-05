// SPDX-License-Identifier: MIT

package mms

import (
	"reflect"
	"runtime"
	"sync/atomic"
)

// appAccount accounts the application code that one library goroutine
// runs: the client's report delivery goroutine or its observation
// delivery goroutine. Only that goroutine calls enter and leave, and its
// callbacks do not nest.
//
// Abort takes a mark when it starts. An operation that was already
// running then may be the one that called it, directly or through a
// goroutine it waits for, so Abort never waits for it: when it is still
// running at the join, it is abandoned. Close takes no mark: it waits for
// every operation within the caller's context and the drain bound, and
// abandons the one still running past them. Close called from an
// operation (onCallbackGoroutine) does not wait for the delivery
// goroutines at all: the operation running then is abandoned, and the
// queue's own delivery goroutine drains it behind the operation within
// the same bounds, which a timer enforces. An abandoned operation stays
// accounted (the abandoned bit) until it returns; the library has already
// invalidated what it could change (the association is closed). No
// goroutine identity is involved: onCallbackGoroutine looks for the
// frame of runApp on the caller's stack.
//
// The state is one word: the number of operations entered, shifted left
// by two, then the abandoned bit and the running bit.
type appAccount struct {
	state     atomic.Uint64
	abandoned atomic.Uint64 // operations abandoned so far, returned or not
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
func (a *appAccount) run(fn func()) { runApp(a, fn) }

// runApp is the one frame through which the delivery goroutines of every
// client call application code: onCallbackGoroutine finds it on the
// stack, so it is never inlined.
//
//go:noinline
func runApp(a *appAccount, fn func()) {
	a.enter()
	defer a.leave()
	fn()
}

// runAppEntry is the entry address of runApp.
var runAppEntry = reflect.ValueOf(runApp).Pointer()

// onCallbackGoroutine reports whether the calling goroutine is running
// application code that a delivery goroutine called (of this client or
// another one): whether the frame of runApp is on its stack. It walks the
// whole stack. It may report a false negative (a stack it cannot read),
// never a false positive for a goroutine that runApp did not call; a
// false negative makes Close wait for its own caller, which its bounds
// end.
func onCallbackGoroutine() bool {
	pcs := make([]uintptr, 64)
	for {
		n := runtime.Callers(1, pcs)
		if n < len(pcs) {
			pcs = pcs[:n]
			break
		}
		pcs = make([]uintptr, 2*len(pcs))
	}
	frames := runtime.CallersFrames(pcs)
	for {
		f, more := frames.Next()
		if f.Entry == runAppEntry {
			return true
		}
		if !more {
			return false
		}
	}
}
