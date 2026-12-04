// SPDX-License-Identifier: MIT

package mms

import (
	"slices"
	"sync"
	"sync/atomic"
)

// ReportWatchOptions configures [Client.WatchReports].
type ReportWatchOptions struct {
	// Variables are the names the watch matches: an InformationReport
	// whose list of variables (InformationReportIndication.Variables)
	// contains one of them goes to the watch. A report sent with a named
	// variable list (ListName set) is not matched. At least one name is
	// required; each must be valid.
	Variables []ObjectName

	// Length is the number of matching reports the watch holds until they
	// are received. Zero or a negative value means 8. A report that
	// arrives while the watch is full is lost and counted in
	// [ReportWatch.Dropped]; the reports held are kept.
	Length int
}

// defaultReportWatchLength is the default of ReportWatchOptions.Length.
const defaultReportWatchLength = 8

// ReportWatch receives, as data, the InformationReports that name one of
// its variables. See [Client.WatchReports].
type ReportWatch struct {
	names   []ObjectName
	ch      chan *InformationReportIndication
	dropped atomic.Uint64

	mu     sync.Mutex // guards closed and the sends on ch
	closed bool
	c      *Client
}

// WatchReports opens a watch on the InformationReports that name one of
// opts.Variables. It is the protocol correlation of reports with
// confirmed services, and it runs no application code on the client's
// reader:
//
//   - The reader matches each report it reads against the open watches by
//     comparing names, and puts a matching report in every matching watch
//     before it reads the next PDU. A matching report is consumed: it does
//     not reach the report queue, the [InformationReportInterceptor] or
//     the [InformationReportHandler].
//   - So a report that the server sends before the response to a
//     confirmed request is in a watch opened before the request was sent
//     by the time that request returns. IEC 61850-8-1:2011 20.6.5, 20.7.5,
//     20.8.5 and 20.10.2.4 make the server send the InformationReport of
//     the LastApplError before the negative Write response of the control
//     service it explains: open a watch on the VMD-specific variable
//     LastApplError before the Write, and receive from it after the Write
//     returned. Reports read after the response (a CommandTermination,
//     20.9.2) arrive in the watch later; receive them with a context.
//   - Requests and reports of other services go on while nobody receives
//     from a watch: the reader never waits for a watch. A full watch
//     loses the report that arrives, counted in [ReportWatch.Dropped].
//
// The indications in a watch are shared with the other watches that
// matched them: treat them as read-only. Close the watch when it is no
// longer needed. When the association ends, every watch's channel is
// closed after the reports already in it; WatchReports then fails with an
// error matching [ErrClosed]. An invalid option fails with an error
// matching [ErrInvalidArgument].
func (c *Client) WatchReports(opts ReportWatchOptions) (*ReportWatch, error) {
	if len(opts.Variables) == 0 {
		return nil, invalidArgf("mms: WatchReports: no variable to watch")
	}
	for _, n := range opts.Variables {
		if err := validateObjectName(n); err != nil {
			return nil, invalidArgf("mms: WatchReports: %w", err)
		}
	}
	n := opts.Length
	if n <= 0 {
		n = defaultReportWatchLength
	}
	w := &ReportWatch{names: slices.Clone(opts.Variables), ch: make(chan *InformationReportIndication, n), c: c}
	if !c.watches.add(w) {
		return nil, classify(c.readerExitErr(), ErrClosed)
	}
	return w, nil
}

// Reports returns the channel of the matching reports, in the order the
// client read them. It is closed by [ReportWatch.Close] and when the
// association ends, after the reports already in it.
func (w *ReportWatch) Reports() <-chan *InformationReportIndication {
	return w.ch
}

// Dropped returns the number of matching reports the watch lost because
// it was full when they arrived.
func (w *ReportWatch) Dropped() uint64 {
	return w.dropped.Load()
}

// Close closes the watch: the reader no longer matches reports against it
// and its channel is closed after the reports already in it. Close may be
// called more than once and from any goroutine.
func (w *ReportWatch) Close() {
	w.c.watches.remove(w)
	w.close()
}

func (w *ReportWatch) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.closed = true
		close(w.ch)
	}
}

// matches reports whether the report names one of the watch's variables.
func (w *ReportWatch) matches(ind *InformationReportIndication) bool {
	if ind.ListName != nil {
		return false
	}
	for _, v := range ind.Variables {
		if slices.Contains(w.names, v) {
			return true
		}
	}
	return false
}

// put gives ind to the watch without waiting: when the watch is full the
// report is lost and counted. mu orders put against Close, which closes
// the channel.
func (w *ReportWatch) put(ind *InformationReportIndication) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	select {
	case w.ch <- ind:
	default:
		w.dropped.Add(1)
	}
}

// reportWatches is the set of open watches of a client. The reader reads
// it without a lock (copy on write); mu serialises the changes and the
// end of the association.
type reportWatches struct {
	mu    sync.Mutex
	ended bool
	set   atomic.Pointer[[]*ReportWatch]
}

// add registers w; false once the association has ended.
func (r *reportWatches) add(w *ReportWatch) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended {
		return false
	}
	var cur []*ReportWatch
	if p := r.set.Load(); p != nil {
		cur = *p
	}
	next := append(slices.Clip(cur), w)
	r.set.Store(&next)
	return true
}

func (r *reportWatches) remove(w *ReportWatch) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.set.Load()
	if p == nil {
		return
	}
	i := slices.Index(*p, w)
	if i < 0 {
		return
	}
	next := slices.Delete(slices.Clone(*p), i, i+1)
	r.set.Store(&next)
}

// offer gives ind to every open watch that matches it, on the reader, and
// reports whether one did (the report is then consumed).
func (r *reportWatches) offer(ind *InformationReportIndication) bool {
	p := r.set.Load()
	if p == nil {
		return false
	}
	matched := false
	for _, w := range *p {
		if w.matches(ind) {
			w.put(ind)
			matched = true
		}
	}
	return matched
}

// end closes every watch when the reader ends; later WatchReports calls
// fail.
func (r *reportWatches) end() {
	r.mu.Lock()
	r.ended = true
	p := r.set.Swap(nil)
	r.mu.Unlock()
	if p == nil {
		return
	}
	for _, w := range *p {
		w.close()
	}
}
