// SPDX-License-Identifier: MIT

// Package lane runs application code (log handlers, event functions) on
// a goroutine of its own, so that a goroutine that other work waits for,
// or that holds a place shared with other peers, never calls it.
//
// A Lane is a bounded FIFO of functions with one goroutine that runs
// while functions are queued and ends when the lane is empty. A full lane
// drops the function, counted; a function that panics is dropped,
// counted; one that calls runtime.Goexit ends the goroutine, which is
// restarted, counted. Stop ends a lane: it waits for what is queued
// within its context, then discards what is still queued, counted, and
// abandons a function still running, counted until it returns.
package lane

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
)

// Length is the number of functions a Lane holds.
const Length = 256

// Lane is a bounded queue of application calls with its own goroutine.
// The zero value is ready to use.
type Lane struct {
	mu      sync.Mutex
	items   []func()
	running bool // the lane's goroutine runs
	inCall  bool // it runs a function now
	stopped bool // Stop was called: nothing is queued any more
	// abandonedCall is set while the function running now is one that
	// Stop stopped waiting for.
	abandonedCall bool
	idle          chan struct{} // closed when the goroutine ends; nil when nobody waits

	dropped   atomic.Uint64
	abandoned atomic.Uint64
	held      atomic.Int64
}

// Put queues f and reports whether it did. It never calls application
// code and never blocks: when Length functions are queued, or after
// Stop, f is dropped and counted.
func (l *Lane) Put(f func()) bool {
	l.mu.Lock()
	if l.stopped || len(l.items) >= Length {
		l.mu.Unlock()
		l.dropped.Add(1)
		return false
	}
	l.items = append(l.items, f)
	start := !l.running
	l.running = true
	l.mu.Unlock()
	if start {
		go l.drain()
	}
	return true
}

// Flush returns a channel closed once every function queued before it
// has run (or been dropped). For tests and diagnostics: it queues a
// marker, which a full lane drops, closing the channel at once.
func (l *Lane) Flush() <-chan struct{} {
	done := make(chan struct{})
	if !l.Put(func() { close(done) }) {
		close(done)
	}
	return done
}

// Dropped returns the number of functions dropped: queued on a full
// lane or after Stop, still queued when Stop stopped waiting, panicked,
// or ended by runtime.Goexit.
func (l *Lane) Dropped() uint64 { return l.dropped.Load() }

// Abandoned returns the number of functions that Stop stopped waiting for
// while they ran. It only grows.
func (l *Lane) Abandoned() uint64 { return l.abandoned.Load() }

// Running returns the number of abandoned functions that still run now
// (zero or one); it goes down when the function returns.
func (l *Lane) Running() int { return int(l.held.Load()) }

// Stop ends the lane: a function queued later is dropped, counted. Stop
// waits, within ctx, until the functions queued have run. When ctx ends
// first, it discards those still queued, counted in Dropped, abandons the
// function running now, counted in Abandoned and Running until it
// returns, and reports both. It never calls application code and never
// waits past ctx. Stop may be called more than once.
func (l *Lane) Stop(ctx context.Context) (discarded int, abandoned bool) {
	l.mu.Lock()
	l.stopped = true
	if !l.running {
		l.mu.Unlock()
		return 0, false
	}
	if l.idle == nil {
		l.idle = make(chan struct{})
	}
	idle := l.idle
	l.mu.Unlock()
	select {
	case <-idle:
		return 0, false
	case <-ctx.Done():
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	discarded = len(l.items)
	clear(l.items)
	l.items = nil
	l.dropped.Add(uint64(discarded))
	if l.inCall && !l.abandonedCall {
		l.abandonedCall = true
		l.abandoned.Add(1)
		l.held.Add(1)
		abandoned = true
	}
	return discarded, abandoned
}

func (l *Lane) drain() {
	returned := false
	defer func() {
		if returned {
			return
		}
		// The function called runtime.Goexit: it is lost, counted.
		l.dropped.Add(1)
		l.mu.Lock()
		l.endCallLocked()
		l.mu.Unlock()
		go l.drain()
	}()
	for {
		l.mu.Lock()
		l.endCallLocked()
		if len(l.items) == 0 {
			l.running = false
			if l.idle != nil {
				close(l.idle)
				l.idle = nil
			}
			l.mu.Unlock()
			returned = true
			return
		}
		f := l.items[0]
		l.items[0] = nil
		l.items = l.items[1:]
		l.inCall = true
		l.mu.Unlock()
		l.run(f)
	}
}

// endCallLocked records that the function running, if any, has returned.
func (l *Lane) endCallLocked() {
	l.inCall = false
	if l.abandonedCall {
		l.abandonedCall = false
		l.held.Add(-1)
	}
}

func (l *Lane) run(f func()) {
	defer func() {
		if recover() != nil {
			l.dropped.Add(1)
		}
	}()
	f()
}

// Handler is a slog.Handler that queues its records in a Lane for the
// application's handler. Enabled, WithAttrs and WithGroup do not call the
// application's handler: the lane's goroutine applies the attributes and
// groups and asks Enabled before Handle.
type Handler struct {
	h    slog.Handler // the application's
	lane *Lane
	ops  []op // WithAttrs and WithGroup, in order
}

// op is one WithAttrs (group == "") or WithGroup.
type op struct {
	attrs []slog.Attr
	group string
}

// NewHandler returns a Handler queueing records for h in l.
func NewHandler(h slog.Handler, l *Lane) Handler { return Handler{h: h, lane: l} }

// Enabled reports true: the application's handler is asked on the lane.
func (x Handler) Enabled(context.Context, slog.Level) bool { return true }

// Handle queues a copy of r.
func (x Handler) Handle(_ context.Context, r slog.Record) error {
	r = r.Clone()
	h, ops := x.h, x.ops
	x.lane.Put(func() {
		for _, o := range ops {
			if o.group != "" {
				h = h.WithGroup(o.group)
			} else {
				h = h.WithAttrs(o.attrs)
			}
		}
		ctx := context.Background()
		if h.Enabled(ctx, r.Level) {
			_ = h.Handle(ctx, r)
		}
	})
	return nil
}

// WithAttrs returns a Handler that adds attrs on the lane.
func (x Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return x
	}
	return x.with(op{attrs: append([]slog.Attr(nil), attrs...)})
}

// WithGroup returns a Handler that opens the group on the lane.
func (x Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return x
	}
	return x.with(op{group: name})
}

func (x Handler) with(o op) Handler {
	ops := make([]op, len(x.ops), len(x.ops)+1)
	copy(ops, x.ops)
	x.ops = append(ops, o)
	return x
}
