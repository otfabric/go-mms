// SPDX-License-Identifier: MIT

package mms

import (
	"log/slog"
	"time"
)

// DialOptions configures the MMS client connection.
//
// Options are grouped by protocol layer to avoid a flat, cross-layer
// catch-all struct. The exact grouping may evolve, but separation by
// responsibility is maintained.
type DialOptions struct {
	Transport TransportOptions
	ISO       ISOOptions
	MMS       MMSOptions

	// Logger, when non-nil, enables structured MMS logging. When nil
	// (default), a discard handler is used (zero overhead). Lifecycle
	// events at Info; request/response summaries at Debug.
	// Does not configure transport/iso logging — use iso.WithLogger
	// separately (see OBSERVABILITY.md).
	Logger *slog.Logger

	// RawHook, when non-nil, is called for every raw ISO upper-layer
	// payload sent to or received from the transport. direction is
	// [RawHookSend] ("send") or [RawHookRecv] ("recv"). raw contains the
	// session SPDU bytes (which embed presentation, ACSE, and MMS data).
	//
	// This hook operates at the COTP user-data level, not at the MMS PDU
	// level specifically. It is intended for packet capture and replay
	// tooling.
	//
	// Since v1.18.0 both directions are delivered through the client's
	// observation queue ([DialOptions.ObservationQueue]): on the client's
	// observation goroutine, one at a time, in the order they were
	// queued, with a copy of each payload that the hook owns, and with no
	// lock of the client held. A send is queued right after its write
	// (only PDUs whose write was attempted are reported), a receive as
	// soon as the reader read it, so the response to a request may be
	// delivered before the request when the two cross. A hook that blocks
	// holds only the observation goroutine: neither the reader, nor the
	// goroutine that wrote the PDU, nor Close or Abort past their context.
	// While the queue is full observations are dropped and counted in
	// [ObservationStats.Dropped]; a capture tool compares that count
	// before and after what it captured, and calls
	// [Client.FlushObservations] to wait for what was queued. The hook may
	// call [Client.Abort] and [Client.Close]; they do not wait for it.
	RawHook func(direction string, raw []byte)

	// Metrics, when non-nil, receives request and connection events (see
	// [Metrics]). Nil means no metrics.
	Metrics Metrics

	// RequestTimeout, when positive, bounds every confirmed request whose
	// context has no earlier deadline. A request that times out fails with
	// an error matching both [ErrInvokeTimeout] and
	// [context.DeadlineExceeded]. Zero means no default timeout: requests
	// wait until their context is done or the connection is lost.
	RequestTimeout time.Duration

	// AllowedServices, when non-nil, lists the confirmed services the
	// client may send. A request for any other service is refused before
	// it reaches the transport: nothing is sent, and the call returns an
	// error matching [ErrServiceNotAllowed] (the [Metrics] request event
	// carries the same error). Nil allows every service; an empty non-nil
	// slice refuses every confirmed request. Association control
	// (Initiate, Conclude, Abort) is not a confirmed service and is never
	// refused. Use it to make a client read-only, for example
	// {ServiceIdentify, ServiceStatus, ServiceGetNameList, ServiceRead,
	// ServiceGetVariableAccessAttributes, ServiceGetNamedVariableListAttributes}.
	AllowedServices []Service

	// ReleaseTimeout bounds the A-RELEASE that [Client.Close] performs
	// after the Conclude-Response: Session FINISH carrying an ACSE RLRQ,
	// answered by DISCONNECT carrying an RLRE (ISO 9506-2 Annex A.1.2.1).
	// Zero means 2s. A server that closes the transport or does not
	// answer in time still ends the association without an error. A
	// negative value skips the A-RELEASE: Close only concludes and closes
	// the transport (the behaviour before v1.8.0).
	ReleaseTimeout time.Duration

	// ConcludeTimeout bounds how long [Client.Close] waits for the
	// Conclude-Response (ISO 9506-2 Annex A.1.2), its context permitting:
	// a server that does not answer within it ends the association
	// without the release, the transport is closed and Close returns an
	// error matching [context.DeadlineExceeded]. Zero or a negative value
	// means 5s; no value makes the wait unbounded. Before v1.19.0 only
	// Close's context bounded the wait, so Close(context.Background())
	// waited for a server that never answered.
	ConcludeTimeout time.Duration

	// DrainTimeout bounds how long [Client.Close] and [Client.Abort] wait,
	// once the association has ended, for the client's own goroutines: the
	// reader, the report delivery goroutine, and the observation delivery
	// goroutine delivering what is queued. Close and Abort also stop at
	// their context, whichever comes first. Past the bound what is still
	// queued is discarded and a goroutine that still runs (an application
	// callback, a Transport call that has not returned) is abandoned; both
	// are counted in [Client.CloseStats]. Zero or a negative value means
	// 5s; no value makes the wait unbounded.
	DrainTimeout time.Duration

	// SendTimeout bounds each call of the [Transport]'s Send, whatever
	// its context: the Send runs on a goroutine of its own, its context
	// carries the earlier of SendTimeout and the request's deadline, and
	// the client waits for it no longer than that (and, for the PDUs of
	// Dial, Close and Abort, no longer than their context). A Send that
	// has not returned by then is abandoned and counted in
	// [Client.CloseStats]; the association ends and the transport is
	// closed. A request whose Send was abandoned fails with an error
	// matching [ErrOutcomeUnknown]: the PDU may have reached the peer. A
	// Transport that honours its context (transport/iso does) returns at
	// the deadline itself; the bound is for one that does not. A write
	// of a large PDU over a slow link needs a SendTimeout above the time
	// it takes. Zero or a negative value means 5s; no value makes a write
	// unbounded. Before v1.20.0 a write without a request deadline had
	// none. Since v1.20.0.
	SendTimeout time.Duration

	// ReportQueue sizes the queue through which the client delivers
	// InformationReports to the [InformationReportHandler]: one goroutine
	// of the client drains it, so a handler that takes its time or blocks
	// does not hold up the responses to confirmed requests. A report the
	// full queue cannot take is lost, counted, and announced to the
	// handler on the next report it delivers
	// ([InformationReportIndication.LostBefore]). The zero value is a
	// queue of 1024 reports that drops the newest. Since v1.18.0 there is
	// always a queue; before, the zero value delivered each report on the
	// reader goroutine. See [ReportQueueOptions].
	ReportQueue ReportQueueOptions

	// ObservationQueue sizes the queue through which the client delivers
	// the observational application code that would otherwise run on the
	// reader goroutine or on the goroutine that writes a PDU (the RawHook,
	// the ConnectionClosed observation, the ReportDropObserver and the
	// records the reader logs): one goroutine of the client drains it, so
	// that a callback that blocks does not hold up the responses to
	// confirmed requests, Close or [Client.Done]. A full queue drops,
	// counted. The zero value is a queue of 1024 observations. Since
	// v1.18.0 there is always a queue when a RawHook, Metrics or Logger is
	// set; before, the zero value called them synchronously. See
	// [ObservationQueueOptions].
	ObservationQueue ObservationQueueOptions

	// MaxFileReadAll bounds the file data, in octets, that
	// [Client.FileReadAll] and [Client.DownloadFile] keep; more ends them
	// with an error matching [ErrProtocol]. Zero means 2^32−1, the largest
	// file size MMS describes (sizeOfFile is Unsigned32). A negative value
	// sets no limit.
	MaxFileReadAll int64

	// MaxNameListAll bounds the names [Client.GetNameListAll] keeps over
	// all pages; more end it with an error matching [ErrProtocol]. Zero
	// means 1,000,000. A negative value sets no limit.
	MaxNameListAll int

	// MaxFileDirectoryAll bounds the entries [Client.FileDirectoryAll]
	// keeps over all pages; more end it with an error matching
	// [ErrProtocol]. Zero means 1,000,000. A negative value sets no limit.
	MaxFileDirectoryAll int
}

// ReportQueueOptions configures the InformationReport queue of
// [DialOptions.ReportQueue].
//
// The reader goroutine queues each report and goes on reading; one
// delivery goroutine calls the interceptor, if any, and the handler for
// the queued reports in the order they arrived, one at a time. A report
// and a response that arrive close together may then reach the
// application in the other order: use [Client.WatchReports] where that
// order matters (a report matched by a watch does not enter the queue).
// When the peer ends the association, the reports already queued are
// still delivered. Once [Client.Close] or [Client.Abort] has started, no
// further report is delivered: they take the queued reports out at once,
// without waiting for a handler in progress, counted in
// [ReportStats.Discarded] and [CloseStats.DiscardedReports]. Close and
// Abort wait for the delivery goroutine within their context and
// [DialOptions.DrainTimeout]; Abort does not wait for a handler that was
// running when it was called (so that the handler can call it): the
// delivery goroutine then stops after the handler returns, accounted in
// [CloseStats] until it does. Close waits for that handler within its
// bounds, and abandons it, accounted, past them.
//
// # Saturation
//
// The queue holds Length reports and at most max(4 MiB, Length × 4 KiB)
// of PDU octets (an empty queue takes a report of any size). No queue
// can promise that a handler that keeps up on average never loses a
// report: a burst, or a pause of the handler's goroutine, can exceed it.
// When a report arrives at a full queue, reports are lost as Full says.
// A loss is never silent:
//   - the next report the handler gets carries the number of reports lost
//     right before it in [InformationReportIndication.LostBefore];
//   - [Client.ReportStats] counts it in Lost, readable while the handler
//     blocks;
//   - a [Metrics] that implements [ReportDropObserver] gets one event per
//     lost report, on the observation goroutine, not on the handler's;
//   - the first loss of an overflow episode is logged at Warn ("mms:
//     report queue full, reports lost"), the others at Debug.
//
// This local delivery overflow is not the overflow of a server's report
// buffer (IEC 61850 BufOvfl, which the server reports inside its
// reports), and the client never sets or clears the server's flag. For
// what an IEC 61850 client does after a loss, for unbuffered and
// buffered reports (SqNum, EntryID, resynchronisation), see
// KNOWN_LIMITATIONS.md.
type ReportQueueOptions struct {
	// Length is the number of reports the queue holds. Zero or a negative
	// value means 1024. Since v1.18.0 no value turns the queue off.
	Length int

	// Full is what happens when a report arrives while the queue is full.
	// The zero value is [ReportDropNewest].
	Full ReportQueueFull

	// WaitTimeout bounds how long the reader waits for room with
	// [ReportWait], in all, between two PDUs other than unconfirmed ones
	// (responses): however many reports come before a response, the
	// reader waits for the handler at most WaitTimeout before it reads
	// the response. Zero or a negative value means 1s. Other policies
	// ignore it.
	WaitTimeout time.Duration
}

// ReportQueueFull says what a full report queue does when a report
// arrives. Every lost report is announced and counted as
// [ReportQueueOptions] describes.
type ReportQueueFull int

// Policies of a full report queue.
const (
	// ReportDropNewest loses the report that arrives. The reports queued
	// are delivered; the next report queued announces the loss.
	ReportDropNewest ReportQueueFull = iota
	// ReportDropOldest loses the oldest queued report and queues the one
	// that arrives. The report queued after the lost one announces it.
	ReportDropOldest
	// ReportWait makes the reader wait for room and then lose the report
	// that arrives, as ReportDropNewest. No response is read while the
	// reader waits; it waits at most [ReportQueueOptions.WaitTimeout] in
	// all for the reports that come before a response, so a response is
	// held for at most one WaitTimeout, however many reports precede it
	// and whatever the handler's pace. Once a wait has expired the reader
	// does not wait again until the handler has taken a report out of the
	// queue. No application code runs on the reader. Before v1.19.0 the
	// bound applied to each report, so a handler a little faster than
	// WaitTimeout held a response for the whole burst; before v1.18.0
	// the reader waited without a bound.
	ReportWait
)

// Directions passed to [DialOptions.RawHook].
const (
	RawHookSend = "send"
	RawHookRecv = "recv"
)

// TransportOptions configures the TPKT/COTP transport layer. It is read
// by transport/iso.Dial.
//
// Each selector left nil is sent as 00 01; a non-nil empty slice omits it
// from the COTP CR. See transport/iso.WithCallingTSelector.
type TransportOptions struct {
	LocalTSelector  []byte // calling T-selector (0xC1)
	RemoteTSelector []byte // called T-selector (0xC2)
}

// ISOOptions configures the ISO upper layers (session, presentation, ACSE).
//
// A client sends the addressing that libiec61850 and most IEC 61850
// clients send, and that IEDs are configured for, unless set otherwise
// (IEC 61850-8-1 Table 132 makes these SCL address parameters but
// mandates no value):
//
//	S-selector      00 01 (calling and called)
//	P-selector      00 00 00 01 (calling and called)
//	AP-title        1.1.1.999 (calling), 1.1.1.999.1 (called)
//	AE-qualifier    12 (calling and called)
//
// A nil selector or AP-title takes the default; a non-nil empty one is
// omitted from the request. An AE-qualifier is sent only with its
// AP-title: it is 12 when the AP-title is the default and the qualifier is
// zero, and the configured value otherwise.
type ISOOptions struct {
	LocalAPTitle      APTitle
	RemoteAPTitle     APTitle
	LocalAEQualifier  int
	RemoteAEQualifier int
	LocalPSelector    []byte
	RemotePSelector   []byte
	LocalSSelector    []byte
	RemoteSSelector   []byte
	// Selectors are at most 16 octets (ISO 8327-1 PI 51/52; IEC 61850-8-1
	// SCL allows 8); a longer one fails NewClient with
	// [ErrInvalidArgument] before anything is sent.

	// Password, when non-nil, includes ACSE password authentication
	// in the association request (AARQ). The server must be configured
	// to accept password-based authentication.
	//
	// SECURITY: The password is embedded in the AARQ PDU and transmitted
	// as part of the ISO upper-layer association request. Without TLS,
	// the password travels in the clear over the wire — this is
	// plaintext-equivalent and offers no confidentiality against network
	// observers. ACSE password authentication should normally be
	// combined with TLS transport security ([transport/iso.WithTLSConfig]).
	// The library does not enforce this combination; it is the caller's
	// responsibility to ensure adequate transport security.
	//
	// The slice is copied internally; the caller may reuse or modify
	// the original after passing it.
	Password []byte
}

// MMSOptions configures the MMS protocol negotiation parameters.
type MMSOptions struct {
	// MaxPDUSize is the maximum PDU size in bytes proposed during MMS
	// initiation. Zero means use the library default (65000).
	MaxPDUSize int

	// MaxOutstandingCalling is proposedMaxServOutstandingCalling: the
	// number of confirmed requests this client proposes to have
	// outstanding at a time (ISO 9506-2 clause 8.2). Zero means use the
	// library default (5). The server answers a value up to it
	// (Client.Negotiated().MaxOutCalling), and the client never has more
	// requests outstanding than that: a further request waits for a
	// response (honouring its context), or fails with
	// [ErrMaxOutstanding] when FailFastOutstanding is set.
	MaxOutstandingCalling int

	// MaxOutstandingCalled is proposedMaxServOutstandingCalled: the
	// number of confirmed requests the server may have outstanding
	// towards this client. Zero means use the library default (5). The
	// client serves no confirmed requests, so it is negotiated only.
	MaxOutstandingCalled int

	// DataStructureNestingLevel is the proposed maximum nesting level
	// for structured data. Zero means use the library default (10).
	// The negotiated level (Client.Negotiated().NestingLevel) bounds
	// what the client sends — Data and AlternateAccess nested deeper
	// fail with [ErrInvalidArgument] before anything is sent — and
	// receives: a response nested deeper fails with [ErrDecodeFailed]
	// and is rejected (RejectPDU max-recursion-exceeded).
	DataStructureNestingLevel int

	// FailFastOutstanding makes a confirmed request fail at once with
	// [ErrMaxOutstanding] instead of waiting while the negotiated
	// max-services-outstanding-calling requests are outstanding. Nothing
	// is sent then.
	FailFastOutstanding bool

	// AbandonedRequestTimeout ends the association when a confirmed
	// request that was sent, and whose caller gave up (its context
	// ended), is still unanswered this long afterwards. Such a request
	// keeps its invoke ID and its max-services-outstanding-calling slot
	// until the server answers it: the server still counts it, so the
	// client neither reuses the invoke ID nor sends a request in its
	// place. A server that never answers would otherwise hold the slot
	// for as long as the association lasts; with a small negotiated limit
	// every later request would wait for it. The association ends as when
	// the connection is lost: [Client.Done] is closed, the pending
	// requests fail with [ErrClosed], and [Client.Err] matches [ErrClosed]
	// and [ErrInvokeTimeout]. A response read after that is never
	// delivered. [Client.AbandonedRequestStats] counts the abandoned
	// requests and how they ended. The client sends no
	// Cancel-RequestPDU.
	//
	// Zero means 30s. A negative value is an error of [NewClient] (and
	// [DialOptions.Validate]); no value keeps such a request outstanding
	// without a bound. Before v1.24.0 zero and a negative value kept it
	// outstanding until it was answered; a large value such as 24h comes
	// closest to that.
	AbandonedRequestTimeout time.Duration
}
