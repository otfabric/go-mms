// SPDX-License-Identifier: MIT

// Package lane runs application code (log handlers, event functions) on
// a goroutine of its own, so that a goroutine that other work waits for,
// or that holds a place shared with other peers, never calls it.
//
// A Lane is a bounded FIFO of functions with one goroutine that runs
// while functions are queued and ends when the lane is empty. A full lane
// drops the function, counted; a function that panics is dropped,
// counted; one that calls runtime.Goexit ends the goroutine, which is
// restarted, counted.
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
	running bool
	dropped atomic.Uint64
}

// Put queues f and reports whether it did. It never calls application
// code and never blocks: when Length functions are queued, f is dropped
// and counted.
func (l *Lane) Put(f func()) bool {
	l.mu.Lock()
	if len(l.items) >= Length {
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
// lane, panicked, or ended by runtime.Goexit.
func (l *Lane) Dropped() uint64 { return l.dropped.Load() }

func (l *Lane) drain() {
	returned := false
	defer func() {
		if returned {
			return
		}
		// The function called runtime.Goexit: it is lost, counted.
		l.dropped.Add(1)
		go l.drain()
	}()
	for {
		l.mu.Lock()
		if len(l.items) == 0 {
			l.running = false
			l.mu.Unlock()
			returned = true
			return
		}
		f := l.items[0]
		l.items[0] = nil
		l.items = l.items[1:]
		l.mu.Unlock()
		l.run(f)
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
