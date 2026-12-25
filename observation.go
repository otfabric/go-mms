// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// ObservationQueueOptions configures [DialOptions.ObservationQueue].
//
// The client never calls observational application code on its reader
// goroutine or on the goroutine of a request, [Client.Close] or
// [Client.Abort]: the [DialOptions.RawHook] in both directions, the
// [ReportDropObserver], the ConnectionClosed observation of
// [Metrics.ObserveConnection] and the handler of [DialOptions.Logger] for
// the records of the reader, of Close and Abort and of the client's
// timers are each put, in order, in one bounded queue that one delivery
// goroutine of the client drains, and the caller goes on at once. The
// client has the queue and its goroutine when a RawHook, Metrics or
// Logger is set. Before v1.18.0 the zero value called them
// synchronously, on the reader: a call that blocked held every response
// of the association, the Conclude-Response included, and [Client.Done].
//   - The queue holds Length observations (zero or a negative value
//     means 1024; no value turns it off) and at most max(4 MiB, Length ×
//     4 KiB) of RawHook payload copies. One that arrives while it is full
//     is dropped and counted in [ObservationStats.Dropped], which can be
//     read while a callback blocks. A full queue never drops the
//     ConnectionClosed observation, which has a place of its own; Close
//     and Abort may discard it (below).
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
//     is closed, possibly after Close or Abort returned, on a goroutine of
//     its own that starts when the association ends: a callback that
//     blocks does not hold it back, and no observation takes its place. It
//     waits for the observations queued before it at most 1s (half of
//     [DialOptions.DrainTimeout] when that is less), and not at all once
//     Abort stopped waiting for a running callback; within that wait it is
//     the last observation of the association, which only the records of
//     Close and Abort may follow. Past it, it is delivered while the
//     others go on, so a [Metrics] method may then run at the same time as
//     a RawHook or a log handler. Before v1.27.0 it always waited, however
//     long a callback blocked. The send-side RawHook observation of a PDU whose
//     write started before the reader ended is delivered before it, also
//     when the writer queues it after the reader ended; the RawHook
//     observations of the release that Close makes after the Conclude,
//     once the reader stopped reading (the RLRQ and its RLRE), are
//     delivered before it too.
//   - A callback that panics is recovered (a panicking log handler is
//     counted as dropped); one that calls runtime.Goexit ends only the
//     delivery goroutine, which the client restarts, and is counted in
//     [ObservationStats.Exited]. The record of that recovery is queued
//     like any other: the goroutine that ends calls no handler.
//   - The callbacks may call any method of the client, Close and Abort
//     included.
//
// Close and Abort: Close waits for the delivery goroutine to deliver what
// is queued (the ConnectionClosed observation and its own record
// included) and end, within its context and at most
// [DialOptions.DrainTimeout] (5s by default), whichever ends first. Abort
// discards at once the optional observations (everything but the
// ConnectionClosed observation and its own record) and waits for the rest
// within the same bound. Close waits within its bound for a callback that
// is running, also one that was running when it was called; Abort does
// not wait for that one, since it may be the caller. When either
// stops waiting, what is still queued, and what is queued later, is
// discarded at once, its payload released, counted in
// [ObservationStats.Dropped] and [CloseStats.DiscardedObservations]; a
// callback still running is abandoned and accounted in [CloseStats] until
// it returns, and the delivery goroutine ends when it does.
//
// The InformationReportHandler, and the deprecated
// InformationReportInterceptor, run on the report delivery goroutine (see
// [ReportQueueOptions]); reports correlated with a response go to a
// [ReportWatch] without application code.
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
	// the queue was full or after the association ended; discarded by
	// Close or Abort (also counted in [CloseStats.DiscardedObservations]);
	// and log records whose handler panicked.
	Dropped uint64
	// DroppedConnectionClosed is the number of ConnectionClosed
	// observations not delivered (zero or one), also counted in Dropped:
	// Close or Abort stopped waiting before it was, or gave up the reader
	// that makes it. Since v1.27.0.
	DroppedConnectionClosed uint64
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
		st.DroppedConnectionClosed = q.droppedClosed.Load()
		st.Exited = q.exited.Load()
	}
	return st
}

// FlushObservations is a completion barrier: it waits until every
// observation queued before the call has been delivered or dropped, or
// until ctx ends, and then returns ctx's error. It does not make delivery
// lossless: an observation dropped by a full queue, or discarded by
// [Client.Close] or [Client.Abort], counts as done (see
// [ObservationStats.Dropped]). Without an observation queue (no RawHook,
// Metrics or Logger) it returns nil at once. Use it where an observation
// must be seen before the program goes on, for example to attribute the
// RawHook observations of a request to it: call it after the request
// returned.
//
// It does not deliver anything itself, and it takes no place in the
// queue: a call whose ctx ends leaves nothing behind. Called from an
// observation callback, or from a goroutine such a callback waits for, it
// waits for that callback and so returns only when ctx ends: give it a
// context with a deadline there.
func (c *Client) FlushObservations(ctx context.Context) error {
	q := c.obs
	if q == nil {
		return nil
	}
	w, ended := q.flush()
	if ended {
		// Once the queue has ended, everything is done when its goroutines
		// end.
		return waitCtx(ctx, q.done)
	}
	if w == nil {
		return nil
	}
	if err := waitCtx(ctx, w.ch); err != nil {
		q.unflush(w)
		return err
	}
	return nil
}

// waitCtx waits until done is closed or ctx ends, and returns ctx's error
// in the second case.
func waitCtx(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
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
	// writers counts the places reserved by writers (a write that started
	// while the reader ran, Close's release, the record of Close or
	// Abort), not yet filled.
	writers int
	// closed is the reader's last observation, the ConnectionClosed one,
	// until deliverClosed takes it: it has a goroutine and an account of
	// its own, so that a callback that blocks the delivery goroutine does
	// not hold it. closedWait bounds how long it waits for the queue, for
	// the order of the two. closedOff is set by halt. closedDone is closed
	// when it was delivered or dropped, or there is none.
	closed        func()
	closedWait    time.Duration
	closedOff     bool
	closedApp     appAccount
	closedDone    chan struct{}
	closedStarted bool // deliverClosed runs, or ran
	closedSettled bool
	droppedClosed atomic.Uint64
	// expectClosed is set when the client has a Metrics: the reader ends
	// with a ConnectionClosed observation. closedLost is set when its loss
	// was counted already, with the reader that Close or Abort gave up.
	// releasing, when not nil, is closed when Close's release has ended.
	expectClosed bool
	closedLost   bool
	releasing    chan struct{}
	// halted is closed when the queue is given up (halt, haltOrdinary).
	halted     chan struct{}
	haltedOnce sync.Once
	// optionalOff is set by Abort: the observations queued and those still
	// to come are discarded, except the ConnectionClosed observation and
	// Abort's own record. stop is set when Close or Abort stops waiting
	// for the queue (halt): everything still queued or to come is
	// discarded.
	optionalOff bool
	stop        atomic.Bool
	// own is set while Close or Abort holds the place of their log
	// records (holdOwn): the queue does not end before they are queued.
	own bool
	// ended is set when the delivery goroutine has decided to end.
	ended bool
	wake  chan struct{}
	// logger is the reader's logger (it queues its records, or discards
	// them without a Logger), for a callback that calls runtime.Goexit.
	logger *slog.Logger

	// FlushObservations: queued counts the observations put in items,
	// settled those taken out and delivered or dropped; inHand is set
	// while the delivery goroutine runs one. A flush waits until settled
	// reaches the queued count of its call; waiters are in that order.
	queued  uint64
	settled uint64
	inHand  bool
	inLog   bool // the observation in hand is a log record
	waiters []*flushWaiter

	delivered atomic.Uint64
	dropped   atomic.Uint64
	discarded atomic.Uint64 // the part of dropped that Close or Abort discarded
	exited    atomic.Uint64

	app     appAccount
	drained chan struct{} // closed when the delivery goroutine ends
	parts   int           // of done, not yet over: the delivery goroutine and closed; guarded by mu
	done    chan struct{} // closed when drained and closedDone are
	// bound is the timer of drainBehind, stopped when the queue ends.
	bound *time.Timer
}

// obsItem is one queued observation: fn, which owns size octets of
// payload copy. log marks a log record, required marks an observation
// that Abort does not discard (Close's and Abort's own record).
type obsItem struct {
	fn       func()
	size     int
	log      bool
	required bool
}

// flushWaiter is one FlushObservations waiting for settled to reach
// target; ch is closed then.
type flushWaiter struct {
	target uint64
	ch     chan struct{}
}

func newObsQueue(limit int) *obsQueue {
	return &obsQueue{
		limit: limit, budget: queueByteBudget(limit), wake: make(chan struct{}, 1), logger: slog.New(discardHandler{}),
		closedWait: closedOrderWait, closedDone: make(chan struct{}), halted: make(chan struct{}),
		drained: make(chan struct{}), parts: 2, done: make(chan struct{}),
	}
}

// closedOrderWait is the longest that the ConnectionClosed observation
// waits for the observations queued before it.
const closedOrderWait = time.Second

// endPartLocked records that the delivery goroutine ended, or that the
// ConnectionClosed observation is settled; with both, the queue is done.
func (q *obsQueue) endPartLocked() {
	if q.parts--; q.parts > 0 {
		return
	}
	if q.bound != nil {
		q.bound.Stop()
	}
	close(q.done)
}

// settleClosedLocked records that the ConnectionClosed observation was
// delivered or dropped, or that there is none, once.
func (q *obsQueue) settleClosedLocked() {
	if q.closedSettled {
		return
	}
	q.closedSettled = true
	close(q.closedDone)
	q.endPartLocked()
}

// fitsLocked reports whether an observation of size octets fits.
func (q *obsQueue) fitsLocked(size int) bool {
	return len(q.items) < q.limit && (q.bytes == 0 || q.bytes+size <= q.budget)
}

// appendLocked queues it.
func (q *obsQueue) appendLocked(it obsItem) {
	q.items = append(q.items, it)
	q.bytes += it.size
	q.queued++
}

// refusedLocked reports whether an optional observation is discarded now
// because Close or Abort discards them.
func (q *obsQueue) refusedLocked() bool {
	return q.stop.Load() || q.optionalOff
}

// put queues fn, which owns size octets of payload; it reports false,
// counted, when the queue is full, the reader's last observation was
// queued, or Close or Abort discards observations.
func (q *obsQueue) put(fn func(), size int) bool {
	return q.putItem(obsItem{fn: fn, size: size})
}

func (q *obsQueue) putItem(it obsItem) bool {
	q.mu.Lock()
	refused := q.refusedLocked()
	if q.final || refused || !q.fitsLocked(it.size) {
		q.mu.Unlock()
		q.dropped.Add(1)
		if refused {
			q.discarded.Add(1)
		}
		return false
	}
	q.appendLocked(it)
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
	refused := q.refusedLocked()
	if refused || !q.fitsLocked(size) {
		q.mu.Unlock()
		q.dropped.Add(1)
		if refused {
			q.discarded.Add(1)
		}
		return
	}
	q.appendLocked(obsItem{fn: fn, size: size})
	q.mu.Unlock()
	q.signal()
}

// flush returns a waiter that is released when everything queued now is
// settled; nil when it already is. ended reports that the queue has ended
// (q.done then tells when everything is done). A waiter is not an
// observation: it takes no place in the queue and is never counted.
func (q *obsQueue) flush() (w *flushWaiter, ended bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.final {
		return nil, true
	}
	if q.settled >= q.queued {
		return nil, false
	}
	w = &flushWaiter{target: q.queued, ch: make(chan struct{})}
	q.waiters = append(q.waiters, w)
	return w, false
}

// unflush removes the waiter of a FlushObservations whose ctx ended.
func (q *obsQueue) unflush(w *flushWaiter) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, x := range q.waiters {
		if x == w {
			q.waiters = slices.Delete(q.waiters, i, i+1)
			return
		}
	}
}

// settleLocked counts n observations as done and releases the waiters
// whose target is reached.
func (q *obsQueue) settleLocked(n uint64) {
	q.settled += n
	i := 0
	for i < len(q.waiters) && q.waiters[i].target <= q.settled {
		close(q.waiters[i].ch)
		i++
	}
	if i > 0 {
		q.waiters = slices.Delete(q.waiters, 0, i)
	}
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

// holdOwn takes the place of the log records of Close or Abort, which
// putOwn queues and releaseOwn gives back. Unlike reserve it succeeds
// after the reader has ended, as long as the delivery goroutine has not
// decided to end.
func (q *obsQueue) holdOwn() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ended {
		return false
	}
	q.writers++
	q.own = true
	return true
}

// putOwn queues a log record of Close or Abort in the place they hold;
// Abort does not discard it. Without the place, once Close or Abort
// stopped waiting, or in a full queue, it is dropped and counted.
func (q *obsQueue) putOwn(it obsItem) {
	q.mu.Lock()
	refused := q.stop.Load()
	if !q.own || refused || !q.fitsLocked(it.size) {
		q.mu.Unlock()
		q.dropped.Add(1)
		if refused {
			q.discarded.Add(1)
		}
		return
	}
	it.required = true
	q.appendLocked(it)
	q.mu.Unlock()
	q.signal()
}

// releaseOwn gives back the place taken by holdOwn.
func (q *obsQueue) releaseOwn() {
	q.mu.Lock()
	if q.own {
		q.own = false
		q.writers--
	}
	q.mu.Unlock()
	q.signal()
}

// beginRelease and endRelease mark the release that Close makes in a place
// taken by reserve: the ConnectionClosed observation waits for its end, so
// that however long the peer takes, closedWait bounds only the callbacks.
func (q *obsQueue) beginRelease() {
	q.mu.Lock()
	q.releasing = make(chan struct{})
	q.mu.Unlock()
}

func (q *obsQueue) endRelease() {
	q.mu.Lock()
	close(q.releasing)
	q.releasing = nil
	q.mu.Unlock()
}

// fill queues fn, which owns size octets of payload, in a place taken by
// reserve, or gives the place up when fn is nil. A full queue drops fn,
// counted.
func (q *obsQueue) fill(fn func(), size int) {
	q.fillItem(obsItem{fn: fn, size: size})
}

func (q *obsQueue) fillItem(it obsItem) {
	q.mu.Lock()
	q.writers--
	refused := it.fn != nil && (q.stop.Load() || (q.optionalOff && !it.required))
	full := it.fn != nil && !refused && !q.fitsLocked(it.size)
	if it.fn != nil && !refused && !full {
		q.appendLocked(it)
	}
	q.mu.Unlock()
	if refused || full {
		q.dropped.Add(1)
	}
	if refused {
		q.discarded.Add(1)
	}
	q.signal()
}

// finish ends the queue: the delivery goroutine ends once what is queued
// is delivered and every reserved place is filled. fn (nil for none) is
// the reader's last observation, the ConnectionClosed one, which
// deliverClosed delivers. After a first call (Close ended the queue of a
// reader it abandoned), or once Close or Abort gave it up, fn is dropped,
// counted.
func (q *obsQueue) finish(fn func()) {
	q.mu.Lock()
	late := q.final || q.closedOff
	q.final = true
	switch {
	case !late && fn != nil:
		q.closed, q.closedStarted = fn, true
		go q.deliverClosed()
	case !q.closedStarted:
		q.settleClosedLocked()
	}
	lost := !q.closedLost && (late && fn != nil || !late && fn == nil && q.expectClosed)
	q.closedLost = q.closedLost || lost
	q.mu.Unlock()
	if lost {
		q.countClosedDropped()
	}
	q.signal()
}

func (q *obsQueue) countClosedDropped() {
	q.dropped.Add(1)
	q.discarded.Add(1)
	q.droppedClosed.Add(1)
}

// deliverClosed delivers the ConnectionClosed observation on a goroutine
// of its own: when what was queued before it was delivered, or was given
// up, and at most closedWait after the association ended, the release
// that Close makes included.
func (q *obsQueue) deliverClosed() {
	returned := false
	defer func() {
		if !returned {
			q.exited.Add(1)
			q.logger.Error("mms: an observation callback called runtime.Goexit; observations go on", "error", errCallbackExited)
		}
		q.mu.Lock()
		q.settleClosedLocked()
		q.mu.Unlock()
	}()
	q.mu.Lock()
	releasing := q.releasing
	q.mu.Unlock()
	if releasing != nil {
		select {
		case <-releasing:
		case <-q.halted:
		}
	}
	t := time.NewTimer(q.closedWait)
	defer t.Stop()
	select {
	case <-q.drained:
	case <-q.halted:
	case <-t.C:
	}
	q.mu.Lock()
	fn := q.closed
	q.closed = nil
	q.mu.Unlock()
	if fn != nil {
		q.closedApp.run(fn)
		q.delivered.Add(1)
	}
	returned = true
}

// discardOptional is Abort's: the observations queued now, and those
// queued later, are discarded and counted, except the ConnectionClosed
// observation and Abort's own record. The payload copies are released at
// once.
func (q *obsQueue) discardOptional() {
	q.mu.Lock()
	q.optionalOff = true
	n := q.dropQueuedLocked(func(it obsItem) bool { return !it.required })
	q.mu.Unlock()
	q.countDiscarded(n)
}

// boundBy records the timer that ends the queue at its bound
// (drainBehind), to be stopped when the queue ends first.
func (q *obsQueue) boundBy(t *time.Timer) {
	q.mu.Lock()
	q.bound = t
	q.mu.Unlock()
}

// closedGrace is how long after the bound of Close or Abort the
// ConnectionClosed observation, held until then by the order after a
// callback that does not return, may take to be delivered.
const closedGrace = 100 * time.Millisecond

// giveUp ends the queue at the bound of Close or Abort: what is queued is
// discarded and the callback running now abandoned, both counted. The
// ConnectionClosed observation waits for the others no longer and is
// delivered now: when it was not running yet, giveUp waits closedGrace for
// it, and then it is abandoned, counted. Whether it was running is read
// before haltOrdinary, which starts it.
func (q *obsQueue) giveUp() {
	running := q.closedApp.mark() != 0
	q.haltOrdinary()
	q.mu.Lock()
	pending := q.closedStarted && !q.closedSettled
	q.mu.Unlock()
	if pending && !running {
		t := time.NewTimer(closedGrace)
		select {
		case <-q.closedDone:
		case <-t.C:
		}
		t.Stop()
	}
	q.halt()
	q.abandonRunning()
}

// stopAtBound ends a queue that has not ended at its bound (giveUp).
func (q *obsQueue) stopAtBound() {
	select {
	case <-q.done:
		return
	default:
	}
	q.giveUp()
}

// abandonRunning abandons the callbacks running now, if any, counted.
func (q *obsQueue) abandonRunning() {
	q.app.abandon(q.app.mark())
	q.closedApp.abandon(q.closedApp.mark())
}

// halt is called when Close or Abort stops waiting for the queue: every
// observation queued now, the ConnectionClosed observation included, and
// every one queued later is discarded and counted, at once and without
// waiting for a callback in hand to return. It returns the number
// discarded now.
func (q *obsQueue) halt() int {
	q.mu.Lock()
	q.closedOff = true
	closed := q.closed != nil
	q.closed = nil
	q.mu.Unlock()
	n := q.haltOrdinary()
	if closed {
		q.countClosedDropped()
		n++
	}
	return n
}

// haltOrdinary is halt for every observation but the ConnectionClosed one,
// which is delivered now, on its own goroutine.
func (q *obsQueue) haltOrdinary() int {
	q.mu.Lock()
	q.stop.Store(true)
	n := q.dropQueuedLocked(func(obsItem) bool { return true })
	q.mu.Unlock()
	q.countDiscarded(n)
	q.haltedOnce.Do(func() { close(q.halted) })
	q.signal()
	return n
}

// dropQueuedLocked removes the queued observations for which drop reports
// true, releases their payload, settles them and returns their number.
func (q *obsQueue) dropQueuedLocked(drop func(obsItem) bool) int {
	kept := q.items[:0]
	n := 0
	for _, it := range q.items {
		if drop(it) {
			q.bytes -= it.size
			n++
			continue
		}
		kept = append(kept, it)
	}
	clear(q.items[len(kept):])
	q.items = kept
	if len(q.items) == 0 {
		q.items = nil // release the backing array and what it held
	}
	q.settleLocked(uint64(n))
	return n
}

func (q *obsQueue) countDiscarded(n int) {
	if n > 0 {
		q.dropped.Add(uint64(n))
		q.discarded.Add(uint64(n))
	}
}

func (q *obsQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// next settles the observation in hand, if any, and returns the next one;
// false when the queue has ended, is empty and has no reserved place left.
// Settling here also settles an observation whose callback called
// runtime.Goexit: the restarted goroutine finds it still in hand.
func (q *obsQueue) next() (obsItem, bool) {
	for {
		q.mu.Lock()
		if q.inHand {
			q.inHand, q.inLog = false, false
			q.settleLocked(1)
		}
		if len(q.items) > 0 {
			it := q.items[0]
			q.items[0] = obsItem{}
			q.items = q.items[1:]
			q.bytes -= it.size
			q.inHand, q.inLog = true, it.log
			q.mu.Unlock()
			return it, true
		}
		if q.final && q.writers == 0 {
			q.ended = true
			// Nothing is queued any more: a FlushObservations waiting now
			// waits for nothing.
			q.settleLocked(q.queued - q.settled)
			q.mu.Unlock()
			return obsItem{}, false
		}
		q.mu.Unlock()
		<-q.wake
	}
}

// deliver is the delivery goroutine. A callback that calls runtime.Goexit
// ends it; it is then counted and restarted. The restart calls no
// application code: the record of the Goexit goes through the queue
// (q.logger), and is delivered in order by the new goroutine; a log
// handler that itself calls runtime.Goexit is only counted.
func (q *obsQueue) deliver() {
	returned := false
	defer func() {
		if returned {
			q.mu.Lock()
			close(q.drained)
			q.endPartLocked()
			q.mu.Unlock()
			return
		}
		q.exited.Add(1)
		q.mu.Lock()
		logged := q.inLog
		q.mu.Unlock()
		if !logged {
			q.logger.Error("mms: an observation callback called runtime.Goexit; observations go on", "error", errCallbackExited)
		}
		go q.deliver()
	}()
	for {
		it, ok := q.next()
		if !ok {
			returned = true
			return
		}
		q.mu.Lock()
		drop := q.stop.Load()
		q.mu.Unlock()
		if drop {
			// Close or Abort stopped waiting while this one was taken out.
			q.countDiscarded(1)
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
	own   bool // the records of Close and Abort (putOwn)
}

func (x queuedHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= x.level
}

func (x queuedHandler) Handle(_ context.Context, r slog.Record) error {
	it := obsItem{fn: x.deliverFn(r.Clone()), log: true}
	if x.own {
		x.q.putOwn(it)
		return nil
	}
	x.q.putItem(it)
	return nil
}

// deliverFn returns the observation that hands r to the application's
// handler.
func (x queuedHandler) deliverFn(r slog.Record) func() {
	h, q := x.h, x.q
	return func() {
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
	}
}

// WithAttrs and WithGroup are called only when the client builds its
// loggers in Dial, on the dialling goroutine.
func (x queuedHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return queuedHandler{h: x.h.WithAttrs(attrs), q: x.q, level: x.level, own: x.own}
}

func (x queuedHandler) WithGroup(name string) slog.Handler {
	return queuedHandler{h: x.h.WithGroup(name), q: x.q, level: x.level, own: x.own}
}

// rlog returns the logger of the reader.
func (c *Client) rlog() *slog.Logger {
	if c.rlogger != nil {
		return c.rlogger
	}
	return c.logger
}
