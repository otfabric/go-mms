// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-mms/internal/codec"
	"github.com/otfabric/go-mms/internal/pdu"
)

// Authorizer decides whether the server carries out a confirmed request
// of an established association. It is asked once per request, after the
// checks ISO 9506-2 and the server's own limits make (the request
// decodes, the service is served, MaxOpenFiles and the other limits of
// [ServerOptions]) and before anything of the request is carried out:
// before a [Variable] callback, the [FileProvider], the [JournalProvider],
// the Identify and Status handlers, and before the server reads or
// changes the object model itself (GetNameList, GetVariableAccessAttributes,
// GetDomainAttributes, the named variable list services, the variables a
// Read or Write names). A nil error allows; any other error refuses, and
// nothing of the request is carried out. Set it with
// [ServerOptions.Authorize]; nil asks nothing.
//
// It is a supplemental decision point: the server's own checks come
// first, and it can only refuse what they allow. It grants one request: a
// FileOpen and the FileReads of its file are asked each, and a named
// variable list a peer defined is asked again with every Read or Write
// that names it.
//
// The refusal, ISO 9506-2 clause 7.4 and IEC 61850-8-1 clause 8.1.3.5:
//   - any error: the request is answered with a ServiceError of class
//     access, code object-access-denied;
//   - an error that wraps a [*ServiceError]: with its class, code and
//     optional fields instead;
//   - for Read and Write, an error that wraps a [*DataAccessError] with a
//     valid code: a Read-Response or Write-Response whose every result is
//     that failure, for example [DataAccessErrorObjectAccessDenied];
//   - a decision that panicked: a ServiceError vmd-state
//     vmd-operational-problem, as for a handler that panicked.
//
// The association goes on after a refusal. The error text stays local: it
// is logged and reported in [SecurityEvent], and is not sent.
//
// It runs on a goroutine of its own, one call at a time per association,
// and the association's [Server.Serve] waits for it at most
// [ServerOptions.AuthorizeTimeout] (5s by default; no value waits without
// a bound): while it runs, that association's next request waits and the
// other associations go on. ctx carries the association
// ([ServerConnFromContext], [InvokeIDFromContext]); its deadline is the
// AuthorizeTimeout, and it also ends when Serve's context ends, when
// [Server.Shutdown] stops waiting for the request (cause
// [ErrServerClosed]) and when the association is aborted
// ([ServerConn.Abort], cause [ErrServerConnClosed]) or ends. A decision that does not let the request start: an error; a
// panic; a call of runtime.Goexit, which ends the association
// ([ErrCallbackExited]); a nil returned after Shutdown started, after
// the association was aborted ([ServerConn.Abort]) or after ctx ended
// ([ErrDecisionEnded]); and no decision within the bound
// ([ErrDecisionTimedOut]). A call that has not returned at the bound, or
// when ctx ends first, is abandoned: the request is refused and answered
// at once, the call is counted in [Server.AuthorizerStats],
// [Server.Abandoned] and [Server.AbandonedRunning], it holds one place of
// [ServerOptions.MaxAssociations] until it returns (also after its
// association ended), the association's further requests are refused
// without calling the Authorizer while it runs, and what it returns is
// discarded. Before v1.25.0 the server waited for it until it returned
// or Shutdown's context ended. It must not call Shutdown itself except
// in a new goroutine: Shutdown waits for the request.
//
// It must be safe for concurrent use: the associations call it at the
// same time.
type Authorizer func(ctx context.Context, req AuthorizationRequest) error

// AuthorizationRequest describes a confirmed request for an [Authorizer].
// It is a description: its slices are copies, and changing it changes
// nothing the server does. It holds the objects the request names, not
// the values a Write would write: a policy on values belongs in the
// [Variable]'s Write callback.
type AuthorizationRequest struct {
	// Conn is the association the request arrived on. Its
	// [ServerConn.AuthToken] is what the [Authenticator] returned,
	// [ServerConn.AuthContext] what the Authenticator saw, with each
	// field's kind of identity, and [ServerConn.ID] identifies it.
	Conn *ServerConn
	// Service is the confirmed service, for example [ServiceWrite].
	Service Service
	// InvokeID is the request's invokeID, chosen by the peer.
	InvokeID InvokeID

	// Variables are the variables the request names, in request order:
	// the variables of a Read, a Write or a GetVariableAccessAttributes,
	// and the members of a DefineNamedVariableList. For a Read or Write
	// of a named variable list they are the list's members when the list
	// exists, nil otherwise.
	Variables []ObjectName
	// ListName is the named variable list of a Read or Write that names
	// one, of DefineNamedVariableList and of
	// GetNamedVariableListAttributes; nil otherwise.
	ListName *ObjectName
	// Lists are the lists a DeleteNamedVariableList names (non-nil for
	// its specific form, also when empty).
	Lists []ObjectName

	// ObjectClass, Scope and Domain are GetNameList's objectClass and
	// objectScope. Scope and Domain are also the scope of a
	// DeleteNamedVariableList that deletes all lists of an association
	// ([ObjectScopeAssociation]), a domain or the VMD (Lists nil), and
	// Domain the domain of GetDomainAttributes.
	ObjectClass ObjectClass
	Scope       ObjectScope
	Domain      DomainID

	// Files are the file names of a file service: FileOpen and FileDelete
	// one, FileRename the current and the new name, ObtainFile the source
	// and the destination, FileDirectory the file specification ("" when
	// absent), FileRead and FileClose the name the FRSM was opened with
	// (nil for an FRSM the association does not hold).
	Files []string
	// FRSM is the FRSM ID of FileRead and FileClose.
	FRSM int32

	// Journal is the journal of ReadJournal and InitializeJournal.
	Journal *ObjectName
}

// SecurityEventKind is the kind of a [SecurityEvent].
type SecurityEventKind int

// The kinds of security events.
const (
	// SecurityAssociationAccepted: the AARE that accepts an association
	// was written.
	SecurityAssociationAccepted SecurityEventKind = iota + 1
	// SecurityAssociationRefused: an association attempt ended without
	// an association: a refusal was written to the peer (Err matches
	// [ErrAuthenticationFailed], [ErrLimitReached], [ErrDecisionEnded] or
	// [ErrAssociationFailed]), or the attempt failed or timed out.
	SecurityAssociationRefused
	// SecurityAssociationClosed: an established association ended and
	// [Server.Serve] is returning; Err is nil after an orderly Conclude
	// or Release and the cause otherwise.
	SecurityAssociationClosed
	// SecurityAuthentication: the [Authenticator] decided an association:
	// Err nil accepts; otherwise it refuses (an [*AuthenticationError],
	// [ErrDecisionEnded] for a late accept, [ErrCallbackFailed] for a
	// panic). Reported after the decision and before the AARE is written.
	SecurityAuthentication
	// SecurityDecision: the [Authorizer] decided a request: Err nil
	// allows, any other refuses ([ErrDecisionEnded] for a decision
	// returned too late, [ErrCallbackFailed] for one that panicked,
	// [ErrDecisionTimedOut] for none within
	// [ServerOptions.AuthorizeTimeout]).
	// Reported after the decision and before the request is carried out
	// or answered: it is not the answer, which [Metrics] reports when it
	// is written.
	SecurityDecision
	// SecurityRejected: the server decided to answer a PDU with a Reject
	// (ISO 9506-2 clause 8.6), for example one that does not decode, is
	// larger than the negotiated size or names a service the server does
	// not serve; Err is a [*RejectError]. Reported before the Reject is
	// written.
	SecurityRejected
	// SecurityCallbackExited: an application callback called
	// runtime.Goexit on the goroutine of Serve; the association ended and
	// its transport was closed. Service and InvokeID name the request in
	// progress, if any. Err matches [ErrCallbackExited].
	SecurityCallbackExited
)

// String returns the kind's name, for example "decision".
func (k SecurityEventKind) String() string {
	switch k {
	case SecurityAssociationAccepted:
		return "association-accepted"
	case SecurityAssociationRefused:
		return "association-refused"
	case SecurityAssociationClosed:
		return "association-closed"
	case SecurityAuthentication:
		return "authentication"
	case SecurityDecision:
		return "decision"
	case SecurityRejected:
		return "rejected"
	case SecurityCallbackExited:
		return "callback-exited"
	default:
		return fmt.Sprintf("SecurityEventKind(%d)", int(k))
	}
}

// SecurityEvent is a security-relevant fact the server detected at the
// MMS layer. It names the stage its kind documents and no later one: a
// decision is not an answer written, and an accepted association is not
// a request served. Set the observer with [ServerOptions.SecurityEvents].
type SecurityEvent struct {
	Kind SecurityEventKind
	// AssociationID identifies the [Server.Serve] the event belongs to,
	// as [ServerConn.ID]: from 1, unique in the process. It is a key to
	// join events, not a metric label.
	AssociationID uint64
	// RemoteAddr is the peer's network address when the transport
	// implements [RemoteAddrTransport], otherwise "". It is an address,
	// not an authentication.
	RemoteAddr string
	// Service and InvokeID identify the request of a SecurityDecision, a
	// SecurityRejected with an invokeID and a SecurityCallbackExited
	// during a request; HasInvokeID says whether they are set.
	Service     Service
	InvokeID    InvokeID
	HasInvokeID bool
	// Err is the reason of a refusal, a rejection or a failure; nil for
	// an acceptance or an allowed request.
	Err error
}

// associationIDs numbers the Serve calls of the process.
var associationIDs atomic.Uint64

// ID identifies the association: the [Server.Serve] call that created
// it, from 1, unique in the process for its lifetime. [SecurityEvent],
// [ConnectionEvent] and [RequestEvent] carry it as AssociationID. Since
// v1.13.0.
func (sc *ServerConn) ID() uint64 {
	return sc.id
}

// AuthContext returns a copy of what the [Authenticator] saw for this
// association, or what it would have seen when none is configured,
// without the password: Mechanism, MechanismOID, CallingApplication and
// CalledApplication are claimed by the peer, RemoteAddr is a network
// address, and PeerCertificate is verified cryptographically only when
// PeerCertificateVerified is true. Whether a password or a certificate
// was accepted is the Authenticator's decision, which [ServerConn.AuthToken]
// carries. Since v1.13.0.
func (sc *ServerConn) AuthContext() *AuthContext {
	if sc.authCtx == nil {
		return &AuthContext{}
	}
	return sc.authCtx.withoutPassword()
}

// withoutPassword returns a deep copy of a without the password.
func (a *AuthContext) withoutPassword() *AuthContext {
	cp := *a
	cp.Password = nil
	cp.MechanismOID = copyOID(a.MechanismOID)
	cp.CallingApplication = copyAppRef(a.CallingApplication)
	cp.CalledApplication = copyAppRef(a.CalledApplication)
	return &cp
}

// InvokeIDFromContext returns the invokeID of the confirmed request a
// server handler, callback, provider or [Authorizer] was called for, from
// the ctx it was given. It reports false outside a request, also for a
// ctx kept after the call returned: a goroutine the callback starts
// copies the value first. Since v1.13.0.
func InvokeIDFromContext(ctx context.Context) (InvokeID, bool) {
	sc := serverConnFromCtx(ctx)
	if sc == nil {
		return 0, false
	}
	v := sc.current.Load()
	if v == 0 {
		return 0, false
	}
	return InvokeID(uint32(v)), true
}

// inRequest is the flag of ServerConn.current for a request in progress.
const inRequest = 1 << 32

func copyAppRef(r *ApplicationReference) *ApplicationReference {
	if r == nil {
		return nil
	}
	cp := &ApplicationReference{APTitle: copyOID(r.APTitle)}
	if r.AEQualifier != nil {
		v := *r.AEQualifier
		cp.AEQualifier = &v
	}
	return cp
}

// observeConn reports e for the association of sc to
// ServerOptions.SecurityEvents. A panic in it is logged and changes
// nothing.
func (s *Server) observeConn(sc *ServerConn, e SecurityEvent) {
	if s.securityEvents == nil {
		return
	}
	e.AssociationID, e.RemoteAddr = sc.id, sc.remote
	// On the events lane: no goroutine of the server waits for it.
	s.events.Put(func() { _ = guard(s.logger, "SecurityEvents", func() { s.securityEvents(e) }) })
}

// authorize asks the Authorizer about req and returns nil when it allows,
// otherwise the reason. Without an Authorizer it returns nil and builds
// nothing: fill is called only when one is set.
func (s *Server) authorize(ctx context.Context, svc Service, fill func(*AuthorizationRequest)) error {
	if s.authorizer == nil {
		return nil
	}
	sc := serverConnFromCtx(ctx)
	req := AuthorizationRequest{Conn: sc, Service: svc}
	invokeID, hasInvokeID := InvokeIDFromContext(ctx)
	req.InvokeID = invokeID
	if fill != nil {
		fill(&req)
	}
	var reason error
	if sc.authorizerPending() {
		s.authNotCalled.Add(1)
		reason = &decisionTimeoutError{bound: s.authorizeTimeout, notCalled: true}
	} else {
		reason = s.callAuthorizer(ctx, sc, req)
	}
	if reason == nil && (ctx.Err() != nil || s.isShutdown() || (sc != nil && sc.aborted.Load())) {
		reason = ErrDecisionEnded
	}
	if sc != nil {
		s.observeConn(sc, SecurityEvent{Kind: SecurityDecision, Service: svc, InvokeID: invokeID, HasInvokeID: hasInvokeID, Err: reason})
	}
	if reason != nil {
		s.logger.Info("mms: request refused by the authorizer", "service", svc.String(), "invoke_id", invokeID, "error", reason)
	}
	return reason
}

// refusal returns the error that answers a request the Authorizer
// refused for reason.
func refusal(reason error) error {
	if errors.Is(reason, ErrCallbackFailed) {
		return fmt.Errorf("%w: %w", reason, errOperationalProblem)
	}
	if _, ok := errors.AsType[*ServiceError](reason); ok {
		return reason
	}
	return fmt.Errorf("mms: refused by the authorizer: %w: %w", reason, errAccessDenied)
}

// accessRefusal returns the wire DataAccessError code that answers every
// variable of a Read or Write the Authorizer refused for reason, and
// false when the request is refused with a ServiceError instead.
func accessRefusal(reason error) (int, bool) {
	if errors.Is(reason, ErrCallbackFailed) {
		return 0, false
	}
	dae, ok := errors.AsType[*DataAccessError](reason)
	if !ok {
		return 0, false
	}
	wire, err := encodeDataAccessError(dae.Code)
	if err != nil {
		return 0, false
	}
	return wire, true
}

func objectNameOf(wn pdu.ObjectNameWire) ObjectName {
	return ObjectName{Scope: ObjectScope(wn.Scope), Domain: DomainID(wn.DomainID), ItemID: ItemID(wn.ItemID)}
}

func objectNamePtr(wn *pdu.ObjectNameWire) *ObjectName {
	if wn == nil {
		return nil
	}
	n := objectNameOf(*wn)
	return &n
}

func variableNames(specs []pdu.VariableSpecWire) []ObjectName {
	if specs == nil {
		return nil
	}
	names := make([]ObjectName, len(specs))
	for i, sp := range specs {
		names[i] = objectNameOf(sp.Name)
	}
	return names
}

// pendingRequest is the confirmed request an association is serving,
// from the handler's start until its answer is written; Serve's goroutine
// owns it.
type pendingRequest struct {
	active   bool
	svc      Service
	invokeID InvokeID
	start    time.Time
	err      error
}

// beginRequest records the request the handler serves.
func (sc *ServerConn) beginRequest(svc Service, invokeID codec.InvokeID) {
	sc.pending = pendingRequest{active: true, svc: svc, invokeID: InvokeID(invokeID), start: time.Now()}
	sc.current.Store(inRequest | uint64(invokeID))
}

// endRequest returns the request in progress and forgets it.
func (sc *ServerConn) endRequest() pendingRequest {
	p := sc.pending
	sc.pending = pendingRequest{}
	sc.current.Store(0)
	return p
}

// responded is serverconn's MMSOptions.Responded for sc: it reports the
// request whose answer was written (or failed) to Metrics.
func (s *Server) responded(sc *ServerConn, logger *slog.Logger) func(codec.InvokeID, error) {
	return func(_ codec.InvokeID, writeErr error) {
		p := sc.endRequest()
		if !p.active {
			return
		}
		err := p.err
		if writeErr != nil {
			err = errors.Join(err, writeErr)
		}
		elapsed := time.Since(p.start)
		svc := s.reportedService(p.svc)
		if err != nil {
			logger.Debug("mms: request failed", "service", svc.String(), "invoke_id", p.invokeID, "duration", elapsed, "error", err)
		} else {
			logger.Debug("mms: request", "service", svc.String(), "invoke_id", p.invokeID, "duration", elapsed)
		}
		s.metrics.ObserveRequest(RequestEvent{Role: RoleServer, Service: svc, InvokeID: p.invokeID, Duration: elapsed, Err: err, AssociationID: sc.id})
	}
}

// reportedService returns the Service a request event and its log line
// carry for svc: ServiceUnknown for the services v1.13.0 named when
// ServerOptions.LegacyServiceUnknown is set, otherwise svc. Security
// events and the Authorizer use svc itself.
func (s *Server) reportedService(svc Service) Service {
	if s.legacyUnknown && (svc == ServiceInitializeJournal || svc == ServiceGetDomainAttributes) {
		return ServiceUnknown
	}
	return svc
}

// rejected is serverconn's MMSOptions.Rejected for sc.
func (s *Server) rejected(sc *ServerConn) func(codec.InvokeID, bool, int, int) {
	return func(invokeID codec.InvokeID, hasInvokeID bool, rejectType, reason int) {
		if s.securityEvents == nil {
			return
		}
		e := SecurityEvent{Kind: SecurityRejected, Err: &RejectError{Type: RejectType(rejectType), Reason: reason, InvokeID: InvokeID(invokeID), HasInvokeID: hasInvokeID}}
		if p := sc.pending; p.active && hasInvokeID && p.invokeID == InvokeID(invokeID) {
			e.Service = p.svc
		}
		if hasInvokeID {
			e.InvokeID, e.HasInvokeID = InvokeID(invokeID), true
		}
		s.observeConn(sc, e)
	}
}

// callbackExited is what Serve does when its goroutine ends without
// Serve returning: an application callback called runtime.Goexit. The
// deferred functions of Serve have released the slot and the association;
// this closes the transport and reports the end.
func (s *Server) callbackExited(sc *ServerConn, conn Transport, logger *slog.Logger) {
	if sc.conn != nil {
		// On a goroutine of its own, waited for at most a second and
		// counted when it has not returned then.
		_ = sc.conn.Close()
	} else {
		_ = conn.Close()
	}
	err := classify(fmt.Errorf("mms: serve: %w", errCallbackExited), ErrClosed)
	logger.Error("mms: a callback called runtime.Goexit; association ended", "error", err)
	p := sc.endRequest()
	e := SecurityEvent{Kind: SecurityCallbackExited, Err: err}
	if p.active {
		e.Service, e.InvokeID, e.HasInvokeID = p.svc, p.invokeID, true
		s.metrics.ObserveRequest(RequestEvent{Role: RoleServer, Service: s.reportedService(p.svc), InvokeID: p.invokeID, Duration: time.Since(p.start), Err: err, AssociationID: sc.id})
	}
	s.observeConn(sc, e)
	if sc.established {
		s.metrics.ObserveConnection(ConnectionEvent{Role: RoleServer, State: ConnectionClosed, RemoteAddr: sc.remote, Err: err, AssociationID: sc.id})
		s.observeConn(sc, SecurityEvent{Kind: SecurityAssociationClosed, Err: err})
		return
	}
	s.metrics.ObserveConnection(ConnectionEvent{Role: RoleServer, State: ConnectionRejected, RemoteAddr: sc.remote, Err: err, AssociationID: sc.id})
	s.observeConn(sc, SecurityEvent{Kind: SecurityAssociationRefused, Err: err})
}

// errCallbackExited is the error of a callback that called runtime.Goexit.
var errCallbackExited = fmt.Errorf("%w: %w", ErrCallbackExited, ErrCallbackFailed)
