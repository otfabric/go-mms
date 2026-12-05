// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
)

// logLaneLength is the number of records a logLane holds.
const logLaneLength = 256

// logLane hands log records to the application's slog.Handler on a
// goroutine of its own, so that a goroutine that other work waits for
// (the accept loop of ListenAndServe, Shutdown, the join of
// ListenAndServe) never calls the handler. The goroutine runs while
// records are queued and ends when the lane is empty. A full lane drops
// the record, counted; a handler that panics drops its record, counted;
// one that calls runtime.Goexit ends the goroutine, which is restarted.
type logLane struct {
	mu      sync.Mutex
	items   []laneRecord
	running bool
	dropped atomic.Uint64
}

// laneRecord is a record and the application handler (with its
// attributes) it goes to.
type laneRecord struct {
	h slog.Handler
	r slog.Record
}

func (l *logLane) put(h slog.Handler, r slog.Record) {
	l.mu.Lock()
	if len(l.items) >= logLaneLength {
		l.mu.Unlock()
		l.dropped.Add(1)
		return
	}
	l.items = append(l.items, laneRecord{h: h, r: r.Clone()})
	start := !l.running
	l.running = true
	l.mu.Unlock()
	if start {
		go l.drain()
	}
}

func (l *logLane) drain() {
	returned := false
	defer func() {
		if returned {
			return
		}
		// The handler called runtime.Goexit: its record is lost, counted.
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
		it := l.items[0]
		l.items[0] = laneRecord{}
		l.items = l.items[1:]
		l.mu.Unlock()
		l.deliver(it)
	}
}

func (l *logLane) deliver(it laneRecord) {
	defer func() {
		if recover() != nil {
			l.dropped.Add(1)
		}
	}()
	ctx := context.Background()
	if it.h.Enabled(ctx, it.r.Level) {
		_ = it.h.Handle(ctx, it.r)
	}
}

// laneHandler is the slog.Handler that queues its records in a logLane.
// Enabled is answered without the application's handler, which the
// lane's goroutine asks.
type laneHandler struct {
	h    slog.Handler // the application's, with its attributes
	lane *logLane
}

func (x laneHandler) Enabled(context.Context, slog.Level) bool { return true }

func (x laneHandler) Handle(_ context.Context, r slog.Record) error {
	x.lane.put(x.h, r)
	return nil
}

// WithAttrs and WithGroup call the application's handler: they are used
// only where the server builds its loggers, in NewServer.
func (x laneHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return laneHandler{h: x.h.WithAttrs(attrs), lane: x.lane}
}

func (x laneHandler) WithGroup(name string) slog.Handler {
	return laneHandler{h: x.h.WithGroup(name), lane: x.lane}
}
