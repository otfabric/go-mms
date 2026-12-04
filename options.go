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
	// The hook runs synchronously, with no lock of the client held. A
	// send is reported on the goroutine that wrote it, right after the
	// write and with a copy of the payload that the hook owns; only PDUs
	// whose write was attempted are reported. Concurrent requests may
	// reach the hook in another order than the wire, and the response to
	// a request may be reported before the request. A receive is reported
	// on the reader goroutine, which reads nothing else while the hook
	// runs. The hook may call [Client.Abort] and [Client.Close]; they do
	// not wait for it. A hook that blocks holds its request (its caller
	// returns when its context ends), the caller of Close or Abort for
	// their own PDUs, or the reader and so every response.
	//
	// With [DialOptions.ObservationQueue], both directions are delivered
	// instead on the client's observation goroutine, in order, with a copy
	// of each payload, and a hook that blocks holds only that goroutine
	// (see [ObservationQueueOptions]). Use it when the hook may block.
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

	// ReportQueue, with a positive Length, delivers InformationReports to
	// the [InformationReportHandler] through a queue that one goroutine
	// drains, so a handler that takes its time does not hold up the
	// responses to confirmed requests. The zero value delivers each
	// report on the reader goroutine before the next PDU is read, as
	// before v1.11.0. See [ReportQueueOptions].
	ReportQueue ReportQueueOptions

	// ObservationQueue, with a positive Length, delivers the observational
	// application code that otherwise runs on the reader goroutine or on
	// the goroutine that writes a PDU (the RawHook, the ConnectionClosed
	// observation, the ReportDropObserver and the records the reader logs)
	// through a bounded queue that one goroutine of the client drains, so
	// that a callback that blocks does not hold up the responses to
	// confirmed requests, Close or [Client.Done]. The zero value calls them
	// synchronously, as before v1.17.0. See [ObservationQueueOptions].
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
// With a queue, the reader goroutine queues each report and goes on
// reading; one delivery goroutine calls the handler for the queued
// reports in the order they arrived. A report and a response that arrive
// close together may then reach the application in the other order. When
// the peer ends the association, the reports already queued are still
// delivered. Once [Client.Close] or [Client.Abort] has started, no further
// report is delivered: the delivery goroutine takes the queued reports out
// without delivering them, so that a reader waiting for room reads the
// Conclude-Response. Close and Abort wait for the delivery goroutine,
// bounded by their context, except for a handler that was running when
// they were called (as without a queue, so that the handler can call
// them): the delivery goroutine then stops after the handler returns.
type ReportQueueOptions struct {
	// Length is the number of reports the queue holds. Zero or a negative
	// value means no queue.
	Length int

	// Full is what happens to a report that arrives while the queue holds
	// Length reports. The zero value is [ReportDropNewest].
	Full ReportQueueFull
}

// ReportQueueFull says what a full report queue does with a report that
// arrives. A dropped report is logged at Debug level and reported to a
// [Metrics] that implements [ReportDropObserver].
type ReportQueueFull int

// Policies of a full report queue.
const (
	// ReportDropNewest drops the report that arrives.
	ReportDropNewest ReportQueueFull = iota
	// ReportDropOldest drops the oldest queued report and queues the one
	// that arrives.
	ReportDropOldest
	// ReportWait makes the reader wait until the queue has room: no
	// report is dropped, and no response is read while it waits.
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

	// AbandonedRequestTimeout, when positive, ends the association when
	// a confirmed request that was sent, and whose caller gave up (its
	// context ended), is still unanswered this long afterwards. Such a
	// request keeps its invoke ID and its max-services-outstanding-calling
	// slot until the server answers it, so a server that never does would
	// otherwise hold the slot until the association ends; with a small
	// negotiated limit every later request waits for it. The association
	// ends as when the connection is lost: [Client.Done] is closed, the
	// pending requests fail with [ErrClosed], and [Client.Err] matches
	// [ErrClosed] and [ErrInvokeTimeout]. Zero (the default) or a negative
	// value keeps such a request outstanding until it is answered. The
	// client sends no Cancel-RequestPDU.
	AbandonedRequestTimeout time.Duration
}
