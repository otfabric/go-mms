// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
)

// ObservationQueueOptions configures [DialOptions.ObservationQueue].
//
// The client never calls observational application code on its reader
// goroutine or on the goroutine of a request, [Client.Close] or
// [Client.Abort]: the [DialOptions.RawHook] in both directions, the
// [ReportDropObserver], the ConnectionClosed observation of
// [Metrics.ObserveConnection] and the handler of [DialOptions.Logger] for
// the records the reader logs are each put, in order, in one bounded
// queue that one delivery goroutine of the client drains, and the caller
// goes on at once. The client has the queue and its goroutine when a
// RawHook, Metrics or Logger is set. Before v1.18.0 the zero value called
// them synchronously, on the reader: a call that blocked held every
// response of the association, the Conclude-Response included, and
// [Client.Done].
//   - The queue holds Length observations (zero or a negative value
//     means 1024; no value turns it off) and at most max(4 MiB, Length ×
//     4 KiB) of RawHook payload copies. One that arrives while it is full
//     is dropped and counted in [ObservationStats.Dropped], which can be
//     read while a callback blocks. The ConnectionClosed observation is
//     never dropped: it has a place of its own.
//   - Observations are delivered one at a time, in the order they were
//     queued: calls never overlap. Both directions of the RawHook share
//     the queue: a PDU is queued after its write or as soon as it was
//     read, so a response may be delivered before the request it answers
//     when the two cross.
//   - The RawHook receives a copy of each payload that it owns. A log
//     record keeps the values it was given; an error or other value with
//     methods is formatted when the record is delivered.
//   - The reader logs a record only at LogLevel or above, decided by the
//     client without calling the handler's Enabled; the delivery goroutine
//     then calls Enabled and Handle.
//   - The ConnectionClosed observation is delivered after [Client.Done]
//     is closed, possibly after Close or Abort returned. It is the last
//     one: the send-side RawHook observation of a PDU whose write started
//     before the reader ended is delivered before it, also when the
//     writer queues it after the reader ended; the RawHook observations of
//     the release that Close makes after the Conclude, once the reader
//     stopped reading (the RLRQ and its RLRE), are dropped and counted in
//     [ObservationStats.Dropped].
//   - A callback that panics is recovered (a panicking log handler is
//     counted as dropped); one that calls runtime.Goexit ends only the
//     delivery goroutine, which the client restarts, and is counted in
//     [ObservationStats.Exited].
//   - The callbacks may call any method of the client, Close and Abort
//     included. Close and Abort wait, within their context, for the
//     delivery goroutine to deliver what is queued (the ConnectionClosed
//     observation included) and end. They do not wait for a callback
//     that was running when they were called, since it may be the caller,
//     nor past their context: the callback in hand is then abandoned,
//     accounted until it returns, and the delivery goroutine drops what is
//     still queued (counted in Dropped, the ConnectionClosed observation
//     included) and ends when the callback returns.
//
// The InformationReportInterceptor runs on the reader: it is not an
// observation (see [Client.SetInformationReportInterceptor]). The
// InformationReportHandler runs on the report delivery goroutine (see
// [ReportQueueOptions]).
type ObservationQueueOptions struct {
	// Length is the number of observations the queue holds. Zero or a
	// negative value means 1024.
	Length int

	// LogLevel is the lowest level of the records that the reader logs
	// through the queue; it applies only with a [DialOptions.Logger]. The
	// zero value is slog.LevelInfo: set slog.LevelDebug to receive the
	// reader's Debug records.
	LogLevel slog.Level
}

// ObservationStats counts the observations of [DialOptions.ObservationQueue]
// and the anomalies the reader met. See [Client.ObservationStats].
type ObservationStats struct {
	// Delivered is the number of observations the delivery goroutine
	// delivered.
	Delivered uint64
	// Dropped is the number of observations not delivered: queued while
	// the queue was full, after the association ended, or still queued
	// when Close or Abort stopped waiting; and log records whose handler
	// panicked.
	Dropped uint64
	// Exited is the number of observation callbacks that called
	// runtime.Goexit.
	Exited uint64
	// Anomalies is the number of PDUs the reader received that it could
	// not use: a PDU of an unexpected kind, a response to an unknown
	// invoke ID, a malformed or undecodable PDU, and an InformationReport
	// it could not deliver. It counts with or without a queue.
	Anomalies uint64
}

// ObservationStats returns the counts of the observation queue and of the
// reader's anomalies. Without an observation queue (no RawHook, Metrics or
// Logger) only Anomalies counts.
func (c *Client) ObservationStats() ObservationStats {
	st := ObservationStats{Anomalies: c.anomalies.Load()}
	if q := c.obs; q != nil {
		st.Delivered = q.delivered.Load()
		st.Dropped = q.dropped.Load()
		st.Exited = q.exited.Load()
	}
	return st
}

// FlushObservations waits until every observation queued before the
// call has been delivered or dropped, or until ctx ends, and then returns
// ctx's error. Without an observation queue (no RawHook, Metrics or
// Logger) it returns nil at once. Use it where an observation must be
// seen before the program goes on, for example to attribute the RawHook
// observations of a request to it: call it after the request returned.
//
// It does not deliver anything itself. Called from an observation
// callback, or from a goroutine such a callback waits for, it waits for
// that callback and so returns only when ctx ends: give it a context
// with a deadline there.
func (c *Client) FlushObservations(ctx context.Context) error {
	q := c.obs
	if q == nil {
		return nil
	}
	// The delivery goroutine closes the marker when it reaches it; once
	// the queue has ended, everything is delivered when it ends.
	marker := q.flush()
	if marker == nil {
		marker = q.done
	}
	select {
	case <-marker:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// obsQueue is the observation queue of DialOptions.ObservationQueue.
// Producers (the reader, the writers, Close and Abort) put closures that
// own their data; one delivery goroutine runs them in order. mu guards
// only the queue itself: no application code runs while it is held.
type obsQueue struct {
	mu     sync.Mutex
	items  []obsItem
	limit  int
	budget int // octets of RawHook payload copies queued at most
	bytes  int
	final  bool // the reader ended: nothing more is queued but reserved places
	// writers counts the places reserved by writers before a write
	// started while the reader ran, not yet filled. closed is the
	// reader's last observation, delivered when the queue is empty and
	// writers is zero.
	writers int
	closed  func()
	wake    chan struct{}
	logger  *slog.Logger // for a callback that panics or exits

	stop      atomic.Bool // drop the rest: Close or Abort stopped waiting
	delivered atomic.Uint64
	dropped   atomic.Uint64
	exited    atomic.Uint64

	app  appAccount
	done chan struct{} // closed when the delivery goroutine ends
}

// obsItem is one queued observation: fn, which owns size octets of
// payload copy, or a marker of FlushObservations, closed when the
// delivery goroutine reaches it.
type obsItem struct {
	fn     func()
	size   int
	marker chan struct{}
}

func newObsQueue(limit int, logger *slog.Logger) *obsQueue {
	return &obsQueue{limit: limit, budget: queueByteBudget(limit), wake: make(chan struct{}, 1), logger: logger, done: make(chan struct{})}
}

// fitsLocked reports whether an observation of size octets fits.
func (q *obsQueue) fitsLocked(size int) bool {
	return len(q.items) < q.limit && (q.bytes == 0 || q.bytes+size <= q.budget)
}

// put queues fn, which owns size octets of payload; it reports false,
// counted, when the queue is full or the reader's last observation was
// queued.
func (q *obsQueue) put(fn func(), size int) bool {
	q.mu.Lock()
	if q.final || !q.fitsLocked(size) {
		q.mu.Unlock()
		q.dropped.Add(1)
		return false
	}
	q.items = append(q.items, obsItem{fn: fn, size: size})
	q.bytes += size
	q.mu.Unlock()
	q.signal()
	return true
}

// putHeld queues fn, which owns size octets of payload, for a producer
// that holds a place taken by reserve (Close's release): also after the
// reader's last observation, and before it. A full queue drops fn,
// counted.
func (q *obsQueue) putHeld(fn func(), size int) {
	q.mu.Lock()
	if !q.fitsLocked(size) {
		q.mu.Unlock()
		q.dropped.Add(1)
		return
	}
	q.items = append(q.items, obsItem{fn: fn, size: size})
	q.bytes += size
	q.mu.Unlock()
	q.signal()
}

// flush puts a marker behind what is queued now and returns a channel
// that is closed when the delivery goroutine reaches it, or nil when the
// queue has ended (q.done then tells when everything was delivered).
// A marker is not an observation: it is never dropped or counted.
func (q *obsQueue) flush() chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.final {
		return nil
	}
	m := make(chan struct{})
	q.items = append(q.items, obsItem{marker: m})
	q.signal()
	return m
}

// reserve takes a place for the send-side observation of a PDU whose
// write starts now; fill gives it. It reports false, taking nothing, when
// the reader has ended.
func (q *obsQueue) reserve() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.final {
		return false
	}
	q.writers++
	return true
}

// fill queues fn, which owns size octets of payload, in a place taken by
// reserve, or gives the place up when fn is nil. A full queue drops fn,
// counted.
func (q *obsQueue) fill(fn func(), size int) {
	q.mu.Lock()
	q.writers--
	full := fn != nil && !q.fitsLocked(size)
	if fn != nil && !full {
		q.items = append(q.items, obsItem{fn: fn, size: size})
		q.bytes += size
	}
	q.mu.Unlock()
	if full {
		q.dropped.Add(1)
	}
	q.signal()
}

// finish keeps the reader's last observation, fn (nil for none), in a
// place of its own and ends the queue: the delivery goroutine delivers fn
// and ends once what is queued is delivered and every reserved place is
// filled.
func (q *obsQueue) finish(fn func()) {
	q.mu.Lock()
	q.closed = fn
	q.final = true
	q.mu.Unlock()
	q.signal()
}

func (q *obsQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// next returns the next observation; false when the queue has ended, is
// empty and has no reserved place left.
func (q *obsQueue) next() (obsItem, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			it := q.items[0]
			q.items[0] = obsItem{}
			q.items = q.items[1:]
			q.bytes -= it.size
			q.mu.Unlock()
			return it, true
		}
		if q.final && q.writers == 0 {
			fn := q.closed
			q.closed = nil
			q.mu.Unlock()
			return obsItem{fn: fn}, fn != nil
		}
		q.mu.Unlock()
		<-q.wake
	}
}

// deliver is the delivery goroutine. A callback that calls runtime.Goexit
// ends it; it is then counted and restarted.
func (q *obsQueue) deliver() {
	returned := false
	defer func() {
		if returned {
			close(q.done)
			return
		}
		q.exited.Add(1)
		go q.deliver()
		q.logger.Error("mms: an observation callback called runtime.Goexit; observations go on", "error", errCallbackExited)
	}()
	for {
		it, ok := q.next()
		if !ok {
			returned = true
			return
		}
		if it.marker != nil {
			close(it.marker)
			continue
		}
		if q.stop.Load() {
			q.dropped.Add(1)
			continue
		}
		q.app.run(it.fn)
		q.delivered.Add(1)
	}
}

// queuedHandler is the slog.Handler of the reader with an observation
// queue: it filters by level without calling the application's handler
// and queues each record, which the delivery goroutine hands to the
// application's handler.
type queuedHandler struct {
	h     slog.Handler // the application's, with the client's attributes
	q     *obsQueue
	level slog.Level
}

func (x queuedHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= x.level
}

func (x queuedHandler) Handle(_ context.Context, r slog.Record) error {
	r = r.Clone()
	h, q := x.h, x.q
	q.put(func() {
		defer func() {
			// A handler that panics is not logged through itself.
			if recover() != nil {
				q.dropped.Add(1)
			}
		}()
		ctx := context.Background()
		if h.Enabled(ctx, r.Level) {
			_ = h.Handle(ctx, r)
		}
	}, 0)
	return nil
}

// WithAttrs and WithGroup are called only when the client builds its
// loggers in Dial, on the dialling goroutine.
func (x queuedHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return queuedHandler{h: x.h.WithAttrs(attrs), q: x.q, level: x.level}
}

func (x queuedHandler) WithGroup(name string) slog.Handler {
	return queuedHandler{h: x.h.WithGroup(name), q: x.q, level: x.level}
}

// rlog returns the logger of the reader.
func (c *Client) rlog() *slog.Logger {
	if c.rlogger != nil {
		return c.rlogger
	}
	return c.logger
}
