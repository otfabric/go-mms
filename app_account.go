// SPDX-License-Identifier: MIT

package mms

import "sync/atomic"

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
// abandons the one still running past them (Close called from that
// operation returns at the bound). An abandoned operation stays
// accounted (the abandoned bit) until it returns; the library has already
// invalidated what it could change (the association is closed). No
// goroutine identity is involved.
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
func (a *appAccount) run(fn func()) {
	a.enter()
	defer a.leave()
	fn()
}
