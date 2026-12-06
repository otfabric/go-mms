// SPDX-License-Identifier: MIT

package mms

import (
	"log/slog"
	"math"
	"time"
)

// ServerOptions configures the MMS server.
type ServerOptions struct {
	MMS ServerMMSOptions

	// Logger, when non-nil, enables structured MMS/server logging.
	// When nil (default), a discard handler is used. Does not configure
	// transport/iso logging — use iso.WithLogger on the listener
	// separately (see OBSERVABILITY.md).
	//
	// Every record of the server is handed to the handler on a goroutine
	// of the server's own, in order (at most 256 queued; a record that
	// finds the queue full, or whose Handle panics or calls
	// runtime.Goexit, is dropped and counted in
	// [Server.DroppedLogRecords]), so a handler that blocks holds no
	// association, no MaxAssociations slot, no accepting and no
	// Shutdown. Enabled, WithAttrs and WithGroup of the handler are also
	// called there. Before v1.20.0 the records of an association were
	// written on that association's goroutine. [Server.Shutdown] ends
	// this queue within its bound (since v1.23.0); a handler that calls
	// Shutdown waits for itself until that bound and is then counted as
	// abandoned, so it calls Shutdown in a new goroutine.
	Logger *slog.Logger

	// Authenticate is called during association establishment to
	// accept or reject peers. If nil, all associations are accepted.
	//
	// See [Authenticator] for callback semantics and examples.
	Authenticate Authenticator

	// Authorize, when non-nil, is asked before the server carries out
	// any confirmed request of an established association, and can
	// refuse it. Nil allows every request the server serves. See
	// [Authorizer] for where it runs, what it is given and how a refusal
	// is answered. Since v1.13.0.
	Authorize Authorizer

	// AuthorizeTimeout bounds each call of Authorize: a call that has not
	// returned by then refuses its request (the reason matches
	// [ErrDecisionTimedOut]), and is abandoned and counted
	// ([Server.AuthorizerStats], [Server.Abandoned]); see [Authorizer].
	// Zero means [DefaultAuthorizeTimeout] (5s); a negative value, or one
	// above [MaxAuthorizeTimeout] (1 minute), is refused
	// ([ServerOptions.Validate]). No value waits without a bound. Since
	// v1.25.0; before, the server waited for the Authorizer until it
	// returned or [Server.Shutdown] stopped waiting.
	AuthorizeTimeout time.Duration

	// SecurityEvents, when non-nil, receives the security-relevant facts
	// the server detects: associations accepted, refused and closed, the
	// decisions of the Authenticator and the Authorizer, the Rejects it
	// sends, and callbacks that called runtime.Goexit (see
	// [SecurityEventKind]). It is called on a goroutine of the server's
	// own, in the order the events happened, never on a goroutine that
	// serves an association or holds a MaxAssociations slot: at most 256
	// events wait; one beyond, or one whose call ends in runtime.Goexit,
	// is dropped and counted in [Server.DroppedSecurityEvents]. A panic
	// in it is logged and changes nothing the server does; the event is
	// a copy. Since v1.13.0; before v1.20.0 it was called on the
	// association's goroutine, and a Goexit in it ended the association.
	// [Server.Shutdown] ends this queue within its bound (since v1.23.0);
	// a call that calls Shutdown waits for itself until that bound and is
	// then counted as abandoned, so it calls Shutdown in a new goroutine.
	SecurityEvents func(SecurityEvent)

	// FileProvider, if set, enables MMS file services (FileOpen,
	// FileRead, FileClose, FileDelete, FileDirectory). When nil,
	// file service requests are rejected with service-unsupported.
	FileProvider FileProvider

	// JournalProvider, if set, enables MMS journal services
	// (ReadJournal). When nil, journal service requests are
	// rejected with service-unsupported.
	JournalProvider JournalProvider

	// Metrics, when non-nil, receives request and connection events (see
	// [Metrics]). Nil means no metrics. [Server.Shutdown] ends the queue of
	// the server's events within its bound (since v1.23.0); a method that
	// calls Shutdown waits for itself until that bound and is then
	// counted as abandoned, so it calls Shutdown in a new goroutine.
	Metrics Metrics

	// LegacyServiceUnknown, when true, reports InitializeJournal and
	// GetDomainAttributes requests as [ServiceUnknown], as before
	// v1.13.0: in the [RequestEvent] passed to [Metrics.ObserveRequest]
	// (a metrics label built from [Service.String] stays "Unknown") and
	// in the "mms: request" and "mms: request failed" log lines. False,
	// the default, reports [ServiceInitializeJournal] and
	// [ServiceGetDomainAttributes]. It changes nothing else: the
	// [AuthorizationRequest] and the [SecurityEvent] of a request always
	// name its own service, which a security decision needs. The client
	// does not send these services, so its events are not concerned.
	// Since v1.14.0.
	LegacyServiceUnknown bool

	// AssociationTimeout bounds the time [Server.Serve] waits for a new
	// connection to complete the association (AARQ received,
	// Authenticate run, AARE sent). A peer that connects and stays silent
	// is disconnected after it, and an Authenticator that has not
	// returned then is counted in [Server.Abandoned]. Zero means 30s; a
	// negative value is refused ([ServerOptions.Validate]). In v1.23.0 a
	// negative value meant 30s, and before it disabled the limit.
	AssociationTimeout time.Duration

	// ReleaseTimeout bounds how long Serve waits, after answering a
	// Conclude-Request, for the client's A-RELEASE (Session FINISH
	// carrying an ACSE RLRQ), which it answers with DISCONNECT + RLRE
	// (ISO 9506-2 Annex A.1.2.2). A client that closes the transport
	// instead ends the association normally. Zero means 2s; a negative
	// value does not wait (Serve returns right after the
	// Conclude-Response, the behaviour before v1.8.0).
	ReleaseTimeout time.Duration

	// WriteTimeout bounds every write of the server to an association:
	// confirmed responses, Rejects, ServiceErrors, association refusals,
	// aborts and the release response, and, together with the deadline
	// of ctx, the unsolicited sends ([ServerConn.SendInformationReport],
	// [ServerConn.SendUnsolicitedStatus], [Server.Broadcast]). A peer that
	// stops reading cannot hold the association's writer longer: a write
	// it cuts closes the transport and ends the association. Zero means
	// 10s; a negative value is refused ([ServerOptions.Validate]). In
	// v1.23.0 a negative value meant 10s, and before it disabled the
	// limit.
	WriteTimeout time.Duration

	// RespondingAPTitle and RespondingAEQualifier, when the AP-title is
	// non-empty, are sent in the AARE as responding-AP-title [4] and
	// responding-AE-qualifier [5] (ISO 8650-1; ISO 9506-2 Annex A.1.1
	// maps them to the Responding Application Reference). Nil sends
	// neither.
	RespondingAPTitle     APTitle
	RespondingAEQualifier int

	// MaxPeerNVLs bounds the named variable lists that peers define
	// with VMD or domain scope (DefineNamedVariableList) in the
	// server's shared object model. Such lists outlive the defining
	// association; a DeleteNamedVariableList frees their slots. Lists
	// registered with [Server.RegisterNamedVariableList] do not count.
	// Zero means 4096; a negative value refuses every VMD- or
	// domain-scope definition by a peer.
	MaxPeerNVLs int

	// MaxAssociationNVLs bounds the association-scope named variable
	// lists one association may define. Zero means 256; a negative
	// value refuses every association-scope definition.
	MaxAssociationNVLs int

	// MaxNVLMembers bounds the members of one peer-defined named
	// variable list. Zero means 1000; a negative value refuses every
	// DefineNamedVariableList.
	MaxNVLMembers int

	// MaxOpenFiles bounds the files (FRSMs) one association may hold
	// open through FileOpen at a time; FileClose and the end of the
	// association free them. Zero means 32; a negative value refuses
	// every FileOpen. Only used when FileProvider is set.
	MaxOpenFiles int

	// MaxAssociations bounds the associations the server holds at a
	// time, counted from the AARQ (so including the one the
	// Authenticator is deciding on) until [Server.Serve] returns. The
	// AARQ of one more is answered with AARE rejected-transient and an
	// Initiate-ErrorPDU resource capability-unavailable (ISO 9506-2
	// clause 7.4.1), logged at Warn level ("mms: limit reached"), and its
	// Serve returns an error that matches [ErrLimitReached] and
	// [ErrAssociationFailed]. A connection that has not sent its AARQ is
	// not counted; [ServerOptions.AssociationTimeout] bounds it. Zero
	// means 100: libiec61850's MMS server accepts 100 connections by
	// default (its IEC 61850 server 5), and a device serves a few
	// clients (SCADA, gateway, engineering tool). A negative value
	// refuses every association. A value above [MaxAssociationsLimit]
	// (65535) is refused ([ServerOptions.Validate]): no value removes the
	// bound. Before v1.11.0 there was no limit; from v1.11.0 to v1.24.0
	// any value was taken, math.MaxInt included.
	MaxAssociations int

	// MaxAssociationsPerSource bounds the associations that one source
	// holds at a time, counted like MaxAssociations (from the AARQ until
	// [Server.Serve] returns) and refused the same way, logged with limit
	// "MaxAssociationsPerSource". The source is the host of the
	// transport's remote address: an IPv4 address (an IPv4-mapped IPv6
	// address included) on its own, an IPv6 address by its /64, which
	// holds every address one host can take, as the iso.Listener groups
	// its peers; another host name on its own. Every connection is
	// counted against a source. A transport that reports no remote
	// address (no RemoteAddrTransport, a nil RemoteAddr, or an empty
	// address) counts as one source together with every other such
	// transport; implement RemoteAddrTransport so that each peer is
	// counted apart.
	//
	// When MaxAssociations (resolved: zero means 100) is above 1, the
	// share is below it, so that one source never holds every slot: a
	// share of MaxAssociations or more is refused
	// ([ServerOptions.Validate]), and zero or a negative value means 8,
	// or MaxAssociations-1 when that is smaller (1 for a MaxAssociations
	// of 2). When MaxAssociations is 1, the one association is the
	// source's. Neither an [Authenticator] nor IdleTimeout lifts the
	// share: the slot is taken before the Authenticator runs. A device
	// that serves one upstream, such as a gateway, with every slot sets
	// MaxAssociations to 1, or lets that upstream take its share. Since
	// v1.22.0 (before, no limit per source); since v1.25.0 the default
	// stays below MaxAssociations and a share of MaxAssociations or more
	// is refused.
	MaxAssociationsPerSource int

	// IdleTimeout, when positive, bounds how long an established
	// association may stay without receiving a PDU from its peer: the
	// server then aborts it (ACSE ABRT, sent within 1s, and transport
	// close) and its Serve returns an error that matches
	// [context.DeadlineExceeded] and [ErrClosed], logged at Info level
	// ("mms: association idle"). Only the wait for the peer's next PDU
	// counts: a request the server is handling, and its unsolicited
	// sends, do not. Zero or a negative value sets no limit (the
	// default): an idle association keeps its MaxAssociations slot until
	// the peer ends it (see LIMITS.md).
	IdleTimeout time.Duration

	// ServeJoinTimeout bounds how long [Server.ListenAndServe] waits,
	// once its accept loop has stopped (after [Server.Shutdown], a
	// cancelled context or a fatal accept error), for the [Server.Serve]
	// goroutines it started. A Serve goroutine still running then is
	// inside application code (a handler, Variable or provider that has
	// not returned although its context is done):
	// ListenAndServe returns without it, counts it as abandoned
	// ([Server.Abandoned]) and logs one Warn line ("mms: ListenAndServe
	// stopped waiting for connections inside application code"). The
	// goroutine ends when the callback returns; its association is
	// aborted or closed already, its handlers' context is done, the
	// server calls no further application code for it, and it keeps its
	// MaxAssociations slot until it returns, so abandoned callbacks never
	// take more than MaxAssociations goroutines, however often
	// ListenAndServe is started again. Zero or a negative value means 5s.
	// Since v1.18.0 no value waits without a bound; before, zero waited
	// for every Serve goroutine, and a callback that never returned kept
	// ListenAndServe from returning.
	ServeJoinTimeout time.Duration

	// DrainTimeout bounds how long [Server.Shutdown] waits for the
	// requests in progress, the listeners' Close and the Serve calls to
	// end when its context does not end first; it is the server's
	// counterpart of [DialOptions.DrainTimeout]. Zero or a negative value
	// means 5s. Before v1.19.0 Shutdown waited until its context ended,
	// so a handler that called Shutdown with a context other than its own
	// (such as context.Background()) waited for itself without a bound.
	DrainTimeout time.Duration
}

// Defaults of the peer-definition and open-file limits in
// [ServerOptions].
const (
	defaultMaxPeerNVLs        = 4096
	defaultMaxAssociationNVLs = 256
	defaultMaxNVLMembers      = 1000
	defaultMaxOpenFiles       = 32
	defaultMaxAssociations    = 100
	// defaultMaxAssociationsPerSource is ServerOptions.MaxAssociationsPerSource
	// when it is not positive: the share of one peer of an iso.Listener.
	defaultMaxAssociationsPerSource = 8
)

// MaxAssociationsLimit is the largest [ServerOptions.MaxAssociations]:
// [ServerOptions.Validate] refuses a larger one, so that no value removes
// the bound. Since v1.25.0.
const MaxAssociationsLimit = 65535

// serverLimits holds the resolved limits of [ServerOptions]; a value
// < 0 refuses the operation, otherwise it is the maximum.
type serverLimits struct {
	peerNVLs        int
	associationNVLs int
	nvlMembers      int
	openFiles       int
}

func limitOrDefault(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

func (o *ServerOptions) limits() serverLimits {
	return serverLimits{
		peerNVLs:        limitOrDefault(o.MaxPeerNVLs, defaultMaxPeerNVLs),
		associationNVLs: limitOrDefault(o.MaxAssociationNVLs, defaultMaxAssociationNVLs),
		nvlMembers:      limitOrDefault(o.MaxNVLMembers, defaultMaxNVLMembers),
		openFiles:       limitOrDefault(o.MaxOpenFiles, defaultMaxOpenFiles),
	}
}

// limitOf resolves a limit option for which a negative value means no
// bound: zero is def, a negative value is math.MaxInt.
func limitOf(v, def int) int {
	switch {
	case v == 0:
		return def
	case v < 0:
		return math.MaxInt
	default:
		return v
	}
}

// limitOf64 is limitOf for an int64 option (no bound: math.MaxInt64).
func limitOf64(v, def int64) int64 {
	switch {
	case v == 0:
		return def
	case v < 0:
		return math.MaxInt64
	default:
		return v
	}
}

// defaultMaxPDUSize is the MMS PDU size a client proposes when
// MMSOptions.MaxPDUSize is zero.
const defaultMaxPDUSize = 65000

// pduSizeLimiter is implemented by a Transport that carries MMS PDUs up to
// a size: those of transport/iso, whose TSDUs are bounded.
type pduSizeLimiter interface {
	MaxMMSPDU() int
}

// transportPDULimit returns n, or the largest MMS PDU t carries when t
// says and that is smaller, so that neither side proposes or supports a
// PDU size its transport does not carry.
func transportPDULimit(t Transport, n int) int {
	if l, ok := t.(pduSizeLimiter); ok {
		if m := l.MaxMMSPDU(); m > 0 && m < n {
			return m
		}
	}
	return n
}

// ServerMMSOptions configures MMS protocol negotiation parameters for
// the server side of the association.
type ServerMMSOptions struct {
	// MaxPDUSize is the maximum PDU size the server supports.
	// Zero means use the library default (65000).
	MaxPDUSize int

	// MaxOutstandingCalling is proposed during Initiate as the max
	// outstanding requests the server accepts from the client.
	// Zero means 5. The server serves confirmed requests one at a time,
	// so it never has more than one outstanding; a go-mms client keeps
	// to the negotiated value.
	MaxOutstandingCalling int

	// MaxOutstandingCalled is proposed as the max outstanding
	// requests the server can issue. Zero means 5. Negotiated only.
	MaxOutstandingCalled int

	// DataStructureNestingLevel is the maximum nesting depth.
	// Zero means 10.
	DataStructureNestingLevel int
}

func (o *ServerMMSOptions) withDefaults() ServerMMSOptions {
	out := *o
	if out.MaxPDUSize <= 0 {
		out.MaxPDUSize = 65000
	}
	if out.MaxOutstandingCalling <= 0 {
		out.MaxOutstandingCalling = 5
	}
	if out.MaxOutstandingCalled <= 0 {
		out.MaxOutstandingCalled = 5
	}
	if out.DataStructureNestingLevel <= 0 {
		out.DataStructureNestingLevel = 10
	}
	return out
}
