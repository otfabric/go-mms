// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Defaults of [ReportQueueOptions] and [ObservationQueueOptions].
//
// The report queue holds 1024 reports by default: one burst of a buffered
// report control block that a client resynchronises after a reconnect
// fits while the handler does not run at all. A go-iec61850 server keeps
// 1000 entries per buffered RCB by default (NewMemoryReportBuffer), and
// libiec61850 65536 octets (CONFIG_REPORTING_DEFAULT_REPORT_BUFFER_SIZE,
// config/stack_config.h:140), which are fewer than 1000 entries of the
// smallest report. Several RCBs resynchronised at once, or a handler that
// is slower than the server for long enough, still fill it: see
// [ReportQueueOptions] for what happens then. LIMITS.md has the sizing.
const (
	defaultReportQueueLength      = 1024
	defaultObservationQueueLength = 1024
	defaultReportWaitTimeout      = time.Second
	// minQueueBytes and queueBytesPerEntry make the octet budget of a
	// queue: max(minQueueBytes, Length*queueBytesPerEntry). A report or
	// RawHook payload is counted with the length of its PDU.
	minQueueBytes      = 4 << 20
	queueBytesPerEntry = 4 << 10
)

// queueByteBudget returns the octet budget of a queue of n entries.
func queueByteBudget(n int) int {
	if n > minQueueBytes/queueBytesPerEntry {
		return n * queueBytesPerEntry
	}
	return minQueueBytes
}

// ReportStats counts what the report queue did with the InformationReports
// meant for the [InformationReportHandler]. See [Client.ReportStats].
type ReportStats struct {
	// Delivered is the number of reports handed to the application: to the
	// handler, or consumed by the deprecated interceptor.
	Delivered uint64
	// Lost is the number of reports the client received for the handler
	// and did not deliver because the report queue was full: the local
	// delivery overflow, which the next delivered report announces in
	// [InformationReportIndication.LostBefore]. It is not the overflow of
	// a server's report buffer (IEC 61850 BufOvfl), which the server
	// reports inside its reports.
	Lost uint64
	// Discarded is the number of reports not delivered because
	// [Client.Close] or [Client.Abort] had started: those queued then,
	// which Close and Abort take out at once without waiting for a handler
	// in progress, and those received later.
	Discarded uint64
	// Queued is the number of reports in the queue now.
	Queued int
}

// ReportStats returns the counts of the report queue. It does not depend
// on the handler: it answers while a handler blocks.
func (c *Client) ReportStats() ReportStats {
	q := c.reports
	q.mu.Lock()
	n := len(q.items)
	q.mu.Unlock()
	return ReportStats{
		Delivered: q.delivered.Load(),
		Lost:      q.lost.Load(),
		Discarded: q.discarded.Load(),
		Queued:    n,
	}
}

// reportItem is one queued report and the length of its PDU.
type reportItem struct {
	ind  *InformationReportIndication
	size int
}

// reportQueue is the report queue of DialOptions.ReportQueue. The reader
// is its only producer and the delivery goroutine its only consumer. mu
// guards only the queue: no application code runs while it is held.
type reportQueue struct {
	mu     sync.Mutex
	items  []reportItem
	bytes  int
	limit  int
	budget int
	// pending is the number of reports lost after the last queued one;
	// the next queued report announces them in LostBefore.
	pending uint64
	// taken counts the reports the delivery goroutine took out; stalled
	// holds its value when a ReportWait wait expired, and while it has
	// not changed the reader does not wait again.
	taken   uint64
	stalled bool
	stallAt uint64
	// waitLeft is what is left of the ReportWait budget: the reader
	// waits for room at most waitFor in all between two PDUs that are not
	// unconfirmed (resetWait), so that a response is held at most
	// waitFor however many reports come before it. Only the reader uses
	// it.
	waitLeft time.Duration
	// overflowing is set by the first loss of an overflow episode and
	// cleared when a report is queued again.
	overflowing bool
	closed      bool
	// discarding is set when Close or Abort starts: the reports queued
	// then and later are discarded, counted, without being delivered.
	discarding bool

	full    ReportQueueFull
	waitFor time.Duration

	wake chan struct{} // a report was queued, or the queue closed
	room chan struct{} // a report was taken out
	done chan struct{} // closed when the delivery goroutine ends

	delivered atomic.Uint64
	lost      atomic.Uint64
	discarded atomic.Uint64
	// shutdownDiscarded is the part of discarded that Close or Abort
	// caused (CloseStats.DiscardedReports).
	shutdownDiscarded atomic.Uint64
}

// discardedAtShutdown counts n reports not delivered because Close or
// Abort had started.
func (q *reportQueue) discardedAtShutdown(n uint64) {
	q.discarded.Add(n)
	q.shutdownDiscarded.Add(n)
}

func newReportQueue(o ReportQueueOptions) *reportQueue {
	n := o.Length
	if n <= 0 {
		n = defaultReportQueueLength
	}
	wait := o.WaitTimeout
	if wait <= 0 {
		wait = defaultReportWaitTimeout
	}
	return &reportQueue{
		limit:    n,
		budget:   queueByteBudget(n),
		full:     o.Full,
		waitFor:  wait,
		waitLeft: wait,
		wake:     make(chan struct{}, 1),
		room:     make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// hasRoomLocked reports whether a report of size octets fits. An empty
// queue takes any report, so that one larger than the budget is still
// delivered.
func (q *reportQueue) hasRoomLocked(size int) bool {
	return len(q.items) == 0 || (len(q.items) < q.limit && q.bytes+size <= q.budget)
}

// appendLocked queues it, announcing the reports lost before it.
func (q *reportQueue) appendLocked(it reportItem) {
	it.ind.LostBefore = q.pending
	q.pending = 0
	q.overflowing = false
	q.items = append(q.items, it)
	q.bytes += it.size
}

// dropOldestLocked drops the oldest queued report: the report after it,
// or the next one queued, announces it and the reports it announced.
func (q *reportQueue) dropOldestLocked() {
	head := q.items[0]
	q.items[0] = reportItem{}
	q.items = q.items[1:]
	q.bytes -= head.size
	if len(q.items) > 0 {
		q.items[0].ind.LostBefore += head.ind.LostBefore + 1
		return
	}
	q.pending += head.ind.LostBefore + 1
}

// put queues a report from the reader. It returns the number of reports
// lost by this call (0 or more) and whether this call started an overflow
// episode. ctx is the reader's: it ends a ReportWait wait.
func (q *reportQueue) put(ctx context.Context, it reportItem) (lost uint64, episode bool) {
	q.mu.Lock()
	if q.discarding {
		q.mu.Unlock()
		q.discardedAtShutdown(1)
		return 0, false
	}
	if q.full == ReportWait && !q.hasRoomLocked(it.size) {
		// Whatever ended the wait, the report is queued if there is room
		// now, and lost otherwise.
		q.mu.Unlock()
		q.waitRoom(ctx, it.size)
		q.mu.Lock()
	}
	switch {
	case q.hasRoomLocked(it.size):
		q.appendLocked(it)
	case q.full == ReportDropOldest:
		for !q.hasRoomLocked(it.size) {
			q.dropOldestLocked()
			lost++
		}
		episode = !q.overflowing
		q.appendLocked(it)
		// The episode is not over: the reports announced by the new
		// head are lost.
		q.overflowing = true
	default:
		return q.loseNewestLocked()
	}
	q.mu.Unlock()
	signal(q.wake)
	q.lost.Add(lost)
	return lost, episode
}

// loseNewestLocked drops the arriving report, unlocks and counts it.
func (q *reportQueue) loseNewestLocked() (uint64, bool) {
	q.pending++
	episode := !q.overflowing
	q.overflowing = true
	q.mu.Unlock()
	q.lost.Add(1)
	return 1, episode
}

// resetWait renews the ReportWait budget: the reader read a PDU other
// than an unconfirmed one (a response, an error, a reject, a conclude).
func (q *reportQueue) resetWait() {
	q.waitLeft = q.waitFor
}

// waitRoom waits, for a ReportWait queue, until a report of size octets
// fits, at most what is left of the budget (waitLeft) and only while the
// handler makes progress: after a wait expired the reader does not wait
// again until the delivery goroutine has taken a report out.
func (q *reportQueue) waitRoom(ctx context.Context, size int) {
	if q.waitLeft <= 0 {
		return
	}
	q.mu.Lock()
	if q.stalled && q.taken == q.stallAt {
		q.mu.Unlock()
		return
	}
	q.stalled = false
	q.mu.Unlock()

	start := time.Now()
	defer func() { q.waitLeft -= time.Since(start) }()
	t := time.NewTimer(q.waitLeft)
	defer t.Stop()
	for {
		select {
		case <-q.room:
			q.mu.Lock()
			ok := q.hasRoomLocked(size)
			q.mu.Unlock()
			if ok {
				return
			}
		case <-t.C:
			q.mu.Lock()
			q.stalled = true
			q.stallAt = q.taken
			q.mu.Unlock()
			return
		case <-ctx.Done():
			return
		}
	}
}

// discard is called when Close or Abort starts: the reports queued now
// are taken out at once and counted in Discarded, their memory released,
// and every report queued later is discarded too. It does not wait for a
// handler in progress.
func (q *reportQueue) discard() {
	q.mu.Lock()
	q.discarding = true
	n := len(q.items)
	clear(q.items)
	q.items, q.bytes = nil, 0
	q.mu.Unlock()
	q.discardedAtShutdown(uint64(n))
	signal(q.room)
}

// close ends the queue: the delivery goroutine ends once it has taken out
// what is queued. It may be called more than once.
func (q *reportQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	signal(q.wake)
}

// next takes the oldest report out; false when the queue is closed and
// empty.
func (q *reportQueue) next() (*InformationReportIndication, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			it := q.items[0]
			q.items[0] = reportItem{}
			q.items = q.items[1:]
			q.bytes -= it.size
			q.taken++
			q.mu.Unlock()
			signal(q.room)
			return it.ind, true
		}
		if q.closed {
			q.mu.Unlock()
			return nil, false
		}
		q.mu.Unlock()
		<-q.wake
	}
}

// queueReport puts a report from the reader in the report queue; a full
// queue loses reports as DialOptions.ReportQueue.Full says, counted, and
// announced to the handler on the next delivered report. Each loss is
// reported to a ReportDropObserver through the observation queue, and the
// first one of an overflow episode is logged at Warn.
func (c *Client) queueReport(ctx context.Context, indication *InformationReportIndication, size int) {
	lost, episode := c.reports.put(ctx, reportItem{ind: indication, size: size})
	if lost == 0 {
		return
	}
	full := c.opts.ReportQueue.Full
	if full == ReportWait {
		full = ReportDropNewest
	}
	if episode {
		st := c.reports
		c.rlog().Warn("mms: report queue full, reports lost", "lost", st.lost.Load(), "queue_length", st.limit, "full", full.String())
	}
	total := c.reports.lost.Load()
	for i := range lost {
		c.reportDropped(full, total-lost+i+1)
	}
}

// deliverReports is the delivery goroutine of the report queue. It
// offers the queued reports in order to the interceptor, if any, and then
// to the handler, until the reader closes the queue. After Close or Abort
// it delivers no further report but still takes them out, so that a
// reader waiting for room reads the Conclude-Response. A callback that
// calls runtime.Goexit ends it; it restarts itself at once, and the record
// of the Goexit goes through the reader's logger, which queues it on the
// observation goroutine: no application code runs on the way.
func (c *Client) deliverReports() {
	q := c.reports
	returned := false
	defer func() {
		if !returned {
			// The report in hand is lost, as after a panic, and delivery
			// goes on.
			go c.deliverReports()
			c.rlog().Error("mms: InformationReportHandler called runtime.Goexit; report lost", "error", errCallbackExited)
			return
		}
		close(q.done)
	}()
	for {
		indication, ok := q.next()
		if !ok {
			break
		}
		if c.isClosed() {
			q.discardedAtShutdown(1)
			continue
		}
		if c.deliverReport(&c.deliveryApp, indication) {
			q.delivered.Add(1)
		} else {
			// No interceptor or handler took it: not counted as
			// delivered.
			q.discarded.Add(1)
		}
	}
	returned = true
}

// String returns the name of the policy.
func (f ReportQueueFull) String() string {
	switch f {
	case ReportDropNewest:
		return "drop-newest"
	case ReportDropOldest:
		return "drop-oldest"
	case ReportWait:
		return "wait"
	}
	return "unknown"
}
