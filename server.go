// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"encoding/asn1"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-mms/internal/lane"

	"github.com/otfabric/go-mms/internal/acse"
	"github.com/otfabric/go-mms/internal/asn1util"
	"github.com/otfabric/go-mms/internal/berutil"
	"github.com/otfabric/go-mms/internal/codec"
	"github.com/otfabric/go-mms/internal/pdu"
	"github.com/otfabric/go-mms/internal/serverconn"
	"github.com/otfabric/go-mms/internal/servermodel"
)

// ConfirmedErrorPDU service-error constants.
//
// These are used in ConfirmedErrorPDU responses. They are conceptually
// separate from per-variable DataAccessErrorCode values even though some
// numeric values may coincide. This separation is deliberate to keep the
// confirmed-service error domain and per-variable access-error domain
// independent.
const (
	serviceErrorClassService = int(ErrorClassService)
	serviceErrorClassAccess  = int(ErrorClassAccess)

	// Confirmed service-error codes within their class.
	// Access-class codes match the mms-extended.asn1 AccessError ENUMERATED:
	//   other(0), objectaccessunsupported(1), objectnonexistent(2),
	//   objectaccessdenied(3), objectinvalidated(4)
	svcErrOther              = 0 // generic "other"
	svcErrObjectAccessUnsupp = 1 // access: object-access-unsupported
	svcErrObjectNonExistent  = 2 // access: object-non-existent
	svcErrObjectAccessDenied = 3 // access: object-access-denied

	// Service-class codes (ISO 9506-2 clause 7.4.1 service; pdu-size is
	// value 3 of ISO 9506:1990, kept by IEC 61850-8-1 Table 17).
	svcErrPDUSize                  = 3
	svcErrContinuationInvalid      = 4
	svcErrObjectConstraintConflict = 5

	// vmd-state vmd-operational-problem (ISO 9506-2 clause 7.4.1).
	serviceErrorClassVMDState   = int(ErrorClassVMDState)
	svcErrVMDOperationalProblem = 2
)

var (
	// errServiceUnsupported answers a confirmed service this server does
	// not implement, or whose handler or provider is not configured:
	// IEC 61850-8-1 clause 8.1.3.4.1 requires Reject confirmed-requestPDU
	// unrecognized-service with originalInvokeID present (MMS-PDU-02).
	errServiceUnsupported = &serverconn.RejectError{Type: serverconn.RejectConfirmedRequest, Reason: serverconn.ReasonUnrecognizedService}
	// errInvalidRequest answers a request body that cannot be decoded:
	// Reject confirmed-requestPDU invalid-argument (ISO 9506-2 clause 8.6).
	errInvalidRequest = &serverconn.RejectError{Type: serverconn.RejectConfirmedRequest, Reason: serverconn.ReasonInvalidArgument}
	// errMaxRecursion answers a request whose Data nesting exceeds the
	// negotiated dataStructureNestingLevel (ISO 9506-2 clause 8.6
	// confirmed-requestPDU max-recursion-exceeded, MMS-PDU-27).
	errMaxRecursion = &serverconn.RejectError{Type: serverconn.RejectConfirmedRequest, Reason: serverconn.ReasonMaxRecursionExceeded}

	errObjectNonExistent = &serverconn.ServiceError{ErrorClass: serviceErrorClassAccess, ErrorCode: svcErrObjectNonExistent}
	errAccessDenied      = &serverconn.ServiceError{ErrorClass: serviceErrorClassAccess, ErrorCode: svcErrObjectAccessDenied}
	errAccessUnsupported = &serverconn.ServiceError{ErrorClass: serviceErrorClassAccess, ErrorCode: svcErrObjectAccessUnsupp}
	errPDUSize           = &serverconn.ServiceError{ErrorClass: serviceErrorClassService, ErrorCode: svcErrPDUSize}
	// errObjectConstraint answers conflicting GetNameList objectClass and
	// objectScope (IEC 61850-8-1 clause 8.1.3.4.2.4, Table 15).
	errObjectConstraint    = &serverconn.ServiceError{ErrorClass: serviceErrorClassService, ErrorCode: svcErrObjectConstraintConflict}
	errContinuationInvalid = &serverconn.ServiceError{ErrorClass: serviceErrorClassService, ErrorCode: svcErrContinuationInvalid}
	// errOperationalProblem answers a request whose handler, callback or
	// provider did not return normally.
	errOperationalProblem = &serverconn.ServiceError{ErrorClass: serviceErrorClassVMDState, ErrorCode: svcErrVMDOperationalProblem}
)

// Per-variable data-access error codes for Read/Write result lists.
// These use the public DataAccessErrorCode constants and are independent
// of the ConfirmedErrorPDU service-error codes above.
const (
	wireErrObjectUndefined   = DataAccessErrorObjectUndefined
	wireErrObjectNonExistent = DataAccessErrorObjectNonExistent
	wireErrAccessDenied      = DataAccessErrorObjectAccessDenied
	wireErrTempUnavail       = DataAccessErrorTemporarilyUnavailable
	wireErrTypeInconsistent  = DataAccessErrorTypeInconsistent
)

// callbackErrCode maps an error from a Variable Read or Write callback to
// the wire DataAccessError code: the code of a wrapped [*DataAccessError]
// when it is valid, temporarily-unavailable otherwise.
func callbackErrCode(err error) int {
	if dae, ok := errors.AsType[*DataAccessError](err); ok {
		if wire, encErr := encodeDataAccessError(dae.Code); encErr == nil {
			return wire
		}
	}
	return wireErrCode(wireErrTempUnavail)
}

// wireErrCode converts a DataAccessErrorCode to its validated MMS wire integer.
// It panics on DataAccessErrorNone or any out-of-range code, making accidental
// sentinel serialization a development-time crash rather than a silent wire error.
func wireErrCode(code DataAccessErrorCode) int {
	wire, err := encodeDataAccessError(code)
	if err != nil {
		panic(fmt.Sprintf("mms: server: invalid DataAccessErrorCode in response: %v", err))
	}
	return wire
}

// Server is a generic MMS server that accepts associations and serves
// confirmed MMS services via registered handlers and a variable registry.
//
// Create a Server with [NewServer], register handlers and variables,
// then call [Server.Serve] to handle a single transport connection or
// [Server.ListenAndServe] with a [TransportListener] for an accept loop.
//
// Active server connections can be iterated via [Server.Connections] and
// used to send unconfirmed PDUs such as InformationReport.
type Server struct {
	// invalid is the error of ServerOptions.Validate for the options
	// NewServer was given: Serve and ListenAndServe return it at once.
	invalid error
	// mu guards identifyHandler and statusHandler. It is never held
	// while a handler, callback or provider runs: they may call back
	// into the Server.
	mu              sync.RWMutex
	logger          *slog.Logger
	mmsOpts         ServerMMSOptions
	registry        *servermodel.Registry
	limits          serverLimits
	authenticator   Authenticator
	authorizer      Authorizer
	securityEvents  func(SecurityEvent)
	fileProvider    FileProvider
	journalProvider JournalProvider

	identifyHandler func(context.Context, IdentifyRequest) (*ServerIdentity, error)
	statusHandler   func(context.Context, StatusRequest) (*ServerStatus, error)

	metrics       Metrics
	legacyUnknown bool // request events name two services Unknown (ServerOptions.LegacyServiceUnknown)
	assocTimeout  time.Duration
	assocOpts     serverconn.MMSOptions // association settings beyond mmsOpts

	connsMu   sync.RWMutex
	conns     map[*ServerConn]struct{}
	listeners map[TransportListener]struct{}
	shutdown  bool
	// serving holds every running Serve, from entry to return, with the
	// cancel function of its context; conns only the associated ones.
	serving map[*ServerConn]context.CancelCauseFunc
	// servingChanged is closed, and cleared, when a Serve returns; a
	// waiter makes it.
	servingChanged chan struct{}
	// associations counts the places of ServerOptions.MaxAssociations that
	// are taken: one per connection that holds an association slot or for
	// which an abandoned call of application code still runs, however many
	// (ServerConn.placed). maxAssociations is the option resolved (< 0
	// refuses every association).
	associations    int
	maxAssociations int
	// perSource counts those places per source (ServerConn.source);
	// maxPerSource is ServerOptions.MaxAssociationsPerSource resolved
	// (always positive).
	perSource    map[sourceKey]int
	maxPerSource int

	// abandoned counts the waits for application code that the server
	// gave up (Server.Abandoned); abandonedServes is the number of
	// abandoned Serve calls that have not returned yet (counted once per
	// Serve, ServerConn.abandonedServe).
	abandoned       atomic.Uint64
	abandonedServes atomic.Int64
	// held is the number of abandoned calls of application code that
	// still run (abandonWork); each keeps the place of its connection.
	// stuck is the number of connections with such a call other than the
	// transport's Close; stuckBy counts, per source, those with such a
	// Receive or Send. Guarded by connsMu.
	held    int
	stuck   int
	stuckBy map[sourceKey]int
	// heldCloses is the part of held that are Transport Close calls: while
	// it reaches
	// maxAssociations, ListenAndServe accepts nothing (waitRoom), nor while
	// open, the connections it accepted that are still open (connPlace),
	// is maxOpen; closesChanged, when not nil, is closed when either goes
	// down or Shutdown starts. receiving counts the connections waiting for
	// their association request by source, at most maxReceiving each.
	// Guarded by connsMu.
	heldCloses    int
	closesChanged chan struct{}
	open, maxOpen int
	receiving     map[sourceKey]int
	maxReceiving  int
	// listenerCloses is the number of abandoned listener Close calls that
	// have not returned yet (listenerClose).
	listenerCloses atomic.Int64
	// authorizeTimeout is ServerOptions.AuthorizeTimeout resolved; the
	// auth counters are AuthorizerStats.
	authorizeTimeout        time.Duration
	authAbandoned, authLate atomic.Uint64
	authNotCalled           atomic.Uint64
	authRunning             atomic.Int64
	// serveJoinTimeout is ServerOptions.ServeJoinTimeout.
	serveJoinTimeout time.Duration
	// drainTimeout is ServerOptions.DrainTimeout.
	drainTimeout time.Duration

	// logs carries every record of the server to the application's
	// slog.Handler (logger is built on it): no goroutine of the server,
	// in particular none that holds a MaxAssociations slot or that other
	// work waits for, calls the handler.
	logs lane.Lane

	// events carries the calls of ServerOptions.SecurityEvents, and
	// metricsLane those of ServerOptions.Metrics, for the same reason.
	events      lane.Lane
	metricsLane lane.Lane
}

// ServerConn represents an active server-side MMS association. It can
// be used to send unsolicited PDUs (e.g. InformationReport) to the
// connected client.
//
// A ServerConn is valid for the duration of the [Server.Serve] call
// that created it. After Serve returns, the ServerConn is marked as
// closed and any subsequent [ServerConn.SendInformationReport] calls
// return [ErrServerConnClosed].
type ServerConn struct {
	mu        sync.RWMutex
	closed    bool
	busy      chan struct{} // held while a confirmed request is handled
	remote    string
	conn      *serverconn.Conn
	authToken any
	frsmTable *frsmTable
	source    sourceKey // the source sc is counted against

	// slot is set while the association holds its MaxAssociations slot,
	// placed while the connection holds a place: as long as slot is set or
	// one of its calls, the abandoned calls for it that still run, remains.
	// decisions and transfers are the part of calls that are calls of the
	// Authorizer, and of the transport's Receive or Send. Guarded by
	// Server.connsMu.
	slot, placed                bool
	calls, decisions, transfers int

	id      uint64       // ID(): the number of this Serve call
	authCtx *AuthContext // what the Authenticator saw, without the password
	aborted atomic.Bool  // Abort was called
	// abandonedServe is set when the server stopped waiting for this
	// Serve while it ran (abandonServe); set and read under connsMu.
	abandonedServe bool
	// receiving is set while Serve waits for the AARQ in the transport's
	// Receive; heldReceive when abandonReceive gave that wait up. Both
	// under connsMu.
	receiving   bool
	heldReceive bool
	// endService cancels the context of the association's handlers, with
	// its cause; set before the association is registered.
	endService context.CancelCauseFunc
	// established is set when the association was accepted; pending is
	// the request in progress. Both are owned by Serve's goroutine.
	established bool
	pending     pendingRequest
	// current is inRequest|invokeID while a request is handled, else 0
	// (InvokeIDFromContext).
	current atomic.Uint64
	// authPending is the done channel of an abandoned Authorizer call of
	// this association that may still run; owned by Serve's goroutine.
	authPending <-chan struct{}

	assocNVLs     map[string]*servermodel.NVLEntry
	assocNVLOrder []string

	assocVars     map[string]*servermodel.VarEntry
	assocVarOrder []string
}

// NewServer creates a new MMS server with the given options.
//
// Options that [ServerOptions.Validate] refuses are kept as that error:
// the server then never serves, and [Server.Serve] and
// [Server.ListenAndServe] return the error, matching
// [ErrInvalidArgument], before they read or accept anything. Call
// Validate first to check the options where they are built.
func NewServer(opts ServerOptions) *Server {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(discardHandler{})
	}
	assocTimeout := opts.AssociationTimeout
	if assocTimeout <= 0 {
		assocTimeout = defaultAssociationTimeout
	}
	logger = logger.With("role", RoleServer.String())
	s := &Server{
		logger:           logger,
		mmsOpts:          opts.MMS.withDefaults(),
		registry:         servermodel.NewRegistry(),
		limits:           opts.limits(),
		maxAssociations:  limitOrDefault(opts.MaxAssociations, defaultMaxAssociations),
		authenticator:    opts.Authenticate,
		authorizer:       opts.Authorize,
		securityEvents:   opts.SecurityEvents,
		fileProvider:     opts.FileProvider,
		journalProvider:  opts.JournalProvider,
		metrics:          guardMetrics(opts.Metrics, logger),
		legacyUnknown:    opts.LegacyServiceUnknown,
		serveJoinTimeout: serveJoinTimeout(opts.ServeJoinTimeout),
		drainTimeout:     serveJoinTimeout(opts.DrainTimeout),
		authorizeTimeout: authorizeTimeout(opts.AuthorizeTimeout),
		assocTimeout:     assocTimeout,
		assocOpts: serverconn.MMSOptions{
			ServicesSupportedCalled: servicesSupportedCalled(opts.FileProvider != nil, opts.JournalProvider != nil),
			ParameterCBB:            serverconn.DefaultParameterCBB,
			ReleaseTimeout:          opts.ReleaseTimeout,
			WriteTimeout:            opts.WriteTimeout,
			IdleTimeout:             opts.IdleTimeout,
			RespondingAPTitle:       append(APTitle(nil), opts.RespondingAPTitle...),
			RespondingAEQualifier:   opts.RespondingAEQualifier,
		},
		conns:        make(map[*ServerConn]struct{}),
		perSource:    make(map[sourceKey]int),
		stuckBy:      make(map[sourceKey]int),
		receiving:    make(map[sourceKey]int),
		maxPerSource: perSourceOrDefault(opts.MaxAssociationsPerSource, limitOrDefault(opts.MaxAssociations, defaultMaxAssociations)),
		listeners:    make(map[TransportListener]struct{}),
		serving:      make(map[*ServerConn]context.CancelCauseFunc),
	}
	s.maxOpen = max(0, s.maxAssociations) + openHeadroom(s.maxAssociations)
	s.maxReceiving = receivingPerSource(s.maxAssociations, s.maxPerSource)
	s.invalid = opts.Validate()
	if opts.Logger != nil {
		s.logger = slog.New(lane.NewHandler(logger.Handler(), &s.logs))
	}
	if opts.Metrics != nil {
		s.metrics = laneMetrics{m: guardMetrics(opts.Metrics, s.logger), lane: &s.metricsLane}
	}
	return s
}

// HandleIdentify registers a handler for the MMS Identify service. It may
// be called while the server serves, also from a handler or callback.
func (s *Server) HandleIdentify(h func(context.Context, IdentifyRequest) (*ServerIdentity, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identifyHandler = h
}

// HandleStatus registers a handler for the MMS Status service. It may be
// called while the server serves, also from a handler or callback.
func (s *Server) HandleStatus(h func(context.Context, StatusRequest) (*ServerStatus, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statusHandler = h
}

// RegisterDomain adds a domain to the server's MMS object model.
func (s *Server) RegisterDomain(name string) error {
	if err := validateIdentifier("domain", name); err != nil {
		return invalidArgf("mms: register domain: %w", err)
	}
	return s.registry.RegisterDomain(name)
}

// RegisterVariable adds a named variable to the server's MMS object model.
// The variable's domain (if domain-scoped) must already be registered.
// The TypeSpec is validated at registration time; unsupported type
// specifications are rejected early rather than at request time.
//
// For association-scoped variables, use [ServerConn.RegisterVariable]
// instead — association-scope variables are per-connection and cannot
// be registered on the shared server model.
func (s *Server) RegisterVariable(v Variable) error {
	if err := validateObjectName(v.Name); err != nil {
		return invalidArgf("mms: register variable: %w", err)
	}
	if v.Name.Scope == ObjectScopeAssociation {
		return invalidArgf("mms: register variable %q: use ServerConn.RegisterVariable for association-scope variables", v.Name.ItemID)
	}
	if _, err := typeSpecToWire(v.TypeSpec); err != nil {
		return invalidArgf("mms: register variable %q: invalid type spec: %w", v.Name.ItemID, err)
	}
	entry := &servermodel.VarEntry{
		Domain:    string(v.Name.Domain),
		ItemID:    string(v.Name.ItemID),
		Scope:     int(v.Name.Scope),
		Deletable: v.Deletable,
		TypeSpec:  v.TypeSpec,
		ReadFunc:  v.Read,
		WriteFunc: v.Write,
	}
	return s.registry.RegisterVariable(entry)
}

// SetVariableRead replaces the read handler of a previously registered
// domain-scoped variable. This is intended for post-registration
// configuration, such as installing control-model-specific read handlers
// on CO attributes after the server model has been fully built.
//
// Returns an error if no domain-scoped variable with the given domain
// and itemID exists. It may be called while the server serves: a Read
// uses the handler set before the request looked the variable up.
func (s *Server) SetVariableRead(domain, itemID string, fn func(context.Context) (*Value, error)) error {
	if !s.registry.SetVariableRead(int(ObjectScopeDomain), domain, itemID, fn) {
		return invalidArgf("mms: SetVariableRead: variable %s/%s not found", domain, itemID)
	}
	return nil
}

// RegisterNamedVariableList adds a static named variable list to the
// server's MMS object model. The list's domain (if domain-scoped) must
// already be registered via [Server.RegisterDomain].
func (s *Server) RegisterNamedVariableList(nvl NamedVariableList) error {
	if err := validateObjectName(nvl.Name); err != nil {
		return invalidArgf("mms: register NVL: %w", err)
	}
	if len(nvl.Variables) == 0 {
		return invalidArgf("mms: register NVL %q: no variables", nvl.Name.ItemID)
	}

	vars := make([]servermodel.NVLVariable, len(nvl.Variables))
	for i, v := range nvl.Variables {
		if err := validateObjectName(v.Name); err != nil {
			return invalidArgf("mms: register NVL %q: variable [%d]: %w", nvl.Name.ItemID, i, err)
		}
		nv := servermodel.NVLVariable{
			Scope:    int(v.Name.Scope),
			DomainID: string(v.Name.Domain),
			ItemID:   string(v.Name.ItemID),
		}
		for _, sel := range v.AlternateAccess {
			sm := servermodel.AccessSelectorModel{
				Component: sel.Component,
			}
			if sel.Index != nil {
				sm.HasIndex = true
				sm.Index = *sel.Index
			}
			if sel.IndexRange != nil {
				sm.IndexRange = &servermodel.IndexRangeModel{
					LowIndex:         sel.IndexRange.Start,
					NumberOfElements: sel.IndexRange.Count,
				}
			}
			nv.AlternateAccess = append(nv.AlternateAccess, sm)
		}
		vars[i] = nv
	}

	entry := &servermodel.NVLEntry{
		Domain:    string(nvl.Name.Domain),
		ItemID:    string(nvl.Name.ItemID),
		Scope:     int(nvl.Name.Scope),
		Deletable: nvl.Deletable,
		Variables: vars,
	}
	return s.registry.DefineNVL(entry)
}

// Serve handles a single MMS association over the provided transport.
// It performs the ISO handshake, then enters a request/response loop
// until the client concludes, releases or disconnects, or an error
// occurs. Serve returns nil after an orderly Conclude or Release.
//
// The corresponding [ServerConn] is registered for the duration of
// Serve and can be obtained via [Server.Connections].
//
// The caller owns the transport, with five exceptions in which Serve
// closes it to unblock a pending read or write: ctx is cancelled (Serve
// then returns an error matching ctx.Err()), the association is not
// established within [ServerOptions.AssociationTimeout],
// [Server.Shutdown] aborts the association, a write fails or is cut
// by [ServerOptions.WriteTimeout] (Serve then returns an error matching
// context.DeadlineExceeded), or an application callback Serve called
// ended its goroutine with runtime.Goexit (Serve then does not return:
// the event and the close are reported with [ErrCallbackExited]).
// [Server.ListenAndServe] closes every accepted transport when its
// Serve returns.
//
// Serve blocks until the connection is complete. For serving multiple
// connections, call Serve in a goroutine per accepted transport.
//
// A Server whose options [ServerOptions.Validate] refuses serves
// nothing: Serve returns that error at once, without reading from or
// writing to conn, and leaves conn to the caller.
func (s *Server) Serve(ctx context.Context, conn Transport) error {
	if s.invalid != nil {
		return s.invalid
	}
	sc, logger := s.newServerConn(conn, nil)
	return s.serveConn(ctx, conn, sc, logger)
}

// newServerConn returns the ServerConn of a connection to serve and its
// logger. A panic of a custom Transport's RemoteAddr is recovered: the
// connection then has no remote address. place is the one ListenAndServe
// took for conn, nil without.
func (s *Server) newServerConn(conn Transport, place *connPlace) (*ServerConn, *slog.Logger) {
	returned := false
	var remote string
	defer func() {
		if !returned {
			// A method of the transport called runtime.Goexit: the
			// connection is closed as at the end of an association.
			gone := &ServerConn{source: sourceKeyOf(remote)}
			_ = serverconn.New(conn, s.logger, nil, serverconn.MMSOptions{Abandon: s.abandonCall(gone), AbandonClose: s.abandonClose(gone, place)}).Close()
		}
	}()
	_ = guard(s.logger, "Transport.RemoteAddr", func() { remote = remoteAddrOf(conn) })
	logger := s.logger
	if remote != "" {
		logger = logger.With("remote_addr", remote)
	}
	sc := &ServerConn{busy: make(chan struct{}, 1), remote: remote, source: sourceKeyOf(remote), frsmTable: newFRSMTable(), id: associationIDs.Add(1)}
	connOpts := s.assocOpts
	connOpts.MaxPDUSize = s.mmsOpts.MaxPDUSize
	_ = guard(logger, "Transport.MaxMMSPDU", func() { connOpts.MaxPDUSize = transportPDULimit(conn, s.mmsOpts.MaxPDUSize) })
	connOpts.MaxOutstandingCalling = s.mmsOpts.MaxOutstandingCalling
	connOpts.MaxOutstandingCalled = s.mmsOpts.MaxOutstandingCalled
	connOpts.DataStructureNestingLevel = s.mmsOpts.DataStructureNestingLevel
	connOpts.Responded = s.responded(sc, logger)
	connOpts.Rejected = s.rejected(sc)
	connOpts.Abandon = s.abandonCall(sc)
	connOpts.AbandonClose = s.abandonClose(sc, place)
	connOpts.Panicked = func(method string, value any) error {
		return callbackFailed(logger, "Transport."+method, value)
	}
	sc.conn = serverconn.New(conn, logger, s.handler(sc, logger), connOpts)
	returned = true
	return sc, logger
}

// serveConn serves conn, whose ServerConn is sc.
func (s *Server) serveConn(ctx context.Context, conn Transport, sc *ServerConn, logger *slog.Logger) error {
	// A callback on this goroutine that calls runtime.Goexit ends it
	// without Serve returning: the deferred functions of serve release
	// the slot and the association, and callbackExited closes the
	// transport and reports the end.
	returned := false
	defer func() {
		if !returned {
			s.callbackExited(sc, logger)
		}
	}()
	err := s.serve(ctx, conn, sc, logger)
	returned = true
	return err
}

func (s *Server) serve(ctx context.Context, conn Transport, sc *ServerConn, logger *slog.Logger) error {
	remote := sc.remote
	// Shutdown cancels the context of a Serve that is not associated yet,
	// with the cause ErrServerClosed, and waits for every Serve to return.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if !s.trackServe(sc, cancel) {
		return ErrServerClosed
	}
	defer s.untrackServe(sc)
	defer s.releaseSlot(sc)

	c := sc.conn

	// Cancelling ctx closes the transport so a blocked Receive returns.
	stopOnCancel := context.AfterFunc(ctx, c.StartClose)
	defer stopOnCancel()

	authToken, err := s.associate(ctx, conn, sc, logger)
	if err != nil {
		if cause := context.Cause(ctx); errors.Is(cause, ErrServerClosed) {
			err = errors.Join(ErrServerClosed, err)
		} else if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		s.releaseSlot(sc)
		logger.Info("mms: association failed", "error", err)
		s.metrics.ObserveConnection(ConnectionEvent{Role: RoleServer, State: ConnectionRejected, RemoteAddr: remote, Err: err, AssociationID: sc.id})
		s.observeConn(sc, SecurityEvent{Kind: SecurityAssociationRefused, Err: err})
		return err
	}
	sc.authToken = authToken

	// The handlers' context ends when the association ends, Shutdown
	// stops waiting for it, or Abort is called.
	svcCtx, endService := context.WithCancelCause(context.WithValue(ctx, serverConnCtxKey{}, sc))
	defer endService(nil)
	sc.endService = endService

	if err := s.registerConn(sc); err != nil {
		_ = sc.Abort(ctx)
		s.metrics.ObserveConnection(ConnectionEvent{Role: RoleServer, State: ConnectionRejected, RemoteAddr: remote, Err: err, AssociationID: sc.id})
		s.observeConn(sc, SecurityEvent{Kind: SecurityAssociationRefused, Err: err})
		return err
	}
	sc.established = true
	logger.Info("mms: association established")
	s.metrics.ObserveConnection(ConnectionEvent{Role: RoleServer, State: ConnectionEstablished, RemoteAddr: remote, AssociationID: sc.id})
	s.observeConn(sc, SecurityEvent{Kind: SecurityAssociationAccepted})
	// Deferred apart, so that the association is unregistered even when a
	// FileProvider.Close at its end calls runtime.Goexit. The handles are
	// closed first.
	defer s.unregisterConn(sc)
	if s.fileProvider != nil {
		defer sc.frsmTable.closeAll(logger, s.fileProvider)
	}

	err = c.Serve(svcCtx)
	// The association has ended. The FileProvider closes its handles in
	// its place, so that a source whose handles close slowly stays within
	// its share; the place is given back before the application is told
	// (log, Metrics, SecurityEvents).
	if s.fileProvider != nil {
		sc.frsmTable.closeAll(logger, s.fileProvider)
	}
	s.releaseSlot(sc)
	if err != nil {
		err = classify(fmt.Errorf("mms: serve: %w", err), ErrClosed)
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		if errors.Is(err, serverconn.ErrIdle) {
			logger.Info("mms: association idle", "idle_timeout", s.assocOpts.IdleTimeout)
		}
		logger.Info("mms: association ended", "error", err)
	} else {
		logger.Info("mms: association ended")
	}
	s.metrics.ObserveConnection(ConnectionEvent{Role: RoleServer, State: ConnectionClosed, RemoteAddr: remote, Err: err, AssociationID: sc.id})
	s.observeConn(sc, SecurityEvent{Kind: SecurityAssociationClosed, Err: err})
	return err
}

// defaultAssociationTimeout is used when ServerOptions.AssociationTimeout
// is zero.
const defaultAssociationTimeout = 30 * time.Second

// associate receives the AARQ, runs the authenticator and sends the AARE,
// bounded by the association timeout. On timeout the transport is closed.
// An association beyond ServerOptions.MaxAssociations is refused before
// the authenticator runs.
func (s *Server) associate(ctx context.Context, conn Transport, sc *ServerConn, logger *slog.Logger) (any, error) {
	c := sc.conn
	actx, cancel := context.WithTimeout(ctx, s.assocTimeout)
	defer cancel()
	stop := context.AfterFunc(actx, c.StartClose)
	defer stop()

	if limit, value := s.placesHeld(sc.source); limit != "" {
		logger.Warn("mms: limit reached", "limit", limit, "max", value, "held_calls", s.heldWork())
		limErr := fmt.Errorf("mms: association refused: calls of application code that did not return hold every place of ServerOptions.%s (%d)", limit, value)
		return nil, classify(limErr, ErrAssociationFailed, ErrLimitReached)
	}
	authInfo, err := s.receiveAssociation(actx, sc, logger)
	if err != nil {
		if deadlinePassed(actx) && !errors.Is(err, context.DeadlineExceeded) {
			err = errors.Join(context.DeadlineExceeded, err)
		}
		return nil, classify(fmt.Errorf("mms: receive association: %w", err), ErrAssociationFailed)
	}

	if limit, value := s.takeSlot(sc); limit != "" {
		logger.Warn("mms: limit reached", "limit", limit, "max", value)
		limErr := fmt.Errorf("mms: association refused by ServerOptions.%s (%d)", limit, value)
		return nil, classify(errors.Join(limErr, c.RejectAssociationLimit(actx)), ErrAssociationFailed, ErrLimitReached)
	}

	var authCtx *AuthContext
	if cbErr := guard(logger, "Transport.TLSConnectionState or RemoteAddr", func() { authCtx = s.buildAuthContext(conn, authInfo, calledApplication(c)) }); cbErr != nil {
		// What the peer proved is unknown: refused.
		s.releaseSlot(sc)
		_ = c.RejectAssociation(actx, authRejectDiagnostic(authInfo))
		return nil, classify(cbErr, ErrAssociationFailed)
	}
	var authToken any
	if s.authenticator != nil {
		var result AuthResult
		var authErr error
		// An Authenticator that has not returned at the association
		// timeout is abandoned then, counted; its peer was disconnected
		// and a late accept refuses.
		stopMiss := context.AfterFunc(actx, func() {
			if errors.Is(actx.Err(), context.DeadlineExceeded) && s.abandonServe(sc) {
				logger.Warn("mms: authenticator did not return within the association timeout", "association_timeout", s.assocTimeout)
			}
		})
		// The error is rendered inside the guard: its Error method is
		// application code too, and panics for a typed nil pointer.
		var authText string
		cbErr := guard(logger, "Authenticator", func() {
			if result, authErr = s.authenticator(actx, authCtx); authErr != nil {
				authText = authErr.Error()
			}
		})
		stopMiss()
		if cbErr != nil {
			authErr, authText = cbErr, cbErr.Error()
		}
		var reason error
		switch {
		case authErr != nil:
			logger.Warn("mms: authenticator error", "error", authText)
			reason = classify(&AuthenticationError{Reason: authText}, kindsOf(cbErr)...)
		case !result.Accept:
			logger.Warn("mms: authentication rejected")
			reason = &AuthenticationError{Reason: "authenticator rejected"}
		case actx.Err() != nil || s.isShutdown():
			// An accept after the association timeout or Shutdown refuses.
			logger.Warn("mms: authenticator accepted after the association ended", "error", context.Cause(actx))
			reason = classify(&AuthenticationError{Reason: ErrDecisionEnded.Error()}, ErrDecisionEnded)
		}
		if reason != nil {
			// A refused peer holds no slot while it is told.
			s.releaseSlot(sc)
		}
		s.observeConn(sc, SecurityEvent{Kind: SecurityAuthentication, Err: reason})
		if reason != nil {
			_ = c.RejectAssociation(actx, authRejectDiagnostic(authInfo))
			return nil, reason
		}
		authToken = result.Token
	}
	sc.authCtx = authCtx.withoutPassword()

	if err := c.AcceptAssociation(actx); err != nil {
		return nil, classify(fmt.Errorf("mms: accept association: %w", err), ErrAssociationFailed)
	}
	return authToken, nil
}

// deadlinePassed reports whether ctx ended by its deadline, including a
// deadline that has passed before ctx's timer fired (a transport deadline
// taken from ctx can expire first).
func deadlinePassed(ctx context.Context) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	dl, ok := ctx.Deadline()
	return ok && !time.Now().Before(dl)
}

// handler returns the per-connection confirmed-request handler: it
// dispatches the request and maps handler errors to service errors. The
// outcome is reported to the logger and Metrics by responded, after the
// answer was written.
func (s *Server) handler(sc *ServerConn, logger *slog.Logger) serverconn.ServiceHandler {
	return func(ctx context.Context, invokeID codec.InvokeID, serviceTag int, body []byte) (int, bool, []byte, error) {
		sc.busy <- struct{}{}
		defer func() { <-sc.busy }()

		svc := serviceFromTag(serviceTag)
		sc.beginRequest(svc, invokeID)
		// The request is handled when the handler returns, before its
		// answer is written: InvokeIDFromContext reports it no longer.
		defer sc.current.Store(0)
		if err := requestEnded(ctx); err != nil {
			sc.pending.err = err
			return 0, false, nil, err
		}
		respTag, constructed, payload, answer, err := s.dispatchGuarded(ctx, logger, svc, invokeID, serviceTag, body)
		sc.pending.err = err
		return respTag, constructed, payload, answer
	}
}

// requestEnded returns why the association's work has ended, or nil: its
// handler context is done (Shutdown stopped waiting for it, or the
// association ended) or [ServerConn.Abort] was called. Handlers check it
// before each call into application code after the first of a request, so
// that no Variable, provider or Authorizer is called once Shutdown has
// returned or Abort was called.
func requestEnded(ctx context.Context) error {
	if ctx.Err() != nil {
		return fmt.Errorf("mms: association ended during the request: %w", context.Cause(ctx))
	}
	if sc := serverConnFromCtx(ctx); sc != nil && sc.aborted.Load() {
		return fmt.Errorf("mms: association ended during the request: %w", ErrServerConnClosed)
	}
	return nil
}

// dispatchGuarded runs dispatch. A handler, callback or provider that does
// not return normally is logged with its stack, and the request is
// answered with ServiceError vmd-state vmd-operational-problem (ISO 9506-2
// clause 7.4.1); the error matches ErrCallbackFailed. answer is what
// serverconn answers for err: nil without one, otherwise an error of the
// library, so that nothing calls the methods of the handler's error on the
// association's goroutine after the recover ended.
func (s *Server) dispatchGuarded(ctx context.Context, logger *slog.Logger, svc Service, invokeID codec.InvokeID, serviceTag int, body []byte) (respTag int, constructed bool, payload []byte, answer, err error) {
	defer func() {
		if r := recover(); r != nil {
			cbErr := callbackFailed(logger, "handler of "+svc.String(), r, "service", svc.String(), "invoke_id", invokeID)
			respTag, constructed, payload = 0, false, nil
			answer, err = errOperationalProblem, fmt.Errorf("%w: %w", cbErr, errOperationalProblem)
		}
	}()
	respTag, constructed, payload, err = s.dispatch(ctx, invokeID, serviceTag, body)
	// Under the recover: looking for a ServiceError in the handler's error
	// calls its Unwrap and As methods, application code.
	err = toWireServiceError(err)
	return respTag, constructed, payload, wireAnswer(err), err
}

// errObjectAccessUnsupported answers a request whose handler returned an
// error that says nothing of the answer: ServiceError access
// object-access-unsupported.
var errObjectAccessUnsupported = &serverconn.ServiceError{ErrorClass: 7, ErrorCode: 1}

// wireAnswer returns the error of serverconn that err, a result of
// toWireServiceError, holds, on its own.
func wireAnswer(err error) error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*serverconn.RejectError](err); ok {
		return e
	}
	if e, ok := errors.AsType[*serverconn.ServiceError](err); ok {
		return e
	}
	return errObjectAccessUnsupported
}

// kindsOf returns the sentinel kinds of a callback error to add to an
// error that reports it: ErrCallbackFailed when cbErr is not nil.
func kindsOf(cbErr error) []error {
	if cbErr != nil {
		return []error{ErrCallbackFailed}
	}
	return nil
}

// toWireServiceError converts a [*ServiceError] returned by a user
// handler or provider into the ConfirmedErrorPDU it describes. Other
// errors pass through unchanged.
func toWireServiceError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*serverconn.ServiceError](err); ok {
		return err
	}
	if _, ok := errors.AsType[*serverconn.RejectError](err); ok {
		return err
	}
	if se, ok := errors.AsType[*ServiceError](err); ok {
		f := codec.ServiceErrorFields{AdditionalCode: se.AdditionalCode, AdditionalDescription: se.AdditionalDescription}
		if sp := se.ServiceSpecific; sp != nil {
			f.HasSpecific, f.SpecificKind, f.SpecificContent = true, sp.Kind, sp.Raw
			if sp.HasValue && sp.Raw == nil {
				f.SpecificContent = berutil.EncodeInt(sp.Value)
			}
		}
		return &serverconn.ServiceError{ErrorClass: int(se.Class), ErrorCode: se.Code, Fields: f}
	}
	return err
}

func (s *Server) buildAuthContext(conn Transport, authInfo acse.AuthInfo, called *ApplicationReference) *AuthContext {
	ac := &AuthContext{CalledApplication: called}

	// TLS peer certificate
	if tt, ok := conn.(TLSTransport); ok {
		if state := tt.TLSConnectionState(); state != nil && len(state.PeerCertificates) > 0 {
			ac.PeerCertificate = state.PeerCertificates[0]
			// crypto/tls fills VerifiedChains only when it verified
			// the client chain (ClientAuth VerifyClientCertIfGiven or
			// RequireAndVerifyClientCert).
			ac.PeerCertificateVerified = len(state.VerifiedChains) > 0
		}
	}

	// Remote address
	if ra, ok := conn.(RemoteAddrTransport); ok {
		ac.RemoteAddr = ra.RemoteAddr()
	}

	// ACSE mechanism and authentication material
	switch authInfo.Mechanism {
	case acse.AuthPassword:
		ac.Mechanism = AuthMechanismACSEPassword
		ac.MechanismOID = copyOID(authInfo.MechanismOID)
		ac.Password = append([]byte(nil), authInfo.Password...)
	case acse.AuthUnknown:
		ac.Mechanism = AuthMechanismUnknown
		ac.MechanismOID = copyOID(authInfo.MechanismOID)
	default:
		if ac.PeerCertificate != nil {
			ac.Mechanism = AuthMechanismTLSCertificate
		} else {
			ac.Mechanism = AuthMechanismNone
		}
	}

	// Calling application reference (defensive copy of all fields)
	if len(authInfo.CallingAPTitle) > 0 {
		var aeq *int
		if authInfo.CallingAEQualifier != nil {
			v := *authInfo.CallingAEQualifier
			aeq = &v
		}
		ac.CallingApplication = &ApplicationReference{
			APTitle:     copyOID(authInfo.CallingAPTitle),
			AEQualifier: aeq,
		}
	}

	return ac
}

// calledApplication returns the called AP-title and AE-qualifier of the
// AARQ c received, nil when it carries no called AP-title.
func calledApplication(c *serverconn.Conn) *ApplicationReference {
	title, aeq := c.CalledApplication()
	if len(title) == 0 {
		return nil
	}
	ref := &ApplicationReference{APTitle: copyOID(title)}
	if aeq != nil {
		v := *aeq
		ref.AEQualifier = &v
	}
	return ref
}

func copyOID(oid asn1.ObjectIdentifier) asn1.ObjectIdentifier {
	if oid == nil {
		return nil
	}
	cp := make(asn1.ObjectIdentifier, len(oid))
	copy(cp, oid)
	return cp
}

func (s *Server) registerConn(sc *ServerConn) error {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	if s.shutdown {
		return ErrServerClosed
	}
	s.conns[sc] = struct{}{}
	return nil
}

// takeSlot takes one of the ServerOptions.MaxAssociations slots for sc,
// also counted for its source. When it cannot, it returns the name of the
// option that refuses it and its value: MaxAssociations when they are all
// taken (always for a negative limit), MaxAssociationsPerSource when its
// source holds that many. An association that ended keeps its place, for
// its source too, while an abandoned call for it runs.
func (s *Server) takeSlot(sc *ServerConn) (limit string, value int) {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	if s.associations >= s.maxAssociations {
		return "MaxAssociations", s.maxAssociations
	}
	if s.perSource[sc.source] >= s.maxPerSource {
		return "MaxAssociationsPerSource", s.maxPerSource
	}
	sc.slot = true
	s.placeLocked(sc)
	return "", 0
}

// placeLocked settles the place of sc after a change of its slot or its
// calls: it is taken with the first of them and given back with the last.
func (s *Server) placeLocked(sc *ServerConn) {
	switch holds := sc.slot || sc.calls > 0; {
	case holds && !sc.placed:
		sc.placed = true
		s.associations++
		s.perSource[sc.source]++
	case !holds && sc.placed:
		sc.placed = false
		s.associations--
		if s.perSource[sc.source]--; s.perSource[sc.source] == 0 {
			delete(s.perSource, sc.source)
		}
	}
}

// heldCall is the kind of an abandoned call of application code.
type heldCall int

const (
	heldDecision heldCall = iota // the Authorizer
	heldTransfer                 // the transport's Receive or Send
	heldClose                    // the transport's Close
)

// callLocked adds n (1 or -1) to the abandoned calls of kind k that run
// for sc.
func (s *Server) callLocked(sc *ServerConn, n int, k heldCall) {
	stuck, transfers := sc.decisions+sc.transfers > 0, sc.transfers > 0
	sc.calls += n
	switch k {
	case heldDecision:
		sc.decisions += n
	case heldTransfer:
		sc.transfers += n
	case heldClose: // keeps the place only
	}
	if (sc.decisions+sc.transfers > 0) != stuck {
		s.stuck += n
	}
	if (sc.transfers > 0) != transfers {
		if s.stuckBy[sc.source] += n; s.stuckBy[sc.source] == 0 {
			delete(s.stuckBy, sc.source)
		}
	}
	s.placeLocked(sc)
}

// sourceKey keys Server.perSource. Every connection is counted against a
// source: the source of its remote address (sourceOf), or the unnamed
// source, which no address shares.
type sourceKey struct {
	host    string
	unnamed bool
}

// sourceKeyOf returns the source a connection with remote address remote
// is counted against.
func sourceKeyOf(remote string) sourceKey {
	if remote == "" {
		return sourceKey{unnamed: true}
	}
	return sourceKey{host: sourceOf(remote)}
}

// sourceOf returns the source of a remote address that associations are
// counted per: an IPv4 address (IPv4-mapped included) on its own, an IPv6
// address by its /64 (ipv6SourceBits), another host as it is; the whole
// address when it has no port.
func sourceOf(remote string) string {
	host := remote
	if h, _, err := net.SplitHostPort(remote); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	ip = ip.WithZone("").Unmap()
	if !ip.Is6() {
		return ip.String()
	}
	p, _ := ip.Prefix(ipv6SourceBits) // an IPv6 address has 128 bits
	return p.String()
}

// ipv6SourceBits is the prefix length that groups IPv6 sources: unicast
// interface identifiers are 64 bits long (RFC 4291 section 2.5.1), so a
// host, and every address it can take, lies in one /64. transport/iso
// groups the peers of a Listener the same way.
const ipv6SourceBits = 64

// perSourceOrDefault resolves ServerOptions.MaxAssociationsPerSource for
// the resolved MaxAssociations total: a value that is not positive means
// defaultMaxAssociationsPerSource, and at most total-1 when total is
// above 1, so that one source never holds every slot; 1 when total is 1
// or less. Validate refuses an explicit share of total or more when total
// is above 1.
func perSourceOrDefault(v, total int) int {
	if v > 0 {
		return v
	}
	if total <= 1 {
		return 1
	}
	return min(defaultMaxAssociationsPerSource, total-1)
}

// releaseSlot gives back the slot sc took, if any. Its place goes with it
// unless an abandoned call for sc still runs.
func (s *Server) releaseSlot(sc *ServerConn) {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	sc.slot = false
	s.placeLocked(sc)
}

func (s *Server) isShutdown() bool {
	s.connsMu.RLock()
	defer s.connsMu.RUnlock()
	return s.shutdown
}

// trackServe records a running Serve; it reports false after Shutdown.
func (s *Server) trackServe(sc *ServerConn, cancel context.CancelCauseFunc) bool {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	if s.shutdown {
		return false
	}
	s.serving[sc] = cancel
	return true
}

func (s *Server) untrackServe(sc *ServerConn) {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	delete(s.serving, sc)
	if sc.abandonedServe {
		s.abandonedServes.Add(-1)
	}
	s.endReceiveLocked(sc)
	if s.servingChanged != nil {
		close(s.servingChanged)
		s.servingChanged = nil
	}
}

// waitServing waits, within ctx, until every Serve has returned except
// that of own (nil for none). When ctx ends first, every Serve still
// running except own's is abandoned, counted (abandonServe).
func (s *Server) waitServing(ctx context.Context, own *ServerConn) {
	for {
		s.connsMu.Lock()
		n := len(s.serving)
		if _, ok := s.serving[own]; ok && own != nil {
			n--
		}
		if n == 0 {
			s.connsMu.Unlock()
			return
		}
		if ctx.Err() != nil {
			for sc := range s.serving {
				if sc != own {
					s.abandonServeLocked(sc)
				}
			}
			s.connsMu.Unlock()
			s.logger.Warn("mms: shutdown stopped waiting for connections", "connections", n, "error", ctx.Err())
			return
		}
		if s.servingChanged == nil {
			s.servingChanged = make(chan struct{})
		}
		changed := s.servingChanged
		s.connsMu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
	}
}

// abandonServe records that the server stopped waiting for the Serve of
// sc while it runs: it is counted once in Abandoned, and in
// AbandonedRunning until it returns. It reports whether it counted it
// now; a Serve that has returned is not counted.
func (s *Server) abandonServe(sc *ServerConn) bool {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	return s.abandonServeLocked(sc)
}

func (s *Server) abandonServeLocked(sc *ServerConn) bool {
	if _, ok := s.serving[sc]; !ok || sc.abandonedServe {
		return false
	}
	sc.abandonedServe = true
	s.abandoned.Add(1)
	s.abandonedServes.Add(1)
	return true
}

// Shutdown stops the server gracefully: it closes the listeners of every
// running [Server.ListenAndServe] (which then return [ErrServerClosed]),
// ends every connection that is not associated yet (its Serve returns an
// error matching [ErrServerClosed]), lets each association finish the
// request it is handling, and then aborts it (ACSE ABRT and transport
// close). MMS has no server-initiated orderly release, so idle
// associations are aborted right away. Shutdown returns when every
// [Server.Serve] has returned.
//
// Each abort, the ABRT and the wait for the transport's Close, takes at
// most a second and ends with Shutdown's bound (below): an association
// still handling a request when the bound ends is closed without an
// ABRT. A custom [Transport]'s Close that has not returned at the end of
// that wait is abandoned, counted in [Server.Abandoned] and
// [Server.AbandonedRunning] until it returns, and Shutdown does not wait
// for it (since v1.26.0; before, each ABRT had a second of its own after
// the bound, and Shutdown waited for the Close without a bound).
//
// Shutdown waits for application code within ctx and at most
// [ServerOptions.DrainTimeout] (default 5s), whichever ends first: no
// context, also one without a deadline, makes it wait longer. When that
// bound ends before all in-flight requests finish, the remaining
// associations are aborted immediately and Shutdown returns the bound's
// error (ctx.Err(), or [context.DeadlineExceeded] when DrainTimeout
// ended it) without waiting further for Serve to return. The context of
// a request still running then is cancelled with cause
// [ErrServerClosed], and the server calls no further Variable, provider
// or Authorizer for it: a multi-variable Write stops before the next
// variable. Its goroutine returns when the application code returns, it
// is counted in [Server.Abandoned] and [Server.AbandonedRunning], and
// the association keeps its MaxAssociations slot until then. So is a
// Serve that is still inside other application code at the bound, such
// as a [FileProvider]'s Close of the handles its association left open
// (since v1.23.0).
//
// Last, Shutdown hands what is queued for the [ServerOptions.Logger],
// [ServerOptions.SecurityEvents] and [ServerOptions.Metrics] to the
// application, within the same bound. What is still queued then is
// discarded, counted in [Server.DroppedLogRecords],
// [Server.DroppedSecurityEvents] and [Server.DroppedMetricsEvents], and a
// call still running is counted in Abandoned and AbandonedRunning until
// it returns. Nothing queued is handed over after Shutdown returned;
// records and events after Shutdown are dropped, counted (since
// v1.23.0). Shutdown's error is that of the wait for the in-flight
// requests: a Shutdown that spent its bound only on one of these calls
// returns nil and counts the call.
//
// The listeners are closed without waiting past that bound: a listener
// whose Close waits for a handshake callback (a connection authorizer or
// a TLS callback of transport/iso) is left to finish it.
//
// A handler, Variable, provider or Authorizer may call Shutdown with the
// context it was given, or one derived from it. Shutdown then does not
// wait for the request it is called from, nor for that association's
// Serve to return: it waits for the other associations as above, then
// aborts the caller's association, whose request gets no response, and
// returns. Called from a handler with another context (such as
// context.Background()), Shutdown cannot tell that it waits for its own
// caller: it waits for that request until the bound ends, then aborts
// the association as above.
//
// Shutdown does not call the application's slog.Handler, Metrics or
// SecurityEvents: they run on goroutines of the server.
// After Shutdown, [Server.Serve] and [Server.ListenAndServe] return
// [ErrServerClosed]. Shutdown is safe to call more than once.
func (s *Server) Shutdown(ctx context.Context) error {
	// The waits for application code are bounded by DrainTimeout too:
	// called from a handler with a context other than its own, Shutdown
	// waits for its own caller, which only the bound ends.
	bound, stop := context.WithTimeout(ctx, s.drainTimeout)
	defer stop()
	s.connsMu.Lock()
	s.shutdown = true
	s.closesChangedLocked()
	lns := make([]TransportListener, 0, len(s.listeners))
	for ln := range s.listeners {
		lns = append(lns, ln)
	}
	// own is the association whose handler calls Shutdown with its
	// context: Shutdown does not wait for its own caller.
	var own *ServerConn
	if sc := serverConnFromCtx(ctx); sc != nil {
		if _, ok := s.conns[sc]; ok {
			own = sc
		}
	}
	conns := make([]*ServerConn, 0, len(s.conns))
	for sc := range s.conns {
		if sc != own {
			conns = append(conns, sc)
		}
	}
	var associating []context.CancelCauseFunc
	for sc, cancel := range s.serving {
		if _, ok := s.conns[sc]; !ok {
			associating = append(associating, cancel)
		}
	}
	s.connsMu.Unlock()

	// A listener's Close can wait for application code (transport/iso
	// waits for its handshake goroutines): each is closed on its own
	// goroutine, waited for below only within ctx.
	lnCloses := make([]*listenerClose, len(lns))
	for i, ln := range lns {
		lnCloses[i] = s.closeListener(ln)
	}
	// Not associated yet: cancelling the context of Serve closes its
	// transport, which ends ReceiveAssociation, and registerConn refuses
	// the association after Shutdown.
	for _, cancel := range associating {
		cancel(ErrServerClosed)
	}

	var wg sync.WaitGroup
	for _, sc := range conns {
		wg.Add(1)
		go func(sc *ServerConn) {
			defer wg.Done()
			select {
			case sc.busy <- struct{}{}:
				defer func() { <-sc.busy }()
			case <-bound.Done():
				// A request is still handled: its context ends now, so
				// the handler calls no further application code.
				s.abandonServe(sc)
				sc.endService(ErrServerClosed)
			}
			abortWithin(sc, bound)
			sc.endService(ErrServerClosed)
		}(sc)
	}
	wg.Wait()
	s.waitServing(bound, own)
	for _, lc := range lnCloses {
		if !waitDone(bound, lc.done) && s.abandonListenerClose(lc) {
			s.logger.Warn("mms: shutdown stopped waiting for a listener to close", "error", bound.Err())
		}
	}
	err := bound.Err()
	if own != nil {
		// The caller's association is aborted last: its handlers' context,
		// which may be ctx, ends now.
		own.endService(ErrServerClosed)
		abortWithin(own, bound)
		conns = append(conns, own)
	}
	s.logger.Info("mms: server shut down", "aborted", len(conns))
	s.stopLanes(bound)
	return err
}

// abortWithin aborts sc for Shutdown within bound: the ABRT and the wait
// for the transport's Close take at most a second, and end with bound. A
// Close that has not returned then is abandoned and counted in Abandoned
// and AbandonedRunning (ServerConn.Abort).
func abortWithin(sc *ServerConn, bound context.Context) {
	abortCtx, cancel := context.WithTimeout(bound, time.Second)
	defer cancel()
	_ = sc.Abort(abortCtx)
}

// stopLanes ends the lanes of the Logger, the SecurityEvents and the
// Metrics, each within bound: what they hold is delivered until then;
// what is still queued at bound is discarded, counted in the lane's
// Dropped counter, and a call still running is abandoned, counted in
// Abandoned and in AbandonedRunning until it returns. Records and events
// of the server after this are dropped, counted.
func (s *Server) stopLanes(bound context.Context) {
	var wg sync.WaitGroup
	for _, l := range []*lane.Lane{&s.logs, &s.events, &s.metricsLane} {
		wg.Go(func() {
			if _, abandoned := l.Stop(bound); abandoned {
				s.abandoned.Add(1)
			}
		})
	}
	wg.Wait()
}

func (s *Server) unregisterConn(sc *ServerConn) {
	sc.mu.Lock()
	sc.closed = true
	sc.mu.Unlock()

	s.connsMu.Lock()
	delete(s.conns, sc)
	s.connsMu.Unlock()
}

// Abandoned returns how many waits for application code the server gave
// up so far. It only grows. It counts:
//   - each [Server.Serve] that [Server.Shutdown] stopped waiting for at
//     its bound: one handling a request, or one still inside other
//     application code, such as a [FileProvider]'s Close of the handles
//     its association left open, or a custom [Transport];
//   - each Serve whose [Authenticator] had not returned at
//     [ServerOptions.AssociationTimeout], counted then (since v1.23.0);
//   - a call of the [ServerOptions.Logger], [ServerOptions.SecurityEvents]
//     or [ServerOptions.Metrics] that Shutdown stopped waiting for
//     (since v1.23.0);
//   - a listener Close that Shutdown stopped waiting for;
//   - each Serve goroutine that [Server.ListenAndServe] left inside
//     application code after [ServerOptions.ServeJoinTimeout];
//   - each call of the [Authorizer] that had not returned at
//     [ServerOptions.AuthorizeTimeout], or when Shutdown or the end of
//     its association ended the wait (since v1.25.0; see
//     [Server.AuthorizerStats]);
//   - each call of a custom [Transport]'s Send that had not returned at
//     the bound of its write ([ServerOptions.WriteTimeout], or the
//     earlier deadline of an unsolicited send, or the 1s of the ABRT of
//     [ServerOptions.IdleTimeout]) (since v1.25.0): the association ends
//     without waiting for it. Since v1.26.0 the Send's context ends 20ms
//     before that bound (or halfway, when less time is left), so a Send
//     that returns when its context ends is not counted;
//   - each Close of a custom Transport by [ServerConn.Abort], Shutdown,
//     an idle abort or a failed write that had not returned when the
//     wait for it ended: the bound of Abort or of Shutdown, and at most
//     1s after the Close started, whether the server waits for it or not
//     (since v1.26.0, before which such a Close outside the idle abort
//     was waited for without a bound); since v1.27.0 also the Close with
//     which ListenAndServe ends every connection;
//   - each Serve whose custom Transport's Receive, waiting for the
//     association request, had not returned 1s after the
//     AssociationTimeout or the end of its context closed the transport
//     (since v1.27.0);
//   - a listener Close that ListenAndServe stopped waiting for at
//     ServeJoinTimeout (since v1.27.0).
//
// Shutdown and the AssociationTimeout count a Serve once between them;
// the join of ListenAndServe is a wait of its own and counts its
// goroutines again, and a Serve that Shutdown stopped waiting for while
// it waited for an Authorizer is counted again when the Authorizer call
// is abandoned. Each abandoned Serve keeps its association's
// MaxAssociations slot until it returns. While an abandoned Authorizer or
// Transport call runs, its connection keeps one place of MaxAssociations
// and of its source's MaxAssociationsPerSource, also after its association
// ended (since v1.28.0; before, each such call held a place of
// MaxAssociations beside its association's, charged to no source). A
// Transport call is counted once, however many waits for it end. While
// Transport Close calls alone hold every place, ListenAndServe accepts no
// connection, and while connections with another such call hold every
// place, a connection is refused before it is read (since v1.27.0); so is
// one of a source whose share is held by connections with a Receive or
// Send that did not return (since v1.28.0). Before v1.23.0, a
// Serve outside a request and the calls on the lanes were not counted.
func (s *Server) Abandoned() uint64 {
	return s.abandoned.Load()
}

// AbandonedRunning returns how many of the Serve calls, lane calls,
// Authorizer calls, Transport calls and (since v1.27.0) listener Close
// calls counted in [Server.Abandoned] are
// still running now; it goes down as each one returns. Since v1.23.0;
// the Authorizer and Transport calls since v1.25.0.
func (s *Server) AbandonedRunning() int {
	n := int(s.abandonedServes.Load()+s.listenerCloses.Load()) + s.heldWork()
	for _, l := range []*lane.Lane{&s.logs, &s.events, &s.metricsLane} {
		n += l.Running()
	}
	return n
}

// DroppedLogRecords returns how many records of the server were not
// handed to [ServerOptions.Logger]: the queue was full, or the handler
// panicked or called runtime.Goexit.
func (s *Server) DroppedLogRecords() uint64 {
	return s.logs.Dropped()
}

// DroppedMetricsEvents returns how many request and connection events
// were not handed to [ServerOptions.Metrics]: the queue was full, or the
// method called runtime.Goexit. Since v1.21.0.
func (s *Server) DroppedMetricsEvents() uint64 {
	return s.metricsLane.Dropped()
}

// DroppedSecurityEvents returns how many events were not handed to
// [ServerOptions.SecurityEvents]: the queue was full, or the function
// called runtime.Goexit. Since v1.20.0.
func (s *Server) DroppedSecurityEvents() uint64 {
	return s.events.Dropped()
}

// Connections returns a snapshot of currently active server connections.
// Each [ServerConn] can be used to send unsolicited PDUs.
func (s *Server) Connections() []*ServerConn {
	s.connsMu.RLock()
	defer s.connsMu.RUnlock()
	result := make([]*ServerConn, 0, len(s.conns))
	for sc := range s.conns {
		result = append(result, sc)
	}
	return result
}

// AuthToken returns the opaque security token stored by the
// [Authenticator] during association establishment. Returns nil if no
// authenticator was configured or the authenticator did not set a token.
//
// Upper layers (e.g. go-iec61850) use this to retrieve the principal
// or session context associated with the authenticated peer.
func (sc *ServerConn) AuthToken() any {
	return sc.authToken
}

func (sc *ServerConn) defineAssocNVL(entry *servermodel.NVLEntry) error {
	return sc.defineAssocNVLLimited(entry, 0)
}

// defineAssocNVLLimited adds an association-scope list; with maxLists > 0
// it returns servermodel.ErrNVLLimit when the association already holds
// maxLists lists.
func (sc *ServerConn) defineAssocNVLLimited(entry *servermodel.NVLEntry, maxLists int) error {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.assocNVLs == nil {
		sc.assocNVLs = make(map[string]*servermodel.NVLEntry)
	}
	if _, exists := sc.assocNVLs[entry.ItemID]; exists {
		return invalidArgf("mms: association NVL %q already defined", entry.ItemID)
	}
	if maxLists > 0 && len(sc.assocNVLs) >= maxLists {
		return servermodel.ErrNVLLimit
	}
	sc.assocNVLs[entry.ItemID] = entry
	sc.assocNVLOrder = servermodel.InsertSorted(sc.assocNVLOrder, entry.ItemID)
	return nil
}

func (sc *ServerConn) lookupAssocNVL(itemID string) (*servermodel.NVLEntry, bool) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	e, ok := sc.assocNVLs[itemID]
	return e, ok
}

func (sc *ServerConn) deleteAssocNVL(itemID string) bool {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	entry, ok := sc.assocNVLs[itemID]
	if !ok || !entry.Deletable {
		return false
	}
	delete(sc.assocNVLs, itemID)
	for i, n := range sc.assocNVLOrder {
		if n == itemID {
			sc.assocNVLOrder = append(sc.assocNVLOrder[:i], sc.assocNVLOrder[i+1:]...)
			break
		}
	}
	return true
}

func (sc *ServerConn) listAssocNVLs(continueAfter string, maxNames int) servermodel.NameListResult {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	if maxNames <= 0 {
		maxNames = 100
	}
	sorted := sc.assocNVLOrder
	start := 0
	if continueAfter != "" {
		for i, name := range sorted {
			if name == continueAfter {
				start = i + 1
				break
			}
		}
	}
	// A copy: the order slice is shifted in place when an entry is added
	// or removed, and the page is read after sc.mu is released.
	remaining := sorted[start:]
	if len(remaining) > maxNames {
		return servermodel.NameListResult{Names: slices.Clone(remaining[:maxNames]), MoreFollows: true}
	}
	return servermodel.NameListResult{Names: slices.Clone(remaining), MoreFollows: false}
}

func (sc *ServerConn) deleteAllAssocNVLs() (matched, deleted int) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, entry := range sc.assocNVLs {
		matched++
		if entry.Deletable {
			deleted++
		}
	}
	if deleted > 0 {
		sc.assocNVLs = make(map[string]*servermodel.NVLEntry)
		sc.assocNVLOrder = nil
	}
	return matched, deleted
}

// RegisterVariable adds an association-scoped variable to this
// connection. Association-scope variables are visible only to this
// client and are automatically discarded when the connection closes.
//
// This is typically called from an [Authenticator] or connection setup
// callback after the association is established. The variable is
// readable/writable via the standard MMS Read/Write services using
// [ObjectScopeAssociation] addressing.
func (sc *ServerConn) RegisterVariable(v Variable) error {
	if v.Name.ItemID == "" {
		return invalidArgf("mms: register association variable: empty ItemID")
	}
	entry := &servermodel.VarEntry{
		ItemID:    string(v.Name.ItemID),
		Scope:     int(ObjectScopeAssociation),
		Deletable: v.Deletable,
		TypeSpec:  v.TypeSpec,
		ReadFunc:  v.Read,
		WriteFunc: v.Write,
	}
	return sc.registerAssocVar(entry)
}

func (sc *ServerConn) registerAssocVar(entry *servermodel.VarEntry) error {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.assocVars == nil {
		sc.assocVars = make(map[string]*servermodel.VarEntry)
	}
	if _, exists := sc.assocVars[entry.ItemID]; exists {
		return invalidArgf("mms: association variable %q already defined", entry.ItemID)
	}
	sc.assocVars[entry.ItemID] = entry
	sc.assocVarOrder = servermodel.InsertSorted(sc.assocVarOrder, entry.ItemID)
	return nil
}

func (sc *ServerConn) lookupAssocVar(itemID string) (*servermodel.VarEntry, bool) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	e, ok := sc.assocVars[itemID]
	return e, ok
}

func (sc *ServerConn) listAssocVars(continueAfter string, maxNames int) servermodel.NameListResult {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	if maxNames <= 0 {
		maxNames = 100
	}
	sorted := sc.assocVarOrder
	start := 0
	if continueAfter != "" {
		for i, name := range sorted {
			if name == continueAfter {
				start = i + 1
				break
			}
		}
	}
	// A copy: the order slice is shifted in place when an entry is added
	// or removed, and the page is read after sc.mu is released.
	remaining := sorted[start:]
	if len(remaining) > maxNames {
		return servermodel.NameListResult{Names: slices.Clone(remaining[:maxNames]), MoreFollows: true}
	}
	return servermodel.NameListResult{Names: slices.Clone(remaining), MoreFollows: false}
}

// Abort sends a protocol-level MMS Abort PDU (ACSE ABRT wrapped in a
// Session ABORT SPDU) to the connected client and closes the connection.
// The send is best-effort: the connection is closed even if it fails.
// Returns [ErrServerConnClosed] if the connection was already closed.
//
// The transport's Close runs on a goroutine of its own, and nothing is
// written once it started. Abort waits for it until ctx ends and at most
// 1s after it started (since v1.26.0; before, without a bound): a Close
// that has not returned then is abandoned, counted in [Server.Abandoned]
// and [Server.AbandonedRunning] until it returns, and Abort returns an
// error matching the bound's error, [context.DeadlineExceeded] for the
// second. With ctx ended before the wait, Abort does not wait; the Close
// is counted when it has not returned 1s after it started.
func (sc *ServerConn) Abort(ctx context.Context) error {
	sc.mu.RLock()
	if sc.closed {
		sc.mu.RUnlock()
		return ErrServerConnClosed
	}
	sc.mu.RUnlock()
	// From here no handler of the association calls further application
	// code (requestEnded), and the handlers' context ends after the
	// association is closed.
	sc.aborted.Store(true)

	// Close even if the send is stuck behind a slow peer.
	stop := context.AfterFunc(ctx, sc.conn.StartClose)
	sendErr := sc.conn.SendAbort(ctx)
	stop()
	// The transport's Close runs on a goroutine of its own; nothing is
	// written after it started.
	sc.conn.StartClose()
	if sc.endService != nil {
		sc.endService(ErrServerConnClosed)
	}
	closeErr := sc.conn.CloseWithin(ctx)
	if sendErr != nil {
		return sendErr
	}
	return closeErr
}

// SendUnsolicitedStatus sends an UnsolicitedStatus unconfirmed PDU to
// the connected client. This provides the client with VMD status
// without a preceding Status request.
// Returns [ErrServerConnClosed] if the connection has been closed.
// The earlier of the deadline of ctx and [ServerOptions.WriteTimeout]
// bounds the write. A send that cannot start before ctx ends is skipped
// and the association stays up; a write that fails, or that the bound
// cuts, ends the association.
func (sc *ServerConn) SendUnsolicitedStatus(ctx context.Context, status ServerStatus) error {
	sc.mu.RLock()
	if sc.closed {
		sc.mu.RUnlock()
		return ErrServerConnClosed
	}
	sc.mu.RUnlock()

	mmsPdu, err := pdu.MarshalUnsolicitedStatus(int(status.Logical), int(status.Physical))
	if err != nil {
		return invalidArgf("mms: marshal unsolicited status: %w", err)
	}
	return sc.conn.SendUnconfirmed(ctx, mmsPdu)
}

// SendInformationReport sends an InformationReport to a specific
// connected client. Returns [ErrServerConnClosed] if the connection
// has been closed. The earlier of the deadline of ctx and
// [ServerOptions.WriteTimeout] bounds the write. A send that cannot start
// before ctx ends is skipped and the association stays up; a write that
// fails, or that the bound cuts, ends the association.
func (sc *ServerConn) SendInformationReport(ctx context.Context, req *InformationReportRequest) error {
	sc.mu.RLock()
	if sc.closed {
		sc.mu.RUnlock()
		return ErrServerConnClosed
	}
	sc.mu.RUnlock()

	wire, err := infoReportRequestToWire(req)
	if err != nil {
		return invalidArgf("mms: marshal info report: %w", err)
	}
	mmsPdu, err := pdu.MarshalInformationReport(wire)
	if err != nil {
		return invalidArgf("mms: marshal info report PDU: %w", err)
	}
	return sc.conn.SendUnconfirmed(ctx, mmsPdu)
}

// Broadcast sends an InformationReport to all currently connected clients.
// Errors from individual connections are logged but do not stop delivery
// to remaining connections.
func (s *Server) Broadcast(ctx context.Context, req *InformationReportRequest) error {
	wire, err := infoReportRequestToWire(req)
	if err != nil {
		return invalidArgf("mms: marshal info report: %w", err)
	}
	mmsPdu, err := pdu.MarshalInformationReport(wire)
	if err != nil {
		return invalidArgf("mms: marshal info report PDU: %w", err)
	}

	s.connsMu.RLock()
	snapshot := make([]*ServerConn, 0, len(s.conns))
	for sc := range s.conns {
		snapshot = append(snapshot, sc)
	}
	s.connsMu.RUnlock()

	var firstErr error
	for _, sc := range snapshot {
		sc.mu.RLock()
		closed := sc.closed
		sc.mu.RUnlock()
		if closed {
			continue
		}
		if err := sc.conn.SendUnconfirmed(ctx, mmsPdu); err != nil {
			s.logger.Warn("mms: broadcast send failed", "remote_addr", sc.remote, "error", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func infoReportRequestToWire(req *InformationReportRequest) (*pdu.InformationReportWire, error) {
	if req == nil {
		return nil, invalidArgf("nil InformationReportRequest")
	}

	hasListName := req.ListName != nil
	hasVars := len(req.Variables) > 0

	switch {
	case hasListName && hasVars:
		return nil, invalidArgf("InformationReportRequest: ListName and Variables are mutually exclusive")
	case !hasListName && !hasVars:
		return nil, invalidArgf("InformationReportRequest: one of ListName or Variables is required")
	case !hasListName && len(req.Variables) != len(req.Values):
		return nil, invalidArgf("InformationReportRequest: len(Variables)=%d != len(Values)=%d", len(req.Variables), len(req.Values))
	}

	if len(req.Values) == 0 {
		return nil, invalidArgf("InformationReportRequest: at least one Value is required")
	}

	wire := &pdu.InformationReportWire{}

	if hasListName {
		wn := objectNameToWire(*req.ListName)
		wire.ListName = &wn
	}

	for _, v := range req.Variables {
		wire.Variables = append(wire.Variables, objectNameToWire(v))
	}

	for i, val := range req.Values {
		dv, err := valueToDataValue(val)
		if err != nil {
			return nil, invalidArgf("value [%d]: %w", i, err)
		}
		wire.Values = append(wire.Values, dv)
	}

	return wire, nil
}

// ListenAndServe accepts connections from the given listener and serves
// each one in a new goroutine. It blocks until the context is cancelled
// or the listener returns a fatal (non-temporary) error.
//
// Ownership:
//   - ListenAndServe takes ownership of the listener and closes it on
//     return. The caller must not close the listener separately.
//   - Each accepted transport is closed automatically when its Serve
//     goroutine finishes: once, on a goroutine of its own, waited for at
//     most 1s and then counted ([Server.Abandoned]), holding a place of
//     [ServerOptions.MaxAssociations] until it returns. While such calls
//     hold every place, no connection is accepted (since v1.27.0).
//   - At most MaxAssociations connections and 16 to 128 more (as many as
//     MaxAssociations within those) are open, from Accept until the
//     transport's Close returned; at that bound none is accepted until one
//     ends (since v1.27.0).
//
// A panic of a [Transport] method ends that connection, logged, with an
// error matching [ErrCallbackFailed] (since v1.27.0; before, it ended the
// process).
//
// Each accepted connection is handled by [Server.Serve] in its own
// goroutine. Connection-level serve errors are logged but do not stop
// the accept loop. Temporary accept errors (e.g. transient network
// issues) are retried after a delay that starts at 5ms, doubles up to
// 1s and starts again after a successful Accept; they are logged at
// Warn at most once per second, with the number of errors not logged
// since. An error matching [net.ErrClosed] and other fatal accept
// errors stop the server: the connections it accepted are ended as by a
// cancelled ctx.
//
// ListenAndServe returns when every Serve goroutine it started has
// returned; after a [Server.Shutdown], when Shutdown has ended them. It
// waits at most [ServerOptions.ServeJoinTimeout] (5s by default) for a
// Serve goroutine still inside application code (a handler, Variable or
// provider that does not return) and for the listener's Close (since
// v1.27.0), and then returns without them, counted.
//
// A Server whose options [ServerOptions.Validate] refuses accepts
// nothing: ListenAndServe closes ln and returns that error at once.
func (s *Server) ListenAndServe(ctx context.Context, ln TransportListener) error {
	if s.invalid != nil {
		// Nothing is accepted; ln is closed as when the server is shut
		// down.
		s.closeUnserved(ln)
		return s.invalid
	}
	s.connsMu.Lock()
	if s.shutdown {
		s.connsMu.Unlock()
		s.closeUnserved(ln)
		return ErrServerClosed
	}
	s.listeners[ln] = struct{}{}
	s.connsMu.Unlock()

	// Deferred in this order: the listener's Close is started first, then
	// the connection goroutines and that Close are waited for.
	connCtx, cancelConns := context.WithCancel(ctx)
	defer cancelConns()
	var conns serveSet
	var lnClose *listenerClose
	defer func() { s.joinServes(&conns, lnClose) }()
	defer func() {
		s.connsMu.Lock()
		delete(s.listeners, ln)
		s.connsMu.Unlock()
		lnClose = s.closeListener(ln)
	}()

	s.logger.Info("mms: server listening", "addr", ln.Addr().String())
	var retry acceptRetry
	for {
		s.waitRoom(ctx)
		conn, err := ln.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if s.isShutdown() {
				return ErrServerClosed
			}
			if isTemporary(err) && !errors.Is(err, net.ErrClosed) {
				if !retry.wait(ctx, s.logger, err) {
					return ctx.Err()
				}
				continue
			}
			cancelConns()
			return fmt.Errorf("mms: accept: %w", err)
		}
		retry.reset()

		place := s.openConn()
		conns.start(func() {
			defer s.leave(place)
			sc, logger := s.newServerConn(conn, place)
			// Waited for at most a second, then counted, holding a place
			// of MaxAssociations until it returns.
			defer func() { _ = sc.conn.Close() }()
			// serveConn logs and reports the outcome itself.
			_ = s.serveConn(connCtx, conn, sc, logger)
		})
	}
}

// acceptRetry is the delay after a temporary accept error of
// ListenAndServe and the rate limit of its log line.
type acceptRetry struct {
	delay      time.Duration
	lastLog    time.Time
	suppressed int
}

const (
	acceptRetryMin   = 5 * time.Millisecond
	acceptRetryMax   = time.Second
	acceptLogPerSpan = time.Second
)

// wait logs err, rate-limited, and waits the next delay; it reports false
// when ctx ended first.
func (r *acceptRetry) wait(ctx context.Context, logger *slog.Logger, err error) bool {
	r.delay = min(max(2*r.delay, acceptRetryMin), acceptRetryMax)
	now := time.Now()
	if r.lastLog.IsZero() || now.Sub(r.lastLog) >= acceptLogPerSpan {
		logger.Warn("mms: temporary accept error, retrying", "error", err, "delay", r.delay, "suppressed", r.suppressed)
		r.lastLog = now
		r.suppressed = 0
	} else {
		r.suppressed++
	}
	t := time.NewTimer(r.delay)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// reset starts the delay again after a successful Accept.
func (r *acceptRetry) reset() { r.delay = 0 }

// serveSet counts the Serve goroutines of one ListenAndServe and tells
// when the last has returned after the accept loop stopped. It needs no
// goroutine of its own to wait.
type serveSet struct {
	mu      sync.Mutex
	running int
	stopped bool
	done    chan struct{}
}

func (w *serveSet) start(fn func()) {
	w.mu.Lock()
	w.running++
	w.mu.Unlock()
	go func() {
		defer w.finish()
		fn()
	}()
}

func (w *serveSet) finish() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running--
	if w.stopped && w.running == 0 {
		close(w.done)
	}
}

// stop marks the accept loop stopped; it returns a channel closed when
// every Serve goroutine has returned, and how many still run.
func (w *serveSet) stop() (<-chan struct{}, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	w.done = make(chan struct{})
	if w.running == 0 {
		close(w.done)
	}
	return w.done, w.running
}

// defaultServeJoinTimeout is ServerOptions.ServeJoinTimeout when it is
// not positive: the handlers' context is done when the join starts, so a
// callback that watches it returns long before.
const defaultServeJoinTimeout = 5 * time.Second

func serveJoinTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return defaultServeJoinTimeout
	}
	return d
}

// joinServes waits for the Serve goroutines of a ListenAndServe whose
// accept loop has stopped, at most ServerOptions.ServeJoinTimeout, and
// then it counts and logs the goroutines that still run (they are inside
// application code: each keeps its association's MaxAssociations slot
// until it returns). Within the same bound it waits for the listener's
// Close, counted and logged when it has not returned.
func (s *Server) joinServes(w *serveSet, lc *listenerClose) {
	done, _ := w.stop()
	bound, cancel := context.WithTimeout(context.Background(), s.serveJoinTimeout)
	defer cancel()
	defer func() {
		if lc != nil && !waitDone(bound, lc.done) && s.abandonListenerClose(lc) {
			s.logger.Warn("mms: ListenAndServe stopped waiting for its listener to close", "timeout", s.serveJoinTimeout)
		}
	}()
	select {
	case <-done:
	case <-bound.Done():
		w.mu.Lock()
		n := w.running
		w.mu.Unlock()
		if n > 0 {
			s.abandoned.Add(uint64(n))
			s.logger.Warn("mms: ListenAndServe stopped waiting for connections inside application code", "connections", n, "timeout", s.serveJoinTimeout)
		}
	}
}

func isTemporary(err error) bool {
	type temporary interface{ Temporary() bool }
	var t temporary
	if errors.As(err, &t) {
		return t.Temporary()
	}
	return false
}

// dispatch routes a confirmed service request to the appropriate handler.
// serviceTag is the CHOICE tag number from the confirmed request PDU.
func (s *Server) dispatch(ctx context.Context, invokeID codec.InvokeID, serviceTag int, serviceBody []byte) (int, bool, []byte, error) {
	switch serviceTag {
	case asn1util.TagNumIdentify:
		return s.handleIdentify(ctx)
	case asn1util.TagNumStatus:
		return s.handleStatus(ctx, serviceBody)
	case asn1util.TagNumGetNameList:
		return s.handleGetNameList(ctx, serviceBody)
	case asn1util.TagNumGetVariableAccessAttributes:
		return s.handleGetVarAccess(ctx, serviceBody)
	case asn1util.TagNumRead:
		return s.handleRead(ctx, serviceBody)
	case asn1util.TagNumWrite:
		return s.handleWrite(ctx, serviceBody)
	case asn1util.TagNumDefineNamedVariableList:
		return s.handleDefineNVL(ctx, serviceBody)
	case asn1util.TagNumGetNamedVariableListAttrs:
		return s.handleGetNVLAttrs(ctx, serviceBody)
	case asn1util.TagNumDeleteNamedVariableList:
		return s.handleDeleteNVL(ctx, serviceBody)
	case asn1util.TagNumFileOpen:
		return s.handleFileOpen(ctx, serviceBody)
	case asn1util.TagNumFileRead:
		return s.handleFileRead(ctx, serviceBody)
	case asn1util.TagNumFileClose:
		return s.handleFileClose(ctx, serviceBody)
	case asn1util.TagNumFileRename:
		return s.handleFileRename(ctx, serviceBody)
	case asn1util.TagNumFileDelete:
		return s.handleFileDelete(ctx, serviceBody)
	case asn1util.TagNumFileDirectory:
		return s.handleFileDirectory(ctx, serviceBody)
	case asn1util.TagNumObtainFile:
		return s.handleObtainFile(ctx, serviceBody)
	case asn1util.TagNumReadJournal:
		return s.handleReadJournal(ctx, serviceBody)
	case asn1util.TagNumInitializeJournal:
		return s.handleInitializeJournal(ctx, serviceBody)
	case asn1util.TagNumGetDomainAttributes:
		return s.handleGetDomainAttributes(ctx, serviceBody)
	default:
		// IEC 61850-8-1 clause 8.1.3.4.1: Reject unrecognized-service.
		return 0, false, nil, errServiceUnsupported
	}
}

// --- GetDomainAttributes ---

// handleGetDomainAttributes answers GetDomainAttributes (ISO 9506-2
// clause 11.13), which IEC 61850-8-1 Table 111 (c14) makes mandatory for
// a server with logical devices. A registered domain is reported as a
// static one: no capabilities, state ready, not deletable, sharable, no
// program invocations and no upload in progress (MMS-PDU-30).
func (s *Server) handleGetDomainAttributes(ctx context.Context, body []byte) (int, bool, []byte, error) {
	name, err := pdu.UnmarshalGetDomainAttributesRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}
	if reason := s.authorize(ctx, ServiceGetDomainAttributes, func(r *AuthorizationRequest) {
		r.Domain = DomainID(name)
	}); reason != nil {
		return 0, false, nil, refusal(reason)
	}
	if !s.registry.HasDomain(name) {
		return 0, false, nil, errObjectNonExistent
	}
	return asn1util.TagNumGetDomainAttributes, true, pdu.MarshalGetDomainAttributesResponse(pdu.DomainStateReady, false, true), nil
}

// --- Identify ---

func (s *Server) handleIdentify(ctx context.Context) (int, bool, []byte, error) {
	s.mu.RLock()
	h := s.identifyHandler
	s.mu.RUnlock()
	if h == nil {
		return 0, false, nil, errServiceUnsupported
	}
	if reason := s.authorize(ctx, ServiceIdentify, nil); reason != nil {
		return 0, false, nil, refusal(reason)
	}
	result, err := h(ctx, IdentifyRequest{})
	if err != nil {
		return 0, false, nil, err
	}

	payload, err := pdu.MarshalIdentifyResponse(result.Vendor, result.Model, result.Revision)
	if err != nil {
		return 0, false, nil, fmt.Errorf("marshal identify response: %w", err)
	}
	return asn1util.TagNumIdentify, true, payload, nil
}

// --- Status ---

//nolint:unparam // TagNumStatus is 0; signature required by dispatch pattern
func (s *Server) handleStatus(ctx context.Context, body []byte) (int, bool, []byte, error) {
	s.mu.RLock()
	h := s.statusHandler
	s.mu.RUnlock()
	if h == nil {
		return 0, false, nil, errServiceUnsupported
	}
	if len(body) != 1 {
		return 0, false, nil, errInvalidRequest
	}
	if reason := s.authorize(ctx, ServiceStatus, nil); reason != nil {
		return 0, false, nil, refusal(reason)
	}
	req := StatusRequest{ExtendedDerivation: body[0] != 0}
	result, err := h(ctx, req)
	if err != nil {
		return 0, false, nil, err
	}

	payload, err := pdu.MarshalStatusResponse(int(result.Logical), int(result.Physical))
	if err != nil {
		return 0, false, nil, fmt.Errorf("marshal status response: %w", err)
	}
	return asn1util.TagNumStatus, true, payload, nil
}

// --- GetNameList ---

// handleGetNameList serves the GetNameList service.
//
// Served combinations:
//
//	ObjectClassDomain            + ScopeVMD         → list domains
//	ObjectClassNamedVariable     + ScopeDomain/VMD/AA → list variables
//	ObjectClassNamedVariableList + ScopeDomain/VMD/AA → list NVLs
//	ObjectClassJournal           + ScopeDomain      → list journals (JournalProvider)
//
// IEC 61850-8-1 clause 8.1.3.4.2.4: the conflicting combinations of
// Table 15 (domain+domainSpecific, journal+aaSpecific, domain+aaSpecific)
// get service/object-constraint-conflict, a missing domain with
// domainSpecific scope gets access/object-non-existent, and every other
// well-formed request without matching objects gets an empty list with
// moreFollows FALSE (MMS-PDU-08).
func (s *Server) handleGetNameList(ctx context.Context, body []byte) (int, bool, []byte, error) {
	req, err := pdu.UnmarshalGetNameListRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}

	switch {
	case req.ObjectClass == int(ObjectClassDomain) && req.Scope != pdu.ScopeVMD,
		req.ObjectClass == int(ObjectClassJournal) && req.Scope == pdu.ScopeAssociation:
		return 0, false, nil, errObjectConstraint
	}
	if reason := s.authorize(ctx, ServiceGetNameList, func(r *AuthorizationRequest) {
		r.ObjectClass, r.Scope, r.Domain = ObjectClass(req.ObjectClass), ObjectScope(req.Scope), DomainID(req.DomainID)
	}); reason != nil {
		return 0, false, nil, refusal(reason)
	}

	// Journal names come from the JournalProvider, not the registry; the
	// provider decides which domains hold journals.
	if req.ObjectClass == int(ObjectClassJournal) && req.Scope == pdu.ScopeDomain && s.journalProvider != nil {
		return s.handleGetNameListJournal(ctx, req)
	}

	if req.Scope == pdu.ScopeDomain && !s.registry.HasDomain(req.DomainID) {
		return 0, false, nil, errObjectNonExistent
	}

	var result servermodel.NameListResult
	sc, _ := ctx.Value(serverConnCtxKey{}).(*ServerConn)
	switch {
	case req.ObjectClass == int(ObjectClassDomain) && req.Scope == pdu.ScopeVMD:
		result = s.registry.ListDomains(req.ContinueAfter, 0)
	case req.ObjectClass == int(ObjectClassNamedVariable) && req.Scope == pdu.ScopeDomain:
		result = s.registry.ListDomainVariables(req.DomainID, req.ContinueAfter, 0)
	case req.ObjectClass == int(ObjectClassNamedVariable) && req.Scope == pdu.ScopeVMD:
		result = s.registry.ListVMDVariables(req.ContinueAfter, 0)
	case req.ObjectClass == int(ObjectClassNamedVariableList) && req.Scope == pdu.ScopeDomain:
		result = s.registry.ListDomainNVLs(req.DomainID, req.ContinueAfter, 0)
	case req.ObjectClass == int(ObjectClassNamedVariableList) && req.Scope == pdu.ScopeVMD:
		result = s.registry.ListVMDNVLs(req.ContinueAfter, 0)
	case req.ObjectClass == int(ObjectClassNamedVariableList) && req.Scope == pdu.ScopeAssociation && sc != nil:
		result = sc.listAssocNVLs(req.ContinueAfter, 0)
	case req.ObjectClass == int(ObjectClassNamedVariable) && req.Scope == pdu.ScopeAssociation && sc != nil:
		result = sc.listAssocVars(req.ContinueAfter, 0)
	default:
		// No objects of this class in this scope: empty list.
	}

	respBytes, err := fitList(len(result.Names), s.responseBudget(ctx), func(k int, truncated bool) ([]byte, error) {
		return pdu.MarshalGetNameListResponse(result.Names[:k], truncated || result.MoreFollows)
	})
	if err != nil {
		if errors.Is(err, errResponseTooLarge) {
			return 0, false, nil, err
		}
		return 0, false, nil, fmt.Errorf("marshal getnamelist response: %w", err)
	}
	return asn1util.TagNumGetNameList, true, respBytes, nil
}

func (s *Server) handleGetNameListJournal(ctx context.Context, req *pdu.GetNameListRequest) (int, bool, []byte, error) {
	if s.journalProvider == nil {
		return 0, false, nil, errServiceUnsupported
	}

	names, err := s.journalProvider.ListJournals(ctx, req.DomainID)
	if err != nil {
		return 0, false, nil, journalError(err)
	}

	if req.ContinueAfter != "" {
		found := false
		for i, n := range names {
			if n == req.ContinueAfter {
				names = names[i+1:]
				found = true
				break
			}
		}
		if !found {
			// continueAfter names no journal (ISO 9506-2 clause 7.4.1
			// service continuation-invalid).
			return 0, false, nil, errContinuationInvalid
		}
	}

	respBytes, err := fitList(len(names), s.responseBudget(ctx), func(k int, truncated bool) ([]byte, error) {
		return pdu.MarshalGetNameListResponse(names[:k], truncated)
	})
	if err != nil {
		if errors.Is(err, errResponseTooLarge) {
			return 0, false, nil, err
		}
		return 0, false, nil, fmt.Errorf("marshal getnamelist response: %w", err)
	}
	return asn1util.TagNumGetNameList, true, respBytes, nil
}

// --- GetVariableAccessAttributes ---

func (s *Server) handleGetVarAccess(ctx context.Context, body []byte) (int, bool, []byte, error) {
	wireName, err := pdu.UnmarshalGetVarAccessRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}
	if reason := s.authorize(ctx, ServiceGetVariableAccessAttributes, func(r *AuthorizationRequest) {
		r.Variables = []ObjectName{objectNameOf(wireName)}
	}); reason != nil {
		return 0, false, nil, refusal(reason)
	}

	entry, ok := s.lookupVariable(ctx, wireName.Scope, wireName.DomainID, wireName.ItemID)
	if !ok {
		return 0, false, nil, errObjectNonExistent
	}

	ts, ok := entry.TypeSpec.(TypeSpec)
	if !ok {
		return 0, false, nil, errAccessDenied
	}

	wireTS, err := typeSpecToWire(ts)
	// A named type cannot be sent as the TypeDescription of the response
	// (ISO 9506-2 clause 14.9.2) and the server keeps no type definitions
	// to expand it from: access/object-access-unsupported (MMS-PDU-17).
	if err != nil || wireTS.TypeName != nil {
		return 0, false, nil, errAccessUnsupported
	}
	respBytes, err := pdu.MarshalGetVarAccessResponse(entry.Deletable, wireTS)
	if err != nil {
		return 0, false, nil, fmt.Errorf("marshal getvaraccess response: %w", err)
	}
	return asn1util.TagNumGetVariableAccessAttributes, true, respBytes, nil
}

// --- Read ---

func (s *Server) handleRead(ctx context.Context, body []byte) (int, bool, []byte, error) {
	req, err := pdu.UnmarshalReadRequestParsed(body)
	if err != nil {
		return 0, false, nil, requestDecodeError(err)
	}

	specs, resolveErr := s.requestSpecs(ctx, req.ListName, req.Variables)
	if reason := s.authorizeAccess(ctx, ServiceRead, req.ListName, specs); reason != nil {
		code, perVariable := accessRefusal(reason)
		if !perVariable || resolveErr != nil {
			return 0, false, nil, refusal(reason)
		}
		results := make([]*pdu.AccessResult, len(specs))
		for i := range results {
			results[i] = &pdu.AccessResult{IsError: true, ErrorCode: code}
		}
		return s.readResponse(req, specs, results)
	}
	if resolveErr != nil {
		return 0, false, nil, resolveErr
	}

	var accessResults []*pdu.AccessResult
	for _, spec := range specs {
		if err := requestEnded(ctx); err != nil {
			return 0, false, nil, err
		}
		wn := spec.Name
		entry, ok := s.lookupVariable(ctx, wn.Scope, wn.DomainID, wn.ItemID)
		if !ok {
			accessResults = append(accessResults, &pdu.AccessResult{IsError: true, ErrorCode: wireErrCode(wireErrObjectNonExistent)})
			continue
		}

		readFn, ok := entry.ReadFunc.(func(context.Context) (*Value, error))
		if !ok || readFn == nil {
			accessResults = append(accessResults, &pdu.AccessResult{IsError: true, ErrorCode: wireErrCode(wireErrAccessDenied)})
			continue
		}

		val, err := readFn(ctx)
		if err != nil {
			accessResults = append(accessResults, &pdu.AccessResult{IsError: true, ErrorCode: callbackErrCode(err)})
			continue
		}

		ts := extractTypeSpec(entry.TypeSpec)
		if len(spec.AlternateAccess) > 0 {
			ts = selectTypeSpec(ts, spec.AlternateAccess)
			val = applyAlternateAccessRead(val, extractTypeSpec(entry.TypeSpec), spec.AlternateAccess)
			if val == nil {
				accessResults = append(accessResults, &pdu.AccessResult{IsError: true, ErrorCode: wireErrCode(wireErrObjectUndefined)})
				continue
			}
		}
		val = withDeclaredFloatWidth(val, ts)

		dv, err := valueToDataValue(val)
		if err != nil {
			accessResults = append(accessResults, &pdu.AccessResult{IsError: true, ErrorCode: wireErrCode(wireErrTempUnavail)})
			continue
		}
		accessResults = append(accessResults, &pdu.AccessResult{IsError: false, Data: dv})
	}
	return s.readResponse(req, specs, accessResults)
}

// readResponse encodes the Read-Response of req.
func (s *Server) readResponse(req *pdu.ReadRequestWire, specs []pdu.VariableSpecWire, accessResults []*pdu.AccessResult) (int, bool, []byte, error) {
	var respBytes []byte
	var err error
	if req.SpecWithResult {
		respBytes, err = pdu.MarshalReadResponseWithSpec(req.ListName, specs, accessResults)
	} else {
		respBytes, err = pdu.MarshalReadResponse(accessResults)
	}
	if err != nil {
		return 0, false, nil, fmt.Errorf("marshal read response: %w", err)
	}
	return asn1util.TagNumRead, true, respBytes, nil
}

// --- Write ---

func (s *Server) handleWrite(ctx context.Context, body []byte) (int, bool, []byte, error) {
	req, err := pdu.UnmarshalWriteRequestParsed(body)
	if err != nil {
		return 0, false, nil, requestDecodeError(err)
	}

	specs, resolveErr := s.requestSpecs(ctx, req.ListName, req.Variables)
	// ISO 9506-2 clause 14.7: listOfData carries one Data per variable
	// of variableAccessSpecification. With a named list the count is
	// known only here; a mismatch makes the request invalid whoever asks,
	// Reject confirmed-requestPDU invalid-argument (clause 8.6,
	// MMS-PDU-21). The listOfVariable form is checked by the decoder.
	if resolveErr == nil && len(req.Values) != len(specs) {
		return 0, false, nil, errInvalidRequest
	}
	// ISO 9506-2 clause 8.2: the negotiated dataStructureNestingLevel
	// bounds the nesting of structured data the server must accept; a
	// deeper listOfData is rejected (clause 8.6 confirmed-requestPDU
	// max-recursion-exceeded, MMS-PDU-27), whoever asks.
	if limit := s.nestingBudget(ctx); resolveErr == nil && limit > 0 {
		for _, dv := range req.Values {
			if dataNesting(dv) > limit {
				return 0, false, nil, errMaxRecursion
			}
		}
	}
	if reason := s.authorizeAccess(ctx, ServiceWrite, req.ListName, specs); reason != nil {
		code, perVariable := accessRefusal(reason)
		if !perVariable || resolveErr != nil {
			return 0, false, nil, refusal(reason)
		}
		results := make([]pdu.WriteResult, len(specs))
		for i := range results {
			results[i] = pdu.WriteResult{Code: code}
		}
		return writeResponse(results)
	}
	if resolveErr != nil {
		return 0, false, nil, resolveErr
	}

	wireData := req.Values

	var results []pdu.WriteResult
	for i, spec := range specs {
		// After Shutdown stopped waiting or Abort was called, no further
		// variable is written: the request ends here.
		if err := requestEnded(ctx); err != nil {
			return 0, false, nil, err
		}
		wn := spec.Name
		entry, ok := s.lookupVariable(ctx, wn.Scope, wn.DomainID, wn.ItemID)
		if !ok {
			results = append(results, pdu.WriteResult{Code: wireErrCode(wireErrObjectNonExistent)})
			continue
		}

		writeFn, ok := entry.WriteFunc.(func(context.Context, *Value) error)
		if !ok || writeFn == nil {
			results = append(results, pdu.WriteResult{Code: wireErrCode(wireErrAccessDenied)})
			continue
		}

		val, err := dataValueToValue(wireData[i])
		if err != nil {
			results = append(results, pdu.WriteResult{Code: wireErrCode(wireErrTypeInconsistent)})
			continue
		}

		if len(spec.AlternateAccess) > 0 {
			readFn, readOK := entry.ReadFunc.(func(context.Context) (*Value, error))
			if !readOK || readFn == nil {
				results = append(results, pdu.WriteResult{Code: wireErrCode(wireErrAccessDenied)})
				continue
			}
			currentVal, readErr := readFn(ctx)
			if readErr != nil {
				results = append(results, pdu.WriteResult{Code: wireErrCode(wireErrTempUnavail)})
				continue
			}
			ts := extractTypeSpec(entry.TypeSpec)
			val = applyAlternateAccessWrite(currentVal, ts, spec.AlternateAccess, val)
			if val == nil {
				results = append(results, pdu.WriteResult{Code: wireErrCode(wireErrTypeInconsistent)})
				continue
			}
		}

		if len(spec.AlternateAccess) > 0 {
			// The current value was read from the application above.
			if err := requestEnded(ctx); err != nil {
				return 0, false, nil, err
			}
		}
		if err := writeFn(ctx, val); err != nil {
			results = append(results, pdu.WriteResult{Code: callbackErrCode(err)})
			continue
		}
		results = append(results, pdu.WriteResult{Success: true})
	}
	return writeResponse(results)
}

// writeResponse encodes a Write-Response.
func writeResponse(results []pdu.WriteResult) (int, bool, []byte, error) {
	respBytes, err := pdu.MarshalWriteResponse(results)
	if err != nil {
		return 0, false, nil, fmt.Errorf("marshal write response: %w", err)
	}
	return asn1util.TagNumWrite, true, respBytes, nil
}

// withDeclaredFloatWidth returns val with every Floatingpoint whose width
// was not declared ([NewFloat]) set to the width of the variable's type
// (ISO 9506-2 clause 14.4: format-width/exponent-width belong to the
// TypeDescription; MMS-PDU-16). val is copied before it is changed.
func withDeclaredFloatWidth(val *Value, ts *TypeSpec) *Value {
	if val == nil || ts == nil || !hasUndeclaredFloat(val) {
		return val
	}
	val = val.Clone()
	setFloatWidth(val, ts)
	return val
}

func hasUndeclaredFloat(v *Value) bool {
	if v.typ == ValueTypeFloat {
		return v.floatWidth == 0
	}
	for _, e := range v.elementsVal {
		if e != nil && hasUndeclaredFloat(e) {
			return true
		}
	}
	return false
}

func setFloatWidth(v *Value, ts *TypeSpec) {
	switch {
	case v == nil || ts == nil:
	case v.typ == ValueTypeFloat && ts.Type == ValueTypeFloat && v.floatWidth == 0:
		if ts.FormatWidth == 64 || ts.ExponentWidth == 11 {
			v.floatWidth = 64
		}
	case v.typ == ValueTypeStructure && ts.Type == ValueTypeStructure:
		for i, e := range v.elementsVal {
			if i < len(ts.Elements) {
				setFloatWidth(e, &ts.Elements[i].Type)
			}
		}
	case v.typ == ValueTypeArray && ts.Type == ValueTypeArray:
		for _, e := range v.elementsVal {
			setFloatWidth(e, ts.Element)
		}
	default:
	}
}

// selectTypeSpec follows an alternate access chain through ts; nil when
// the chain does not match the type.
func selectTypeSpec(ts *TypeSpec, chain []pdu.AccessSelectorWire) *TypeSpec {
	for _, sel := range chain {
		switch {
		case ts == nil:
			return nil
		case sel.Component != "" && ts.Type == ValueTypeStructure:
			var next *TypeSpec
			for i := range ts.Elements {
				if ts.Elements[i].Name == sel.Component {
					next = &ts.Elements[i].Type
				}
			}
			ts = next
		case sel.HasIndex && ts.Type == ValueTypeArray:
			ts = ts.Element
		default:
			return nil // index range: the result is an array of the element type
		}
	}
	return ts
}

// requestDecodeError maps a request body decode failure: an
// AlternateAccess form this server does not model (sibling selections,
// named, allElements; ISO 9506-2 clause 14.2.2.9) is a well-formed request
// answered with access/object-access-unsupported (MMS-PDU-05), anything
// else is Reject invalid-argument.
func requestDecodeError(err error) error {
	if errors.Is(err, pdu.ErrUnsupportedAlternateAccess) {
		return errAccessUnsupported
	}
	return errInvalidRequest
}

// nestingBudget is the dataStructureNestingLevel negotiated on the
// connection serving ctx (0: not known, no limit).
func (s *Server) nestingBudget(ctx context.Context) int {
	if sc := serverConnFromCtx(ctx); sc != nil && sc.conn != nil {
		return sc.conn.NestingLevel()
	}
	return 0
}

// lookupVariable resolves a variable by scope. For association scope,
// it checks the per-connection storage first. For VMD/domain scope,
// it uses the shared registry.
func (s *Server) lookupVariable(ctx context.Context, scope int, domain, itemID string) (*servermodel.VarEntry, bool) {
	if scope == pdu.ScopeAssociation {
		if sc, _ := ctx.Value(serverConnCtxKey{}).(*ServerConn); sc != nil {
			return sc.lookupAssocVar(itemID)
		}
		return nil, false
	}
	return s.registry.LookupVariable(scope, domain, itemID)
}

// extractTypeSpec returns the TypeSpec stored in a VarEntry.TypeSpec
// field, handling both value and pointer types.
func extractTypeSpec(ts any) *TypeSpec {
	switch v := ts.(type) {
	case *TypeSpec:
		return v
	case TypeSpec:
		return &v
	default:
		return nil
	}
}

// resolveNVLMembers resolves a variableListName to the member variables.
// requestSpecs returns the variables of a Read or Write: the members of
// listName when it is set, vars otherwise. Resolving a list reads the
// object model and changes nothing.
func (s *Server) requestSpecs(ctx context.Context, listName *pdu.ObjectNameWire, vars []pdu.VariableSpecWire) ([]pdu.VariableSpecWire, error) {
	if listName == nil {
		return vars, nil
	}
	return s.resolveNVLMembers(ctx, listName)
}

// authorizeAccess asks the Authorizer about a Read or Write of specs, by
// listName when it is set.
func (s *Server) authorizeAccess(ctx context.Context, svc Service, listName *pdu.ObjectNameWire, specs []pdu.VariableSpecWire) error {
	return s.authorize(ctx, svc, func(r *AuthorizationRequest) {
		r.ListName = objectNamePtr(listName)
		r.Variables = variableNames(specs)
	})
}

func (s *Server) resolveNVLMembers(ctx context.Context, listName *pdu.ObjectNameWire) ([]pdu.VariableSpecWire, error) {
	var entry *servermodel.NVLEntry
	var ok bool
	if listName.Scope == pdu.ScopeAssociation {
		if sc, _ := ctx.Value(serverConnCtxKey{}).(*ServerConn); sc != nil {
			entry, ok = sc.lookupAssocNVL(listName.ItemID)
		}
	} else {
		entry, ok = s.registry.LookupNVL(listName.Scope, listName.DomainID, listName.ItemID)
	}
	if !ok {
		return nil, errObjectNonExistent
	}
	var members []pdu.VariableSpecWire
	for _, v := range entry.Variables {
		spec := pdu.VariableSpecWire{
			Name: pdu.ObjectNameWire{
				Scope:    v.Scope,
				DomainID: v.DomainID,
				ItemID:   v.ItemID,
			},
		}
		for _, sel := range v.AlternateAccess {
			ws := pdu.AccessSelectorWire{
				Component: sel.Component,
				HasIndex:  sel.HasIndex,
				Index:     sel.Index,
			}
			if sel.IndexRange != nil {
				ws.IndexRange = &pdu.IndexRangeWire{
					LowIndex:         sel.IndexRange.LowIndex,
					NumberOfElements: sel.IndexRange.NumberOfElements,
				}
			}
			spec.AlternateAccess = append(spec.AlternateAccess, ws)
		}
		members = append(members, spec)
	}
	return members, nil
}

// --- DefineNamedVariableList ---

var (
	// errCapabilityUnavailable answers a DefineNamedVariableList over
	// a configured limit, or one the server is configured to refuse:
	// ServiceError resource / capability-unavailable (ISO 9506-2 clause
	// 7.4.1, Resource class).
	errCapabilityUnavailable = &serverconn.ServiceError{ErrorClass: int(ErrorClassResource), ErrorCode: svcErrCapabilityUnavailable}
	// errDefinitionObjectUndefined answers a DefineNamedVariableList
	// member whose name is not an Identifier of 1..MaxIdentifierLength
	// characters and so cannot name a variable: ServiceError
	// definition / object-undefined (ISO 9506-2 clause 7.4.1,
	// Definition class).
	errDefinitionObjectUndefined = &serverconn.ServiceError{ErrorClass: int(ErrorClassDefinition), ErrorCode: svcErrObjectUndefined}
)

const (
	svcErrCapabilityUnavailable = 4 // resource: capability-unavailable
	svcErrObjectUndefined       = 1 // definition: object-undefined
)

// checkDefineNVL applies the identifier rule and the member limit to a
// decoded DefineNamedVariableList request. The list name and every
// member name are Identifiers of 1..MaxIdentifierLength characters (ISO
// 9506-2 clause 7.5.2, IEC 61850-8-1 Annex F.3.2); as everywhere in the
// server, the character set is not enforced.
func (s *Server) checkDefineNVL(req *pdu.DefineNVLRequest) error {
	if s.limits.nvlMembers < 0 {
		return errCapabilityUnavailable
	}
	name := req.ListName
	if validateIdentifier("list", name.ItemID) != nil ||
		(name.Scope == pdu.ScopeDomain && validateIdentifier("domain", name.DomainID) != nil) {
		return errInvalidRequest
	}
	// listOfVariable names the members of the list (ISO 9506-1 clause
	// 11.4); a list without members cannot be read or reported.
	if len(req.Variables) == 0 {
		return errInvalidRequest
	}
	if len(req.Variables) > s.limits.nvlMembers {
		return errCapabilityUnavailable
	}
	for _, v := range req.Variables {
		if validateIdentifier("variable", v.Name.ItemID) != nil ||
			(v.Name.Scope == pdu.ScopeDomain && validateIdentifier("domain", v.Name.DomainID) != nil) {
			return errDefinitionObjectUndefined
		}
	}
	return nil
}

//nolint:unparam // result []byte is always nil; signature matches the handler contract
func (s *Server) handleDefineNVL(ctx context.Context, body []byte) (int, bool, []byte, error) {
	req, err := pdu.UnmarshalDefineNVLRequest(body)
	if err != nil {
		return 0, false, nil, requestDecodeError(err)
	}
	if err := s.checkDefineNVL(req); err != nil {
		return 0, false, nil, err
	}
	if reason := s.authorize(ctx, ServiceDefineNamedVariableList, func(r *AuthorizationRequest) {
		r.ListName = objectNamePtr(&req.ListName)
		r.Variables = variableNames(req.Variables)
	}); reason != nil {
		return 0, false, nil, refusal(reason)
	}

	vars := make([]servermodel.NVLVariable, len(req.Variables))
	for i, v := range req.Variables {
		nv := servermodel.NVLVariable{
			Scope:    v.Name.Scope,
			DomainID: v.Name.DomainID,
			ItemID:   v.Name.ItemID,
		}
		for _, sel := range v.AlternateAccess {
			sm := servermodel.AccessSelectorModel{
				Component: sel.Component,
				HasIndex:  sel.HasIndex,
				Index:     sel.Index,
			}
			if sel.IndexRange != nil {
				sm.IndexRange = &servermodel.IndexRangeModel{
					LowIndex:         sel.IndexRange.LowIndex,
					NumberOfElements: sel.IndexRange.NumberOfElements,
				}
			}
			nv.AlternateAccess = append(nv.AlternateAccess, sm)
		}
		vars[i] = nv
	}

	entry := &servermodel.NVLEntry{
		Domain:      req.ListName.DomainID,
		ItemID:      req.ListName.ItemID,
		Scope:       req.ListName.Scope,
		Deletable:   true,
		PeerDefined: true,
		Variables:   vars,
	}

	if req.ListName.Scope == pdu.ScopeAssociation {
		sc, _ := ctx.Value(serverConnCtxKey{}).(*ServerConn)
		if sc == nil {
			return 0, false, nil, errAccessUnsupported
		}
		if s.limits.associationNVLs < 0 {
			return 0, false, nil, errCapabilityUnavailable
		}
		if err := sc.defineAssocNVLLimited(entry, s.limits.associationNVLs); err != nil {
			if errors.Is(err, servermodel.ErrNVLLimit) {
				return 0, false, nil, errCapabilityUnavailable
			}
			return 0, false, nil, errObjectNonExistent
		}
	} else {
		if s.limits.peerNVLs < 0 {
			return 0, false, nil, errCapabilityUnavailable
		}
		if err := s.registry.DefinePeerNVL(entry, s.limits.peerNVLs); err != nil {
			if errors.Is(err, servermodel.ErrNVLLimit) {
				return 0, false, nil, errCapabilityUnavailable
			}
			return 0, false, nil, errObjectNonExistent
		}
	}

	return asn1util.TagNumDefineNamedVariableList, false, nil, nil
}

// --- GetNamedVariableListAttributes ---

func (s *Server) handleGetNVLAttrs(ctx context.Context, body []byte) (int, bool, []byte, error) {
	req, err := pdu.UnmarshalGetNVLAttrsRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}
	if reason := s.authorize(ctx, ServiceGetNamedVariableListAttributes, func(r *AuthorizationRequest) {
		r.ListName = objectNamePtr(&req.ListName)
	}); reason != nil {
		return 0, false, nil, refusal(reason)
	}

	var entry *servermodel.NVLEntry
	var ok bool
	if req.ListName.Scope == pdu.ScopeAssociation {
		if sc, _ := ctx.Value(serverConnCtxKey{}).(*ServerConn); sc != nil {
			entry, ok = sc.lookupAssocNVL(req.ListName.ItemID)
		}
	} else {
		entry, ok = s.registry.LookupNVL(req.ListName.Scope, req.ListName.DomainID, req.ListName.ItemID)
	}
	if !ok {
		return 0, false, nil, errObjectNonExistent
	}

	wireVars := make([]pdu.VariableSpecWire, len(entry.Variables))
	for i, v := range entry.Variables {
		spec := pdu.VariableSpecWire{
			Name: pdu.ObjectNameWire{
				Scope:    v.Scope,
				DomainID: v.DomainID,
				ItemID:   v.ItemID,
			},
		}
		for _, sel := range v.AlternateAccess {
			ws := pdu.AccessSelectorWire{
				Component: sel.Component,
				HasIndex:  sel.HasIndex,
				Index:     sel.Index,
			}
			if sel.IndexRange != nil {
				ws.IndexRange = &pdu.IndexRangeWire{
					LowIndex:         sel.IndexRange.LowIndex,
					NumberOfElements: sel.IndexRange.NumberOfElements,
				}
			}
			spec.AlternateAccess = append(spec.AlternateAccess, ws)
		}
		wireVars[i] = spec
	}

	respBytes, err := pdu.MarshalGetNVLAttrsResponse(entry.Deletable, wireVars)
	if err != nil {
		return 0, false, nil, fmt.Errorf("marshal get-nvl-attrs response: %w", err)
	}
	return asn1util.TagNumGetNamedVariableListAttrs, true, respBytes, nil
}

// --- DeleteNamedVariableList ---

func (s *Server) handleDeleteNVL(ctx context.Context, body []byte) (int, bool, []byte, error) {
	req, err := pdu.UnmarshalDeleteNVLRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}
	if reason := s.authorize(ctx, ServiceDeleteNamedVariableList, func(r *AuthorizationRequest) {
		switch req.ScopeOfDelete {
		case 0:
			r.Lists = make([]ObjectName, len(req.ListNames))
			for i, n := range req.ListNames {
				r.Lists[i] = objectNameOf(n)
			}
		case 1:
			r.Scope = ObjectScopeAssociation
		case 2:
			r.Scope, r.Domain = ObjectScopeDomain, DomainID(req.DomainName)
		default:
			r.Scope = ObjectScopeVMD
		}
	}); reason != nil {
		return 0, false, nil, refusal(reason)
	}

	var matched, deleted int

	switch req.ScopeOfDelete {
	case 0: // specific list names
		for _, n := range req.ListNames {
			if n.Scope == pdu.ScopeAssociation {
				sc, _ := ctx.Value(serverConnCtxKey{}).(*ServerConn)
				if sc == nil {
					continue
				}
				if _, ok := sc.lookupAssocNVL(n.ItemID); ok {
					matched++
					if sc.deleteAssocNVL(n.ItemID) {
						deleted++
					}
				}
			} else {
				if _, ok := s.registry.LookupNVL(n.Scope, n.DomainID, n.ItemID); ok {
					matched++
					if s.registry.DeleteNVL(n.Scope, n.DomainID, n.ItemID) {
						deleted++
					}
				}
			}
		}
	case 1: // aa-specific: delete all association-scope NVLs for this connection
		sc, _ := ctx.Value(serverConnCtxKey{}).(*ServerConn)
		if sc == nil {
			return 0, false, nil, errAccessUnsupported
		}
		matched, deleted = sc.deleteAllAssocNVLs()
	case 2: // domain-scope: delete all deletable NVLs in the specified domain
		if req.DomainName == "" {
			return 0, false, nil, errInvalidRequest
		}
		matched, deleted = s.registry.DeleteAllDomainNVLs(req.DomainName)
	case 3: // VMD-scope: delete all deletable VMD-scoped NVLs
		matched, deleted = s.registry.DeleteAllVMDNVLs()
	default:
		// scopeOfDelete is ENUMERATED specific(0)..vmd(3) (ISO 9506-2
		// clause 11.5); the decoder rejects other values.
		return 0, false, nil, errInvalidRequest
	}

	respBytes, err := pdu.MarshalDeleteNVLResponse(matched, deleted)
	if err != nil {
		return 0, false, nil, fmt.Errorf("marshal delete-nvl response: %w", err)
	}
	return asn1util.TagNumDeleteNamedVariableList, true, respBytes, nil
}

// typeSpecToWire converts a public TypeSpec to an internal wire representation.
// Returns an error for unsupported or invalid type specifications.
func typeSpecToWire(ts TypeSpec) (pdu.TypeSpecWire, error) {
	switch ts.Type {
	case ValueTypeBoolean:
		return pdu.TypeSpecWire{Tag: 3}, nil
	case ValueTypeInteger:
		return pdu.TypeSpecWire{Tag: 5, Size: ts.Size}, nil
	case ValueTypeUnsigned:
		return pdu.TypeSpecWire{Tag: 6, Size: ts.Size}, nil
	case ValueTypeFloat:
		return pdu.TypeSpecWire{Tag: 7, FormatWidth: ts.FormatWidth, ExpWidth: ts.ExponentWidth}, nil
	case ValueTypeBitString:
		return pdu.TypeSpecWire{Tag: 4, Size: ts.Size}, nil
	case ValueTypeOctetString:
		return pdu.TypeSpecWire{Tag: 9, Size: ts.Size}, nil
	case ValueTypeVisibleString:
		return pdu.TypeSpecWire{Tag: 10, Size: ts.Size}, nil
	case ValueTypeMmsString:
		return pdu.TypeSpecWire{Tag: 16, Size: ts.Size}, nil
	case ValueTypeUTCTime:
		return pdu.TypeSpecWire{Tag: 17}, nil
	case ValueTypeBinaryTime:
		// ISO 9506-2 clause 14.3 / IEC 61850-8-1 §8.1.3.6: binary-time [12]
		// IMPLICIT BOOLEAN is TRUE for 6-octet TimeOfDay with date (Btime6 /
		// EntryTime) and FALSE for 4-octet time-of-day only. Size == 4 selects
		// the 4-octet form; Size == 6 (or unspecified 0) selects the 6-octet form.
		return pdu.TypeSpecWire{Tag: 12, BinTimeFull: ts.Size != 4}, nil
	case ValueTypeGeneralizedTime:
		return pdu.TypeSpecWire{Tag: 11}, nil
	case ValueTypeBCD:
		return pdu.TypeSpecWire{Tag: 13, Size: ts.Size}, nil
	case ValueTypeObjectIdentifier:
		return pdu.TypeSpecWire{Tag: 15}, nil
	case ValueTypeStructure:
		comps := make([]pdu.StructComponentWire, len(ts.Elements))
		for i, e := range ts.Elements {
			ct, err := typeSpecToWire(e.Type)
			if err != nil {
				return pdu.TypeSpecWire{}, fmt.Errorf("structure element %q: %w", e.Name, err)
			}
			comps[i] = pdu.StructComponentWire{Name: e.Name, Type: ct}
		}
		return pdu.TypeSpecWire{Tag: 2, Components: comps}, nil
	case ValueTypeArray:
		if ts.Element != nil {
			elem, err := typeSpecToWire(*ts.Element)
			if err != nil {
				return pdu.TypeSpecWire{}, fmt.Errorf("array element: %w", err)
			}
			return pdu.TypeSpecWire{Tag: 1, Count: ts.Count, Element: &elem}, nil
		}
		return pdu.TypeSpecWire{Tag: 1, Count: ts.Count}, nil
	case ValueTypeNamedType:
		if ts.TypeName == nil {
			return pdu.TypeSpecWire{}, fmt.Errorf("named type with nil TypeName")
		}
		if err := validateObjectName(*ts.TypeName); err != nil {
			return pdu.TypeSpecWire{}, fmt.Errorf("named type: %w", err)
		}
		wireScope, err := objectScopeToWire(ts.TypeName.Scope)
		if err != nil {
			return pdu.TypeSpecWire{}, fmt.Errorf("named type scope: %w", err)
		}
		wn := pdu.ObjectNameWire{
			Scope:    wireScope,
			DomainID: string(ts.TypeName.Domain),
			ItemID:   string(ts.TypeName.ItemID),
		}
		return pdu.TypeSpecWire{Tag: 0, TypeName: &wn}, nil
	default:
		return pdu.TypeSpecWire{}, fmt.Errorf("unsupported TypeSpec type %s for wire encoding", ts.Type)
	}
}
