// SPDX-License-Identifier: MIT

package mms

import (
	"bytes"
	"context"
	"encoding/asn1"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-mms/internal/acse"
	"github.com/otfabric/go-mms/internal/codec"
	"github.com/otfabric/go-mms/internal/invoke"
	"github.com/otfabric/go-mms/internal/isostack"
	"github.com/otfabric/go-mms/internal/pdu"
	"github.com/otfabric/go-mms/internal/session"
)

// Client is an MMS client connection to a remote MMS server.
//
// A Client is created via [NewClient] (or the convenience iso.Dial from
// the transport/iso subpackage) and must be closed with [Client.Close]
// when no longer needed.
//
// Close is idempotent: calling it multiple times is safe and subsequent
// calls return nil.
//
// Concurrency: the Client serializes transport writes (one PDU write at
// a time). Concurrent callers may have multiple confirmed requests
// outstanding; a background reader correlates responses by invoke ID
// and delivers unconfirmed PDUs (InformationReport) to registered
// handlers. At most the negotiated max-services-outstanding-calling
// requests are outstanding at a time; further callers wait for a slot
// (see package doc Concurrency and [MMSOptions.FailFastOutstanding]).
type Client struct {
	mu      sync.Mutex
	closed  bool
	logger  *slog.Logger
	opts    DialOptions
	metrics Metrics
	remote  string

	// sendSem serialises writes to the transport (capacity 1). A channel
	// instead of a mutex so that the wait for it observes a context; no
	// application code runs while it is held.
	sendSem chan struct{}
	conn    Transport
	tracker *invoke.Tracker

	readerCancel context.CancelFunc
	readerDone   chan struct{} // closed when reader loop exits
	readerErr    error         // why the reader loop exited; guarded by mu
	concludeCh   chan error    // receives the Conclude outcome (nil: Conclude-Response)

	reportMu          sync.RWMutex
	reportHandler     InformationReportHandler
	reportInterceptor InformationReportInterceptor
	// deliveryApp accounts the application code that the report delivery
	// goroutine runs: Abort does not wait for an operation that was
	// running when it started; Close waits for it within its bounds. The reader runs no application code.
	deliveryApp appAccount
	// watches are the open ReportWatch values; the reader matches each
	// report against them without running application code.
	watches reportWatches
	// reports is the report queue (DialOptions.ReportQueue): the reader
	// puts and closes it, deliverReports drains it and closes its done
	// channel when it stops.
	reports *reportQueue
	// obs is the observation queue (DialOptions.ObservationQueue), nil
	// when the client has no observational callback (no RawHook, Metrics
	// or Logger). rlogger is the logger of the reader: the client's
	// logger, or with an observation queue and a Logger one that queues
	// its records. anomalies counts the PDUs the reader could not use.
	obs       *obsQueue
	rlogger   *slog.Logger
	anomalies atomic.Uint64
	// abandonedTimedOut is set when AbandonedRequestTimeout ended the
	// association (AbandonedRequestStats.TimedOut).
	abandonedTimedOut atomic.Bool
	// closeLogger logs the records of Close and Abort through the
	// observation queue, in the place they hold there (nil without a
	// Logger).
	closeLogger *slog.Logger
	// closeConn closes the transport once, on a goroutine of its own, so
	// that no goroutine of the client waits for a Transport's Close past
	// a bound. connClosed is closed when it returned. closeBound is the
	// timer of endTransport.
	connCloseOnce sync.Once
	connClosed    chan struct{}
	connCloseErr  error
	closeBound    sync.Once
	// shutdown accounts what Close and Abort did not deliver or did not
	// wait for (CloseStats).
	shutdown shutdownAccount
	// releaseHeld is set while Close holds a place in the observation
	// queue for the observations of its release (holdRelease).
	releaseHeld atomic.Bool

	// Negotiated parameters from MMS Initiate handshake.
	maxPDUSize        int
	recvLimit         int // own localDetailCalling: largest PDU accepted
	sendLimit         int // server's localDetailCalled: largest PDU sent; 0 = unknown
	maxOutCalling     int
	maxOutCalled      int
	nestingLevel      int
	serverVersion     int
	servicesSupported asn1.BitString
	parameterCBB      asn1.BitString
}

// NewClient creates a Client using an already-established [Transport]
// connection. This is the low-level entry point for creating clients
// with custom or pre-established transports.
//
// NewClient performs the full ISO upper-layer association and MMS
// Initiate handshake over the provided transport. Options that
// [DialOptions.Validate] refuses fail it before anything is sent, with
// an error matching [ErrInvalidArgument]; the transport is closed then,
// as when the association fails.
func NewClient(ctx context.Context, conn Transport, opts DialOptions) (*Client, error) {
	return newClient(ctx, conn, opts)
}

func newClient(ctx context.Context, conn Transport, opts DialOptions) (*Client, error) {
	remote := remoteAddrOf(conn)
	c := &Client{
		opts:       opts,
		remote:     remote,
		conn:       conn,
		sendSem:    make(chan struct{}, 1),
		readerDone: make(chan struct{}),
		concludeCh: make(chan error, 1),
	}
	logger := slog.New(discardHandler{})
	if opts.Logger != nil {
		logger = opts.Logger
	}
	logger = logger.With("role", RoleClient.String())
	if remote != "" {
		logger = logger.With("remote_addr", remote)
	}
	c.logger = logger
	c.rlogger = logger
	c.metrics = guardMetrics(opts.Metrics, logger)

	if err := opts.Validate(); err != nil {
		// Nothing was sent; the transport is closed as when the
		// association fails.
		return nil, c.closeFailed(err)
	}
	if err := c.associate(ctx); err != nil {
		err = c.closeFailed(classify(err, ErrAssociationFailed))
		logger.Warn("mms: association failed", "error", err)
		c.metricsSink().ObserveConnection(ConnectionEvent{Role: RoleClient, State: ConnectionRejected, RemoteAddr: remote, Err: err})
		return nil, err
	}

	// ISO 9506-2 clause 8.2: the client, as calling MMS-user, keeps at
	// most negotiatedMaxServOutstandingCalling confirmed requests
	// outstanding.
	c.tracker = invoke.NewTracker(c.maxOutCalling)

	// Application code never runs on the reader (CONC-R02): reports go
	// through the report queue, observations through the observation
	// queue, whatever the options say.
	c.reports = newReportQueue(opts.ReportQueue)
	go c.deliverReports()
	if opts.RawHook != nil || opts.Metrics != nil || opts.Logger != nil {
		n := opts.ObservationQueue.Length
		if n <= 0 {
			n = defaultObservationQueueLength
		}
		c.obs = newObsQueue(n)
		c.obs.closedWait = min(closedOrderWait, c.drainTimeout()/2)
		c.obs.expectClosed = c.opts.Metrics != nil
		if opts.Logger != nil {
			c.rlogger = clientLogger(queuedHandler{h: opts.Logger.Handler(), q: c.obs, level: opts.ObservationQueue.LogLevel}, remote)
			c.closeLogger = clientLogger(queuedHandler{h: opts.Logger.Handler(), q: c.obs, level: opts.ObservationQueue.LogLevel, own: true}, remote)
			c.obs.logger = c.rlogger
		}
		go c.obs.deliver()
	}
	readerCtx, cancel := context.WithCancel(context.Background())
	c.readerCancel = cancel
	go c.readerLoop(readerCtx)

	logger.Info("mms: connected",
		"max_pdu_size", c.maxPDUSize,
		"max_outstanding_calling", c.maxOutCalling,
		"max_outstanding_called", c.maxOutCalled,
	)
	c.metricsSink().ObserveConnection(ConnectionEvent{Role: RoleClient, State: ConnectionEstablished, RemoteAddr: remote})

	return c, nil
}

// failedCloseTimeout bounds the wait of NewClient for the Close of a
// Transport whose association failed.
const failedCloseTimeout = time.Second

// closeFailed closes the transport of a client whose association failed
// for err and returns err. It waits for the Close at most
// failedCloseTimeout, also when NewClient's context has ended: one that
// has not returned then is left on its goroutine, and the error says so
// (there is no Client whose CloseStats could).
func (c *Client) closeFailed(err error) error {
	bound, cancel := context.WithTimeout(context.Background(), failedCloseTimeout)
	defer cancel()
	if waitDone(bound, c.closeConn()) {
		return err
	}
	return errors.Join(err, fmt.Errorf("mms: transport Close not returned within %v", failedCloseTimeout))
}

// clientLogger returns a logger of h with the client's attributes. It
// calls the application's WithAttrs, on the goroutine of Dial.
func clientLogger(h slog.Handler, remote string) *slog.Logger {
	l := slog.New(h).With("role", RoleClient.String())
	if remote != "" {
		l = l.With("remote_addr", remote)
	}
	return l
}

func (c *Client) associate(ctx context.Context) error {
	mmsOpts := c.opts.MMS
	maxPDU := mmsOpts.MaxPDUSize
	if maxPDU <= 0 {
		maxPDU = defaultMaxPDUSize
	}
	initReq := pdu.DefaultInitiateRequest(
		transportPDULimit(c.conn, maxPDU),
		mmsOpts.MaxOutstandingCalling,
		mmsOpts.MaxOutstandingCalled,
		mmsOpts.DataStructureNestingLevel,
	)

	initBytes, err := pdu.MarshalInitiateRequest(initReq)
	if err != nil {
		return fmt.Errorf("mms: marshal initiate request: %w", err)
	}

	if err := validateISOOptions(c.opts.ISO); err != nil {
		return err
	}
	isoParams := c.buildISOParams()
	assocReq, err := isostack.EncodeAssociateRequest(isoParams, initBytes)
	if err != nil {
		if errors.Is(err, session.ErrSelectorTooLong) {
			return invalidArgf("mms: encode association request: %w", err)
		}
		return fmt.Errorf("mms: encode association request: %w", err)
	}

	if err := c.sendControl(ctx, assocReq); err != nil {
		return fmt.Errorf("mms: send association request: %w", err)
	}

	respData, err := c.receiveRaw(ctx)
	if err != nil {
		return fmt.Errorf("mms: receive association response: %w", err)
	}

	assocResult, err := isostack.DecodeAssociateResponse(respData)
	if rj, ok := errors.AsType[*isostack.Rejection](err); ok {
		return rejectionError(rj)
	}
	if err != nil {
		return decodeErrorf("mms: %w", err)
	}

	if len(assocResult.MmsPayload) == 0 {
		return &ProtocolError{
			Phase:   PhaseMMS,
			Message: "association accepted but no MMS Initiate Response",
		}
	}

	kind, content, err := pdu.DecodePdu(assocResult.MmsPayload)
	if err != nil {
		return decodeErrorf("mms: decode initiate response: %w", err)
	}
	if kind == pdu.PduInitiateError {
		// An accepting AARE that carries an Initiate-ErrorPDU still
		// refuses the MMS association (ISO 9506-2 8.2).
		r := &RejectionError{SessionReason: -1, ProviderReason: -1, ACSEResult: acse.ResultAccepted, DiagnosticSource: -1, Diagnostic: -1,
			InitiateError: initiateError(assocResult.MmsPayload)}
		return r
	}
	if kind != pdu.PduInitiateResponse {
		return &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected InitiateResponse, got %s", kind),
		}
	}

	initResp, err := pdu.UnmarshalInitiateResponse(content)
	if err != nil {
		return decodeErrorf("mms: %w", err)
	}

	return c.checkNegotiated(initReq, initResp, content)
}

func (c *Client) buildISOParams() isostack.Params {
	iso := c.opts.ISO
	callingTitle, callingAEQ := isoAPTitle(iso.LocalAPTitle, iso.LocalAEQualifier, defaultCallingAPTitle)
	calledTitle, calledAEQ := isoAPTitle(iso.RemoteAPTitle, iso.RemoteAEQualifier, defaultCalledAPTitle)
	return isostack.Params{
		CallingSessionSelector:      isoSelector(iso.LocalSSelector, defaultSSelector),
		CalledSessionSelector:       isoSelector(iso.RemoteSSelector, defaultSSelector),
		CallingPresentationSelector: isoSelector(iso.LocalPSelector, defaultPSelector),
		CalledPresentationSelector:  isoSelector(iso.RemotePSelector, defaultPSelector),
		ACSE: acse.AARQParams{
			CalledAPTitle:      calledTitle,
			CalledAEQualifier:  calledAEQ,
			CallingAPTitle:     callingTitle,
			CallingAEQualifier: callingAEQ,
			Password:           append([]byte(nil), iso.Password...),
		},
	}
}

// Default upper-layer addressing of a client (see [ISOOptions]).
var (
	defaultSSelector      = []byte{0x00, 0x01}
	defaultPSelector      = []byte{0x00, 0x00, 0x00, 0x01}
	defaultCallingAPTitle = APTitle{1, 1, 1, 999}
	defaultCalledAPTitle  = APTitle{1, 1, 1, 999, 1}
)

// defaultAEQualifier is sent with a default AP-title.
const defaultAEQualifier = 12

// isoSelector returns sel, def for a nil sel, or nil (omit) for a non-nil
// empty sel. The result is a copy.
func isoSelector(sel, def []byte) []byte {
	switch {
	case sel == nil:
		return append([]byte(nil), def...)
	case len(sel) == 0:
		return nil
	}
	return append([]byte(nil), sel...)
}

// isoAPTitle returns the AP-title and AE-qualifier to send: the default
// title (with qualifier 12 when aeq is zero) for a nil title, none for a
// non-nil empty title, otherwise the configured pair.
func isoAPTitle(title APTitle, aeq int, def APTitle) (APTitle, int) {
	switch {
	case title == nil:
		if aeq == 0 {
			aeq = defaultAEQualifier
		}
		return append(APTitle(nil), def...), aeq
	case len(title) == 0:
		return nil, 0
	}
	return append(APTitle(nil), title...), aeq
}

// Close performs an orderly shutdown of the MMS connection (Conclude
// and A-RELEASE, ISO 9506-2 Annex A.1.2). Use [Client.Abort] for an
// immediate one.
//
// Shutdown sequence:
//  1. Marks the client as closed — all new service calls return [ErrClosed].
//  2. Cancels all pending confirmed requests with [ErrClosed], and
//     discards the InformationReports queued for the handler (counted in
//     [ReportStats.Discarded]).
//  3. Sends a ConcludeRequest and waits for the ConcludeResponse, within
//     ctx and at most [DialOptions.ConcludeTimeout] (5s by default). A
//     server that does not answer in time makes Close close the
//     transport and return an error matching
//     [context.DeadlineExceeded].
//  4. Sends the A-RELEASE (Session FINISH + ACSE RLRQ) and waits up to
//     [DialOptions.ReleaseTimeout] for the DISCONNECT + RLRE. A server
//     that closes the transport or does not answer still ends the
//     association without an error.
//  5. Stops the background reader loop, drains the observation queue and
//     closes the transport, bounded as described below.
//
// A Conclude-ErrorPDU makes Close abort the association (ISO 9506-2
// 24.3) and return an error carrying the *[ServiceError] (class
// conclude).
//
// Pending requests are aborted immediately and their callers receive
// [ErrClosed]. Confirmed responses that arrive during the shutdown window
// (after CancelAll but before the reader exits) are discarded as unknown
// invoke IDs.
//
// Once the association has ended, Close attempts a bounded, graceful
// drain: it waits for the reader to end and for the observation queue to
// deliver what it holds (the ConnectionClosed observation included), at
// most until ctx ends and at most [DialOptions.DrainTimeout] (5s by
// default) after the association ended. It never waits past either
// bound: what is then still queued is discarded and counted, and a
// goroutine of the client still running (an application callback, or the
// reader in a [Transport]'s Receive that has not returned) is abandoned,
// accounted until it returns. [Client.CloseStats] reports both. The
// transport's Close is called on every path, on a goroutine of its own
// that Close waits for within the same bounds: when they have ended (ctx
// done before), the transport is closed right after Close returned, and a
// Transport.Close that does not return is abandoned and accounted.
// [Client.Done] is closed when the reader has ended, which may be after
// Close returned when it stopped waiting for the reader.
//
// A callback that the delivery goroutines are running (a report handler
// or interceptor, the [DialOptions.RawHook], a [Metrics] method, a log
// handler) is waited for within the same bounds, and what is queued
// behind it is then delivered. One still running at the bound is
// abandoned: its goroutine ends when it returns, what is still queued is
// discarded, both counted in [Client.CloseStats], and nothing it returns
// changes the closed association. Close called from such a callback
// (of this client or of another one) does not wait for it: Close returns
// once the association is released, the callback running then on each
// delivery goroutine is counted as abandoned, and the observations queued
// behind it are still delivered after it returns, by the delivery
// goroutine the callback runs on, within the same bounds: a timer then
// discards what is still queued and abandons a callback still running,
// both counted. No goroutine of the library waits for that bound (since
// v1.23.0; before, one did, for up to DrainTimeout after Close
// returned). Close recognises that it is called
// from a callback by a frame of the library on its goroutine's stack; when
// it does not (a callback that waits for another goroutine calling Close,
// for example), it waits for the callback as above and returns at its
// bounds. Before v1.21.0 Close did not wait for a callback that was
// running when it was called, and discarded what was queued behind it at
// once. The records that Close
// logs go through the observation queue: Close never calls the
// application's slog.Handler on its own goroutine.
//
// Close is idempotent: the first call performs the conclude handshake;
// subsequent calls return nil. When ctx is done during the Conclude or
// the release, the transport is closed and Close returns ctx's error.
func (c *Client) Close(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	self := onCallbackGoroutine()
	own := c.holdCloseRecords()
	returned := false
	defer c.endOnExit(&returned, own)
	c.reports.discard()

	c.tracker.Close(ErrClosed)

	err := func() error {
		// Deferred: a Transport can end this goroutine with Goexit.
		defer c.endRelease(c.holdRelease())
		return c.conclude(ctx)
	}()

	c.readerCancel()
	// Close waits for a running callback within its bounds (no marks),
	// unless it is called from one (self).
	closeErr := c.finishShutdown(ctx, runningMarks{}, false, own, self, "mms: closed")
	if err == nil {
		err = closeErr
	}
	returned = true
	return err
}

// endOnExit is deferred by Close and Abort. When the transport ended their
// goroutine with runtime.Goexit, the rest of them does not run: it closes
// the transport, stops the reader and gives back the place of their log
// records, so that the client's goroutines end.
func (c *Client) endOnExit(returned *bool, own bool) {
	if *returned {
		return
	}
	c.readerCancel()
	c.closeConn()
	if own {
		c.obs.releaseOwn()
	}
}

// Abort performs a hard, immediate association abort without the
// graceful ConcludeRequest/ConcludeResponse exchange. Use this for
// protocol desync recovery, emergency teardown, or test tooling.
//
// After Abort returns, the Client is closed and all pending requests
// are cancelled with [ErrClosed].
//
// The ABRT PDU is sent best-effort and bounded by ctx; the transport is
// closed even when the send fails or ctx expires. Abort discards the
// optional observations still queued (RawHook copies, log records,
// report drop events), counted in [ObservationStats.Dropped] and
// [CloseStats], and the InformationReports queued for the handler
// (counted in [ReportStats.Discarded]); it still delivers the
// ConnectionClosed observation and its own record. It waits for the
// client's goroutines within ctx and [DialOptions.DrainTimeout], but,
// unlike [Client.Close], never for application code that was running
// when it was called: that callback is abandoned at once. Abort may be called from an
// [InformationReportHandler], the [DialOptions.RawHook] or a [Metrics]
// method.
func (c *Client) Abort(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	running := c.runningCallbacks()
	own := c.holdCloseRecords()
	returned := false
	defer c.endOnExit(&returned, own)
	c.reports.discard()

	// Best-effort send of the protocol abort PDU (ACSE ABRT wrapped in
	// session/presentation layers). Ignored if the peer is already gone.
	// A send stuck behind a slow peer must not block Abort past ctx: the
	// transport is closed when ctx is done, which fails the send.
	// ARU-PPDU carrying ABRT source acse-service-user (ISO 8823-1).
	if c.associationEnded() == nil {
		stop := context.AfterFunc(ctx, func() { c.closeConn() })
		_ = c.sendControl(ctx, isostack.EncodeAbort())
		stop()
	}

	c.tracker.Close(ErrClosed)
	c.readerCancel()
	err := c.finishShutdown(ctx, running, true, own, false, "mms: aborted")
	returned = true
	return err
}

// runningMarks are the application operations that the delivery
// goroutines ran when Abort started; Close passes none.
type runningMarks struct{ delivery, obs, closed uint64 }

func (c *Client) runningCallbacks() runningMarks {
	m := runningMarks{delivery: c.deliveryApp.mark()}
	if c.obs != nil {
		m.obs, m.closed = c.obs.app.mark(), c.obs.closedApp.mark()
	}
	return m
}

// holdCloseRecords takes, while Close or Abort starts, the place in the
// observation queue in which their log records are delivered. It reports
// whether it took it (only with a Logger).
func (c *Client) holdCloseRecords() bool {
	return c.closeLogger != nil && c.obs.holdOwn()
}

// finishShutdown ends Close and Abort once the reader was told to stop:
// it waits for the reader, the report delivery goroutine and the
// observation delivery goroutine, each within ctx and the drain bound
// (DialOptions.DrainTimeout), discards what is still queued when it
// stops waiting and abandons, accounted, a goroutine that still runs. It
// does not wait for application code that was running when Abort started
// (running; Close passes none). self is set when Close is called from
// application code that a delivery goroutine runs: it then waits for
// neither delivery goroutine, abandons the operation each runs now, and
// lets the observation queue's own delivery goroutine go on within the
// same bounds, which a timer enforces (drainBehind). abort discards the optional observations
// first. own tells whether Close or Abort holds the place of its log
// record, which carries msg. It returns the transport's Close error.
func (c *Client) finishShutdown(ctx context.Context, running runningMarks, abort, own, self bool, msg string) error {
	bound, cancel := context.WithTimeout(ctx, c.drainTimeout())
	defer cancel()
	var abandoned []string

	// The association has ended: the transport is closed now, which also
	// ends a read that does not watch its context. A reader whose Receive
	// returns neither then is abandoned.
	connClosed := c.closeConn()
	if !waitDone(bound, c.readerDone) {
		c.shutdown.abandonReader()
		abandoned = append(abandoned, "reader")
		// The reader closes the queues when it ends; it may not end soon.
		// Nothing is delivered after Close or Abort anyway.
		c.reports.close()
		if c.obs != nil {
			c.obs.finish(nil)
		}
	}

	// The report delivery goroutine. The reports queued were discarded
	// when Close or Abort started.
	switch {
	case c.deliveryApp.abandon(running.delivery):
		abandoned = append(abandoned, "report delivery")
	case self:
		// The handler running now may be the caller: it is abandoned,
		// counted, and not waited for.
		if m := c.deliveryApp.mark(); m != 0 && c.deliveryApp.abandon(m) {
			abandoned = append(abandoned, "report delivery")
		}
	case !waitDone(bound, c.reports.done):
		if m := c.deliveryApp.mark(); m != 0 && c.deliveryApp.abandon(m) {
			abandoned = append(abandoned, "report delivery")
		}
	}

	// The observation queue, on every path.
	if q := c.obs; q != nil {
		if abort {
			q.discardOptional()
		}
		// wait is what is waited for: the whole queue, or only the part
		// whose callback was not running when Abort started.
		wait := q.done
		if q.app.abandon(running.obs) {
			// The ConnectionClosed observation has a goroutine of its own
			// and is still delivered.
			q.haltOrdinary()
			wait = q.closedDone
			abandoned = append(abandoned, "observation delivery")
		}
		if q.closedApp.abandon(running.closed) {
			if wait == q.done {
				wait = q.drained
			} else {
				wait = nil
			}
			abandoned = append(abandoned, "ConnectionClosed observation")
		}
		if self {
			// The callback running now may be the caller: it is
			// abandoned, counted, and the queue drains behind it.
			if m := q.app.mark(); m != 0 && q.app.abandon(m) {
				abandoned = append(abandoned, "observation delivery")
			}
			if m := q.closedApp.mark(); m != 0 && q.closedApp.abandon(m) {
				abandoned = append(abandoned, "ConnectionClosed observation")
			}
		}
		if own {
			c.logShutdown(msg, abandoned)
			q.releaseOwn()
		}
		if self {
			c.drainBehind(ctx, q)
		} else if wait != nil && !waitDone(bound, wait) {
			// Its record is queued already: what runs now is accounted
			// in CloseStats.
			q.giveUp()
		}
	}

	if !waitDone(bound, connClosed) {
		c.shutdown.abandonTransportClose()
		return nil
	}
	return c.connCloseErr
}

// drainBehind bounds the observation queue after Close, called from a
// callback, returned without waiting for it. The queue's delivery
// goroutine, the callback's own, goes on delivering what is queued until
// ctx's deadline and at most DialOptions.DrainTimeout from now; when ctx
// has ended already, not at all. At that bound a timer discards what is
// still queued and abandons a callback still running, both counted, as
// Close does when it waits. No goroutine of the library waits for the
// bound: before v1.23.0 one did, for up to DrainTimeout after Close
// returned.
func (c *Client) drainBehind(ctx context.Context, q *obsQueue) {
	d := c.drainTimeout()
	if dl, ok := ctx.Deadline(); ok {
		d = min(d, time.Until(dl))
	}
	if ctx.Err() != nil || d <= 0 {
		q.stopAtBound()
		return
	}
	q.boundBy(time.AfterFunc(d, q.stopAtBound))
}

// logShutdown logs the record of Close or Abort through the observation
// queue, in the place they hold, with the goroutines they abandoned so
// far.
func (c *Client) logShutdown(msg string, abandoned []string) {
	if len(abandoned) > 0 {
		c.closeLogger.Info(msg, "abandoned_callback", strings.Join(abandoned, ","))
		return
	}
	c.closeLogger.Info(msg)
}

// clog returns the logger of Close and Abort: their records go through
// the observation queue.
func (c *Client) clog() *slog.Logger {
	if c.closeLogger != nil {
		return c.closeLogger
	}
	return c.logger
}

// closeConn closes the transport once, on a goroutine of its own, and
// returns a channel closed when the transport's Close returned: Close and
// Abort wait for a custom Transport's Close only within their bounds, and
// the other paths that end the association (endTransport) not at all.
func (c *Client) closeConn() <-chan struct{} {
	c.connCloseOnce.Do(func() {
		c.connClosed = make(chan struct{})
		go func() {
			defer close(c.connClosed)
			if cbErr := guard(c.rlog(), "Transport.Close", func() { c.connCloseErr = c.conn.Close() }); cbErr != nil {
				c.connCloseErr = cbErr
			}
		}()
	})
	return c.connClosed
}

// endTransport closes the transport for a path that ends the association
// outside Close and Abort (the reader, the AbandonedRequestTimeout timer,
// a failed write): through closeConn, without waiting for it. A Transport
// whose Close has not returned within DialOptions.DrainTimeout is then
// abandoned and counted in CloseStats, by a timer that runs library code
// only; no goroutine waits for the Close beside its own.
func (c *Client) endTransport() {
	closed := c.closeConn()
	c.closeBound.Do(func() {
		time.AfterFunc(c.drainTimeout(), func() { c.closeOverdue(closed) })
	})
}

// closeOverdue abandons and counts the Transport's Close at the bound of
// endTransport, unless it has returned (closed is closed) meanwhile.
func (c *Client) closeOverdue(closed <-chan struct{}) {
	select {
	case <-closed:
		return
	default:
	}
	c.shutdown.abandonTransportClose()
	c.rlog().Warn("mms: transport Close not returned", "timeout", c.drainTimeout())
}

// drainTimeout returns DialOptions.DrainTimeout or its default.
func (c *Client) drainTimeout() time.Duration {
	if d := c.opts.DrainTimeout; d > 0 {
		return d
	}
	return defaultDrainTimeout
}

// defaultDrainTimeout is the default of DialOptions.DrainTimeout.
const defaultDrainTimeout = 5 * time.Second

// waitDone waits until done is closed or ctx ends, and reports whether
// done was closed; done wins when both are.
func waitDone(ctx context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
	}
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// Done returns a channel that is closed when the association has ended:
// after [Client.Close] or [Client.Abort], when the peer concludes,
// releases or aborts, or when the connection is lost or fails to decode.
// Use it to detect a lost association and reconnect (see [Retry]).
func (c *Client) Done() <-chan struct{} {
	return c.readerDone
}

// Err returns nil while the association is up. After [Client.Done] is
// closed it returns why the association ended; the error matches
// [ErrClosed].
func (c *Client) Err() error {
	select {
	case <-c.readerDone:
		return classify(c.readerExitErr(), ErrClosed)
	default:
		return nil
	}
}

// Negotiated returns the MMS parameters that were negotiated during
// the association establishment handshake.
func (c *Client) Negotiated() NegotiatedParameters {
	return NegotiatedParameters{
		MaxPDUSize:              c.maxPDUSize,
		MaxOutCalling:           c.maxOutCalling,
		MaxOutCalled:            c.maxOutCalled,
		NestingLevel:            c.nestingLevel,
		ServerVersion:           c.serverVersion,
		ServicesSupportedCalled: cloneBits(c.servicesSupported),
		ParameterCBB:            cloneBits(c.parameterCBB),
	}
}

func (c *Client) conclude(ctx context.Context) error {
	// An association that already ended takes no Conclude: its
	// transport is closed, and a Send of a custom Transport that ignores
	// Close would only hold Close until SendTimeout.
	if ended := c.associationEnded(); ended != nil {
		return fmt.Errorf("mms: conclude: association ended: %w", ended)
	}
	concludeReq := codec.MarshalConcludeRequest()
	data := isostack.EncodeDataRequest(concludeReq)

	// The Conclude is bounded by ctx and by ConcludeTimeout, so that a
	// server that never answers does not hold Close, whatever ctx.
	cctx, cancel := context.WithTimeoutCause(ctx, c.concludeTimeout(), errConcludeTimeout)
	defer cancel()
	// A request write stuck behind a peer that stopped reading holds the
	// write slot. As in Abort, the transport is closed when the bound
	// ends, which fails that write and releases the slot.
	stop := context.AfterFunc(cctx, func() { c.closeConn() })
	sendErr := c.sendControl(cctx, data)
	stop()
	if sendErr != nil {
		if cctx.Err() != nil {
			return fmt.Errorf("mms: send conclude: %w", concludeEnded(ctx, cctx))
		}
		return fmt.Errorf("mms: send conclude: %w", sendErr)
	}

	var result error
	select {
	case result = <-c.concludeCh:
	case <-cctx.Done():
		return fmt.Errorf("mms: conclude: %w", concludeEnded(ctx, cctx))
	case <-c.readerDone:
		// The reader loop signals concludeCh then returns (closing
		// readerDone). When both are ready, select picks randomly.
		// Drain concludeCh to avoid a false-negative race.
		select {
		case result = <-c.concludeCh:
		default:
			return &ProtocolError{Phase: PhaseMMS, Message: "connection closed before conclude response"}
		}
	}
	if result != nil {
		c.abortAfterConclude(ctx)
		return result
	}
	return c.release(ctx)
}

// defaultConcludeTimeout is DialOptions.ConcludeTimeout when it is not
// positive.
const defaultConcludeTimeout = 5 * time.Second

// errConcludeTimeout is the cause of the Conclude's bound when
// ConcludeTimeout ended it. It matches context.DeadlineExceeded.
var errConcludeTimeout = fmt.Errorf("conclude not answered within DialOptions.ConcludeTimeout: %w", context.DeadlineExceeded)

func (c *Client) concludeTimeout() time.Duration {
	if d := c.opts.ConcludeTimeout; d > 0 {
		return d
	}
	return defaultConcludeTimeout
}

// concludeEnded is the error of a Conclude whose bound cctx ended: ctx's
// error, or errConcludeTimeout.
func concludeEnded(ctx, cctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return context.Cause(cctx)
}

// Identify sends an MMS Identify request and returns the server's identity.
func (c *Client) Identify(ctx context.Context) (*ServerIdentity, error) {
	invokeID := c.nextInvokeID()

	reqBytes, err := pdu.MarshalIdentifyRequest(invokeID)
	if err != nil {
		return nil, invalidArgf("mms: marshal identify request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceIdentify {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected Identify response, got %s", confirmed.ServiceKind),
		}
	}

	identResp, err := pdu.UnmarshalIdentifyResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}

	c.logger.Debug("mms: identify",
		"invoke_id", invokeID,
		"service", "Identify",
		"vendor", identResp.VendorName,
		"model", identResp.ModelName,
		"revision", identResp.Revision,
	)

	return &ServerIdentity{
		Vendor:   identResp.VendorName,
		Model:    identResp.ModelName,
		Revision: identResp.Revision,
	}, nil
}

// ClientStatusRequest configures the MMS Status request.
// The zero value requests non-extended derivation (the common default).
type ClientStatusRequest struct {
	// ExtendedDerivation requests extended status derivation from the server.
	ExtendedDerivation bool
}

// Status sends an MMS Status request with default parameters
// (ExtendedDerivation = false) and returns the VMD status.
// Use [Client.StatusWithOptions] to control ExtendedDerivation.
func (c *Client) Status(ctx context.Context) (*ServerStatus, error) {
	return c.StatusWithOptions(ctx, ClientStatusRequest{})
}

// StatusWithOptions sends an MMS Status request with the given options.
func (c *Client) StatusWithOptions(ctx context.Context, req ClientStatusRequest) (*ServerStatus, error) {
	invokeID := c.nextInvokeID()

	reqBytes, err := pdu.MarshalStatusRequest(invokeID, req.ExtendedDerivation)
	if err != nil {
		return nil, invalidArgf("mms: marshal status request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceStatus {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected Status response, got %s", confirmed.ServiceKind),
		}
	}

	statusResp, err := pdu.UnmarshalStatusResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}

	c.logger.Debug("mms: status",
		"invoke_id", invokeID,
		"service", "Status",
		"logical", statusResp.VMDLogicalStatus,
		"physical", statusResp.VMDPhysicalStatus,
	)

	return &ServerStatus{
		Logical:  VMDLogicalStatus(statusResp.VMDLogicalStatus),
		Physical: VMDPhysicalStatus(statusResp.VMDPhysicalStatus),
	}, nil
}

// sendConfirmed sends an MMS PDU as a confirmed request, waits for the
// response, verifies the invoke ID, and handles ConfirmedError and
// Reject PDUs. Returns the parsed confirmed response on success.
//
// Every outcome is logged at Debug and reported to [Metrics].
func (c *Client) sendConfirmed(ctx context.Context, invokeID codec.InvokeID, mmsPdu []byte) (*pdu.ConfirmedResponse, error) {
	start := time.Now()
	svc := requestService(mmsPdu)
	var resp *pdu.ConfirmedResponse
	var err error
	if c.serviceAllowed(svc) {
		resp, err = c.doConfirmed(ctx, invokeID, mmsPdu)
	} else {
		err = fmt.Errorf("mms: %s refused by DialOptions.AllowedServices: %w", svc, ErrServiceNotAllowed)
	}
	elapsed := time.Since(start)
	if err != nil {
		c.logger.Debug("mms: request failed", "service", svc.String(), "invoke_id", invokeID, "duration", elapsed, "error", err)
	} else {
		c.logger.Debug("mms: request", "service", svc.String(), "invoke_id", invokeID, "duration", elapsed)
	}
	c.metricsSink().ObserveRequest(RequestEvent{Role: RoleClient, Service: svc, InvokeID: InvokeID(invokeID), Duration: elapsed, Err: err})
	return resp, err
}

// serviceAllowed reports whether DialOptions.AllowedServices permits svc.
func (c *Client) serviceAllowed(svc Service) bool {
	if c.opts.AllowedServices == nil {
		return true
	}
	return slices.Contains(c.opts.AllowedServices, svc)
}

// requestService returns the service of an encoded confirmed request PDU.
func requestService(mmsPdu []byte) Service {
	kind, content, err := pdu.DecodePdu(mmsPdu)
	if err != nil || kind != pdu.PduConfirmedRequest {
		return ServiceUnknown
	}
	_, raw, err := codec.UnmarshalConfirmedRequest(content)
	if err != nil {
		return ServiceUnknown
	}
	return serviceFromTag(raw.Tag)
}

func (c *Client) doConfirmed(ctx context.Context, invokeID codec.InvokeID, mmsPdu []byte) (*pdu.ConfirmedResponse, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	c.mu.Unlock()

	if c.opts.RequestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.opts.RequestTimeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return nil, contextErr(invokeID, err)
	}

	// The server's localDetailCalled bounds what it accepts (ISO 9506-2
	// 8.2, MMS-STK-15): refuse an oversized request before sending it.
	if c.sendLimit > 0 && len(mmsPdu) > c.sendLimit {
		return nil, invalidArgf("mms: request PDU size %d exceeds the server's localDetailCalled %d", len(mmsPdu), c.sendLimit)
	}

	ch, err := c.reserve(ctx, invokeID)
	if err != nil {
		return nil, err
	}

	markSent := func() bool { return c.tracker.MarkSent(invokeID) }
	if onWire, err := c.sendRequest(ctx, isostack.EncodeDataRequest(mmsPdu), markSent); err != nil {
		if errors.Is(err, errRequestEnded) {
			// The request ended (Close, Abort, lost association) before
			// it was written: nothing is on the wire, and whoever removed
			// its tracker entry delivers its result to ch.
			if resp := <-ch; resp.Err != nil {
				return nil, resp.Err
			}
			return nil, c.readerExitErr()
		}
		if !onWire {
			c.tracker.Cancel(invokeID, err)
		} else if ctx.Err() != nil {
			c.watchAbandoned(invokeID)
		}
		if ctx.Err() != nil {
			return nil, contextErr(invokeID, ctx.Err())
		}
		return nil, err
	}

	var resp invoke.Response
	select {
	case resp = <-ch:
	case <-ctx.Done():
		// The request stays outstanding at the server until it answers:
		// its slot is freed when the (discarded) response arrives, or
		// the association ends after AbandonedRequestTimeout.
		c.watchAbandoned(invokeID)
		return nil, contextErr(invokeID, ctx.Err())
	case <-c.readerDone:
		// The reader may have delivered this response just before exiting.
		select {
		case resp = <-ch:
		default:
			err := c.readerExitErr()
			c.tracker.Cancel(invokeID, err)
			return nil, err
		}
	}

	if resp.Err != nil {
		return nil, resp.Err
	}

	return c.processConfirmedPDU(invokeID, pdu.PduKind(resp.Kind), resp.Data)
}

// watchAbandoned starts the AbandonedRequestTimeout (30s by default) of
// a request that was sent and whose caller gave up, and counts it in
// AbandonedRequestStats. When the server has not answered it by then,
// the association ends: its slot would otherwise stay taken
// until the association ends anyway (ISO 9506-2 clause 6.3.1), and with
// a small negotiated max-services-outstanding-calling every later
// request would wait for it. A response that arrives in time removes the
// entry, so the timer then finds nothing to do. The pending requests,
// this one included, fail with the error through stopReader, which
// records it before it frees any slot, so no waiting request is written
// on the ending association.
func (c *Client) watchAbandoned(invokeID codec.InvokeID) {
	if !c.tracker.Abandon(invokeID) {
		return // answered or ended already
	}
	d := c.abandonedRequestTimeout()
	time.AfterFunc(d, func() {
		err := classify(fmt.Errorf("mms: invoke %d unanswered %s after its caller gave up: %w", invokeID, d, ErrInvokeTimeout), ErrClosed)
		if !c.tracker.SentPending(invokeID) {
			return
		}
		c.abandonedTimedOut.Store(true)
		// The reader is cancelled before the transport is closed, and
		// the transport is closed on a goroutine of its own (endTransport):
		// a custom Transport's Close that does not return holds neither
		// this timer goroutine nor the end of the association (Done, Err).
		c.stopReader(err)
		// Logged through the observation queue, after the association
		// ended: no application code runs on this timer goroutine.
		c.rlog().Warn("mms: ending association: abandoned request unanswered", "invoke_id", invokeID, "timeout", d)
	})
}

// reserve registers invokeID as outstanding. At the negotiated
// max-services-outstanding-calling it waits for a slot until ctx ends,
// or fails with ErrMaxOutstanding when FailFastOutstanding is set.
func (c *Client) reserve(ctx context.Context, invokeID codec.InvokeID) (<-chan invoke.Response, error) {
	if c.opts.MMS.FailFastOutstanding {
		_, ch, err := c.tracker.AllocateWithID(invokeID)
		if errors.Is(err, invoke.ErrLimit) {
			return nil, classify(fmt.Errorf("mms: invoke %d: %d requests outstanding, the negotiated max-services-outstanding-calling", invokeID, c.tracker.Limit()), ErrMaxOutstanding)
		}
		if err != nil {
			return nil, fmt.Errorf("mms: allocate invoke ID %d: %w", invokeID, err)
		}
		return ch, nil
	}
	ch, err := c.tracker.Reserve(ctx, invokeID)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, contextErr(invokeID, ctxErr)
		}
		return nil, fmt.Errorf("mms: allocate invoke ID %d: %w", invokeID, err)
	}
	return ch, nil
}

// send writes one PDU; see sendRequest.
func (c *Client) send(ctx context.Context, data []byte) error {
	_, err := c.sendRequest(ctx, data, nil)
	return err
}

// errRequestEnded reports that a request's tracker entry was gone when
// its turn to be written came, so it was not written.
var errRequestEnded = errors.New("mms: request ended before it was sent")

// sendRequest writes one request PDU. Cancelling ctx does not interrupt
// the write: abandoning a PDU half-written would corrupt the stream for
// every other request on the association. Instead the write runs on its
// own goroutine and send returns when ctx is done; a write that has not
// started by then is skipped. The deadline of ctx (RequestTimeout
// included), or SendTimeout when earlier, does bound the write, also for
// a Transport whose Send ignores it (sendBounded). A write that fails,
// or that the bound cuts, leaves the association unusable, so the
// transport is closed, which stops the reader and fails the other pending
// requests with ErrClosed. onWire reports whether the PDU was (or may
// still be) written: false only when the write was skipped.
//
// markSent, when not nil, marks the request's tracker entry sent; it is
// called with the write slot held immediately before the write, so a response read
// from the peer can only complete a request that is on the wire. When it
// reports the entry gone, the write is skipped with errRequestEnded.
func (c *Client) sendRequest(ctx context.Context, data []byte, markSent func() bool) (onWire bool, err error) {
	const (
		pending int32 = iota
		writing
		abandoned
	)
	var state atomic.Int32
	done := make(chan error, 1)
	// reserved: the place of the send-side observation was taken before
	// the write; hooked: it was given. Both belong to the write goroutine.
	var reserved, hooked bool
	// write writes the request with the write slot held and reports
	// whether it was written (or its write attempted).
	write := func() (error, bool) {
		stopped := c.acquireSend(ctx)
		if stopped == nil {
			defer c.releaseSend()
			stopped = c.writeStopped(ctx)
		}
		if stopped != nil || !state.CompareAndSwap(pending, writing) {
			if stopped != nil && state.CompareAndSwap(pending, abandoned) {
				return stopped, false
			}
			return nil, false
		}
		if markSent != nil && !markSent() {
			state.Store(abandoned)
			return errRequestEnded, false
		}
		wctx, cancel := writeContext(ctx)
		defer cancel()
		reserved = c.reserveSendHook()
		err := c.sendBounded(wctx, data)
		if err != nil && !errors.Is(err, ErrOutcomeUnknown) {
			c.endTransport()
			err = classify(fmt.Errorf("mms: send request: %w", err), ErrClosed)
		}
		return err, true
	}
	go func() {
		returned := false
		defer func() {
			if !returned {
				// The transport's Send called runtime.Goexit: whether the
				// request is on the wire is unknown, and this goroutine
				// cannot report it. The association ends. The record goes
				// through the observation queue: no application code runs
				// here.
				err := classify(fmt.Errorf("mms: send request: %w", errCallbackExited), ErrClosed)
				if reserved && !hooked {
					c.obs.fill(nil, 0) // the transport's Send did not return
				}
				c.endTransport()
				c.rlog().Error("mms: a callback called runtime.Goexit on the writer; association ended", "error", err)
				done <- err // buffered; nothing was sent on done yet
			}
		}()
		err, written := write()
		if written {
			// The RawHook runs after the write slot is released: a hook
			// that blocks holds only this request, and one that calls
			// Abort or Close does not wait for itself.
			hooked = true
			c.sendHook(data, reserved)
		}
		returned = true
		done <- err
	}()
	select {
	case err := <-done:
		return err == nil || state.Load() == writing, err
	case <-ctx.Done():
		// Either the write is skipped, or the PDU is on its way and the
		// response will be discarded.
		state.CompareAndSwap(pending, abandoned)
		return state.Load() == writing, ctx.Err()
	}
}

// contextEnded returns ctx.Err(), or context.DeadlineExceeded once the
// deadline of ctx has passed, also before its timer has fired.
// writeStopped returns why a request must not be written, or nil. After
// Close or Abort started, or the reader stopped, nothing more is written:
// no request follows a Conclude-Request (ISO 9506-2 clause 8.4), and an
// ended association takes none. A request whose context ended while it
// waited for the writer is skipped: nothing of it is on the wire.
func (c *Client) writeStopped(ctx context.Context) error {
	c.mu.Lock()
	stopped := c.readerErr
	if stopped == nil && c.closed {
		stopped = ErrClosed
	}
	c.mu.Unlock()
	if stopped != nil {
		return stopped
	}
	return contextEnded(ctx)
}

func contextEnded(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok && !time.Now().Before(dl) {
		return context.DeadlineExceeded
	}
	return nil
}

// writeContext is ctx without its cancellation but with its deadline, if
// any: a write is not abandoned half-way when the caller gives up, but it
// does not outlast the caller's deadline.
func writeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	wctx := context.WithoutCancel(ctx)
	if dl, ok := ctx.Deadline(); ok {
		return context.WithDeadline(wctx, dl)
	}
	return wctx, func() {}
}

// contextErr wraps a context error for a request; deadline expiry also
// matches ErrInvokeTimeout.
func contextErr(invokeID codec.InvokeID, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return classify(fmt.Errorf("mms: invoke %d: %w", invokeID, err), ErrInvokeTimeout)
	}
	return fmt.Errorf("mms: %w", err)
}

func (c *Client) processConfirmedPDU(invokeID codec.InvokeID, kind pdu.PduKind, content []byte) (*pdu.ConfirmedResponse, error) {
	switch kind {
	case pdu.PduConfirmedResponse:
		confirmed, err := pdu.DecodeConfirmedResponse(content)
		if err != nil {
			return nil, decodeErrorf("mms: %w", err)
		}
		if confirmed.InvokeID != invokeID {
			return nil, &ProtocolError{
				Phase:   PhaseMMS,
				Message: fmt.Sprintf("confirmed response invoke ID mismatch: expected %d, got %d", invokeID, confirmed.InvokeID),
			}
		}
		return confirmed, nil

	case pdu.PduConfirmedError:
		return nil, c.handleConfirmedError(invokeID, content)

	case pdu.PduReject:
		return nil, c.handleReject(invokeID, content)

	default:
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("unexpected PDU type %s for confirmed request", kind),
		}
	}
}

func (c *Client) handleConfirmedError(expectedID codec.InvokeID, content []byte) error {
	ce, err := pdu.DecodeConfirmedError(content)
	if err != nil {
		return decodeErrorf("mms: decode confirmed error: %w", err)
	}
	if ce.InvokeID != expectedID {
		return &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("confirmed error invoke ID mismatch: sent %d, received %d", expectedID, ce.InvokeID),
		}
	}
	se := serviceErrorFromWire(ce.Detail, InvokeID(ce.InvokeID))
	se.ModifierPosition = ce.ModifierPosition
	return se
}

// serviceErrorFromWire converts a decoded ServiceError (ISO 9506-2
// clause 7.4.1) to the public error.
func serviceErrorFromWire(w pdu.ServiceErrorWire, invokeID InvokeID) *ServiceError {
	se := &ServiceError{
		Class:          ErrorClass(w.ErrorClass),
		Code:           w.ErrorCode,
		InvokeID:       invokeID,
		AdditionalCode: w.AdditionalCode,
	}
	if w.AdditionalDescription != nil {
		se.AdditionalDescription = *w.AdditionalDescription
	}
	if w.ServiceSpecific != nil {
		se.ServiceSpecific = &ServiceSpecificInfo{
			Kind:     w.ServiceSpecific.Kind,
			Raw:      bytes.Clone(w.ServiceSpecific.Raw),
			HasValue: w.ServiceSpecific.HasValue,
			Value:    w.ServiceSpecific.Value,
		}
	}
	return se
}

func (c *Client) handleReject(expectedID codec.InvokeID, content []byte) error {
	rj, err := pdu.DecodeRejectPDU(content)
	if err != nil {
		return decodeErrorf("mms: decode reject: %w", err)
	}
	if rj.HasInvokeID && rj.InvokeID != expectedID {
		return &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("reject invoke ID mismatch: sent %d, received %d", expectedID, rj.InvokeID),
		}
	}

	return &RejectError{
		Type:        RejectType(rj.RejectType),
		Reason:      rj.RejectReason,
		InvokeID:    InvokeID(rj.InvokeID),
		HasInvokeID: rj.HasInvokeID,
	}
}

// OnInformationReport registers a handler for incoming InformationReport
// PDUs from the server. Only one handler may be registered at a time;
// subsequent calls replace the previous handler. Passing nil unregisters
// the handler.
func (c *Client) OnInformationReport(handler InformationReportHandler) {
	c.reportMu.Lock()
	c.reportHandler = handler
	c.reportMu.Unlock()
}

// SetInformationReportInterceptor registers an interceptor that sees
// every queued InformationReport first, before the
// [InformationReportHandler]. A report it consumes (returns true) does
// not reach the handler; any other report goes on as usual.
//
// Since v1.19.0 the interceptor runs on the report delivery goroutine,
// like the handler: it is application code, and the client runs no
// application code on its reader. It is therefore no longer ordered
// against confirmed responses (a response read after a report may reach
// its caller before the interceptor sees the report), and a report it
// would consume can be lost by a full report queue, announced in
// [InformationReportIndication.LostBefore] and counted in
// [ReportStats.Lost], as any queued report. Before v1.19.0 it ran on the
// reader, and an interceptor that blocked held every response of the
// association. Reports matched by a [ReportWatch] never reach it.
//
// One that does not return normally is logged at Error level with its
// stack and consumes nothing. It may call any method of the client;
// Close waits for an interceptor that is running within its bounds;
// Abort does not wait for one that was running when it was called.
// Subsequent calls replace the previous interceptor; nil removes it.
//
// Deprecated: an interceptor no longer gives the order it gave before
// v1.19.0. For reports whose order against a confirmed response matters,
// such as the IEC 61850 LastApplError that a server sends before the
// negative response to a control write (IEC 61850-8-1:2011 20.8.5), use
// [Client.WatchReports], which correlates them on the reader without
// running application code. For the other reports use
// [Client.OnInformationReport].
func (c *Client) SetInformationReportInterceptor(interceptor InformationReportInterceptor) {
	c.reportMu.Lock()
	c.reportInterceptor = interceptor
	c.reportMu.Unlock()
}

func (c *Client) nextInvokeID() codec.InvokeID {
	return c.tracker.NextID()
}

// readerExitErr reports why the reader loop exited. Requests issued after
// that can never complete.
func (c *Client) readerExitErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readerErr != nil {
		return c.readerErr
	}
	return ErrClosed
}

// stopReader records why the reader loop is exiting, fails the pending
// requests, cancels the reader and closes the transport (endTransport):
// with no reader the association can never complete another request, and
// a write stalled on a peer that stopped reading would otherwise hold the
// write slot for good. It runs no application code: the transport's Close
// runs on a goroutine of its own.
func (c *Client) stopReader(err error) {
	c.mu.Lock()
	if c.readerErr == nil {
		c.readerErr = err // the first reason stands
	}
	c.mu.Unlock()
	c.tracker.Close(err)
	if c.readerCancel != nil { // nil only for a client built without a reader
		c.readerCancel() // a read that does not end when the transport closes
	}
	c.endTransport()
}

// checkPDUSize enforces the negotiated maximum on an MMS PDU. The limit
// applies to the MMS PDU itself, not to the session/presentation framing
// around it.
//
// The receive limit is this client's own localDetailCalling: the server
// must not send more (ISO 9506-2 8.2, MMS-STK-15).
func (c *Client) checkPDUSize(mmsPayload []byte) error {
	limit := c.recvLimit
	if limit <= 0 {
		limit = c.maxPDUSize
	}
	if limit > 0 && len(mmsPayload) > limit {
		return invalidPDUf("mms: received PDU size %d exceeds negotiated max %d", len(mmsPayload), limit)
	}
	return nil
}

func (c *Client) readerLoop(ctx context.Context) {
	defer func() {
		c.mu.Lock()
		exited := c.readerErr == nil && !c.closed
		c.mu.Unlock()
		if exited {
			// Every return of the loop records why it stopped, or is a
			// Close: the loop ended in a callback on this goroutine that
			// called runtime.Goexit. The association cannot go on
			// without a reader.
			err := classify(fmt.Errorf("mms: reader: %w", errCallbackExited), ErrClosed)
			c.rlog().Error("mms: a callback called runtime.Goexit on the reader; association ended", "error", err)
			c.stopReader(err)
		}
		c.mu.Lock()
		err := c.readerErr
		if c.closed {
			err = nil // ended by Close or Abort
		}
		c.mu.Unlock()
		// The reader runs no application code: the ConnectionClosed
		// observation of a Metrics goes through the observation queue
		// (a Metrics always has one).
		if c.obs != nil {
			var closed func()
			if c.opts.Metrics != nil {
				closed = func() {
					c.metricsSink().ObserveConnection(ConnectionEvent{Role: RoleClient, State: ConnectionClosed, RemoteAddr: c.remote, Err: err})
				}
			}
			c.obs.finish(closed)
		}
		c.watches.end()
		c.reports.close()
		close(c.readerDone)
	}()

	for {
		rawData, err := c.transportReceive(ctx)
		if err == nil && c.opts.RawHook != nil {
			c.recvHook(rawData)
		}
		if err != nil {
			c.rlog().Debug("mms: reader loop stopped", "error", err)
			c.stopReader(fmt.Errorf("%w: connection read: %w", ErrClosed, err))
			return
		}

		mmsPayload, err := isostack.DecodeDataResponse(rawData)
		if errors.Is(err, isostack.ErrPeerReleased) {
			c.rlog().Info("mms: association ended by peer", "error", err)
			c.stopReader(fmt.Errorf("%w: %w", ErrClosed, err))
			return
		}
		if err != nil {
			c.anomalies.Add(1)
			c.rlog().Debug("mms: reader loop decode error", "error", err)
			c.stopReader(classify(decodeErrorf("mms: %w", err), ErrClosed))
			return
		}
		if err := c.checkPDUSize(mmsPayload); err != nil {
			c.anomalies.Add(1)
			c.rlog().Debug("mms: reader loop PDU size error", "error", err)
			c.stopReader(classify(err, ErrClosed))
			return
		}

		kind, content, err := pdu.DecodePdu(mmsPayload)
		if err != nil {
			if c.rejectMalformed(ctx, mmsPayload, err) {
				continue
			}
			c.anomalies.Add(1)
			c.rlog().Debug("mms: reader loop PDU error", "error", err)
			c.stopReader(classify(decodeErrorf("mms: decode PDU: %w", err), ErrClosed))
			return
		}

		if kind != pdu.PduUnconfirmed {
			c.reports.resetWait()
		}
		switch kind {
		case pdu.PduConfirmedResponse:
			c.dispatchConfirmed(kind, content)

		case pdu.PduConfirmedError:
			c.dispatchConfirmed(kind, content)

		case pdu.PduReject:
			c.dispatchConfirmed(kind, content)

		case pdu.PduUnconfirmed:
			c.dispatchUnconfirmed(ctx, content)

		case pdu.PduConcludeResponse, pdu.PduConcludeError:
			// A Conclude-Response or Conclude-ErrorPDU answers the
			// Conclude-Request of Close (ISO 9506-2 clause 8.4). Without
			// a Close in progress it ends the association like a read
			// error: pending requests fail and the transport is closed.
			c.mu.Lock()
			closing := c.closed
			c.mu.Unlock()
			if !closing {
				c.anomalies.Add(1)
				c.rlog().Warn("mms: conclude PDU without a Conclude-Request", "kind", kind)
				c.stopReader(classify(&ProtocolError{
					Phase:   PhaseMMS,
					Message: fmt.Sprintf("%s without a Conclude-Request", kind),
				}, ErrClosed))
				return
			}
			var concludeErr error
			if kind == pdu.PduConcludeError {
				// Conclude-ErrorPDU ::= ServiceError (ISO 9506-2 clause
				// 8.4.3); Close reports it as a *ServiceError.
				concludeErr = c.concludeError(content)
				c.rlog().Warn("mms: server rejected conclude", "error", concludeErr)
			}
			select {
			case c.concludeCh <- concludeErr:
			default:
			}
			return

		default:
			c.anomalies.Add(1)
			c.rlog().Warn("mms: reader loop unexpected PDU", "kind", kind)
		}
	}
}

func (c *Client) dispatchConfirmed(kind pdu.PduKind, content []byte) {
	invokeID, err := pdu.ExtractInvokeIDFor(kind, content)
	if err != nil {
		c.dispatchWithoutInvokeID(kind, content, err)
		return
	}

	resp := invoke.Response{
		InvokeID: invokeID,
		Kind:     int(kind),
		Data:     content,
	}

	if !c.tracker.CompleteSent(invokeID, resp) {
		c.mu.Lock()
		closing := c.closed
		c.mu.Unlock()
		if closing {
			c.rlog().Debug("mms: discarding late response during shutdown", "invoke_id", invokeID)
		} else {
			c.anomalies.Add(1)
			c.rlog().Warn("mms: reader got response for unknown invoke ID", "invoke_id", invokeID)
		}
	}
}

// dispatchWithoutInvokeID handles a confirmed-service PDU without a
// usable invoke ID. ISO 9506-2 clause 8.6 makes originalInvokeID of a
// RejectPDU OPTIONAL: such a Reject is delivered to the only outstanding
// request, or fails all outstanding requests when several are pending,
// rather than leaving them to time out (MMS-PDU-07). A response or error
// whose invoke ID cannot be read fails the only outstanding request with a
// decode error. Only requests already written count: the peer cannot
// answer or reject a request it has not received, so a request still
// waiting to be written is left to be sent and answered.
func (c *Client) dispatchWithoutInvokeID(kind pdu.PduKind, content []byte, extractErr error) {
	if kind == pdu.PduReject {
		if rj, err := pdu.DecodeRejectPDU(content); err == nil && !rj.HasInvokeID {
			if id, ok := c.tracker.Sole(); ok {
				c.tracker.CompleteSent(id, invoke.Response{Kind: int(kind), Data: content})
				return
			}
			rejErr := &RejectError{Type: RejectType(rj.RejectType), Reason: rj.RejectReason}
			c.rlog().Warn("mms: reject without invoke ID", "error", rejErr)
			c.tracker.CancelSent(rejErr)
			return
		}
	}
	c.anomalies.Add(1)
	c.rlog().Warn("mms: reader cannot extract invoke ID", "kind", kind, "error", extractErr)
	if id, ok := c.tracker.Sole(); ok {
		c.tracker.CompleteSent(id, invoke.Response{Err: decodeErrorf("mms: %s without a valid invoke ID: %w", kind, extractErr)})
	}
}

// rejectMalformed handles an MMS PDU that does not decode but whose
// invoke ID can be read: the request it answers fails with a decode
// error, the PDU is rejected (ISO 9506-2 clause 8.6; IEC 61850-8-1
// clause 8.1.3.4.1 leaves the content of a Reject for a mal-formed PDU a
// local issue) and the association continues. It reports false when the
// invoke ID cannot be recovered.
func (c *Client) rejectMalformed(ctx context.Context, mmsPayload []byte, decodeErr error) bool {
	kind, id, ok := pdu.RecoverInvokeID(mmsPayload)
	if !ok {
		return false
	}
	c.anomalies.Add(1)
	c.rlog().Warn("mms: rejecting malformed PDU", "kind", kind, "invoke_id", id, "error", decodeErr)
	c.tracker.CompleteSent(id, invoke.Response{Err: decodeErrorf("mms: decode %s: %w", kind, decodeErr)})
	rejectType := 0
	switch kind {
	case pdu.PduConfirmedResponse:
		rejectType = int(RejectConfirmedResponse)
	case pdu.PduConfirmedError:
		rejectType = int(RejectConfirmedError)
	default:
		return true // a RejectPDU is not rejected
	}
	c.sendReject(ctx, codec.MarshalRejectPDU(id, rejectType, 0))
	return true
}

// sendReject sends a RejectPDU best-effort, bounded by rejectSendTimeout.
func (c *Client) sendReject(ctx context.Context, rejectPDU []byte) {
	sctx, cancel := context.WithTimeout(ctx, rejectSendTimeout)
	defer cancel()
	if err := c.send(sctx, isostack.EncodeDataRequest(rejectPDU)); err != nil {
		c.rlog().Debug("mms: send reject", "error", err)
	}
}

// rejectSendTimeout bounds how long the reader waits to queue a Reject.
const rejectSendTimeout = 5 * time.Second

func (c *Client) dispatchUnconfirmed(ctx context.Context, content []byte) {
	report, err := pdu.UnmarshalInformationReport(content)
	if err != nil {
		c.anomalies.Add(1)
		c.rlog().Warn("mms: reader cannot decode InformationReport", "error", err)
		return
	}
	// A report nested deeper than the negotiated level is not delivered
	// and is rejected (ISO 9506-2 clause 6.4; clause 8.6 unconfirmedPDU
	// max-recursion-exceeded).
	if limit, n := c.nestingLimit(), dataListNesting(report.Values); limit > 0 && n > limit {
		c.anomalies.Add(1)
		c.rlog().Warn("mms: rejecting InformationReport nested deeper than negotiated", "nesting", n, "max", limit)
		c.sendReject(ctx, codec.MarshalRejectPDUNoInvokeID(int(RejectUnconfirmed), rejectUnconfirmedMaxRecursion))
		return
	}

	indication, err := c.infoReportToIndication(report)
	if err != nil {
		c.anomalies.Add(1)
		c.rlog().Warn("mms: reader cannot convert InformationReport", "error", err)
		return
	}

	// Protocol correlation: a report that names a variable of an open
	// ReportWatch goes to the watch, here, before the next PDU is read,
	// and runs no application code.
	if c.watches.offer(indication) {
		return
	}
	if h, i := c.receiversOf(); h == nil && i == nil {
		return
	}
	c.queueReport(ctx, indication, len(content))
}

// receiversOf returns the registered InformationReportHandler and
// InformationReportInterceptor; either may be nil.
func (c *Client) receiversOf() (InformationReportHandler, InformationReportInterceptor) {
	c.reportMu.RLock()
	defer c.reportMu.RUnlock()
	return c.reportHandler, c.reportInterceptor
}

// deliverReport offers one report to the registered interceptor and then,
// unless the interceptor consumed it, to the handler, accounted to the
// goroutine that runs them (acct, the report delivery goroutine). A
// callback that does not return normally is logged with its stack
// through the reader's logger; an interceptor that does so consumes
// nothing. It reports false when neither is registered.
func (c *Client) deliverReport(acct *appAccount, indication *InformationReportIndication) bool {
	handler, interceptor := c.receiversOf()
	if handler == nil && interceptor == nil {
		return false
	}
	acct.run(func() {
		consumed := false
		if interceptor != nil {
			_ = guard(c.logger, "InformationReportInterceptor", func() { consumed = interceptor(indication) })
		}
		if !consumed && handler != nil {
			_ = guard(c.logger, "InformationReportHandler", func() { handler(indication) })
		}
	})
	return true
}

// reportDropped reports the n-th report the full queue lost to a
// ReportDropObserver, through the observation queue (with a Metrics there
// always is one).
func (c *Client) reportDropped(full ReportQueueFull, n uint64) {
	c.rlog().Debug("mms: report queue full, report dropped", "dropped", n)
	if o, ok := c.metricsSink().(ReportDropObserver); ok && c.obs != nil {
		c.obs.put(func() {
			o.ObserveReportDropped(ReportDroppedEvent{RemoteAddr: c.remote, Full: full, Dropped: n})
		}, 0)
	}
}

// isClosed reports whether Close or Abort has started.
func (c *Client) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *Client) infoReportToIndication(r *pdu.InformationReportWire) (*InformationReportIndication, error) {
	ind := &InformationReportIndication{}

	if r.ListName != nil {
		n, err := wireNameToObjectName(*r.ListName)
		if err != nil {
			return nil, fmt.Errorf("list name: %w", err)
		}
		ind.ListName = &n
	}

	for i, v := range r.Variables {
		on, err := wireNameToObjectName(v)
		if err != nil {
			return nil, fmt.Errorf("variable [%d]: %w", i, err)
		}
		ind.Variables = append(ind.Variables, on)
	}

	for i, dv := range r.Values {
		val, err := dataValueToValue(dv)
		if err != nil {
			return nil, fmt.Errorf("value [%d]: %w", i, err)
		}
		ind.Values = append(ind.Values, val)
	}

	return ind, nil
}

// acquireSend takes the write slot, waiting for it until ctx ends.
func (c *Client) acquireSend(ctx context.Context) error {
	select {
	case c.sendSem <- struct{}{}:
		return nil
	default:
	}
	select {
	case c.sendSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) releaseSend() { <-c.sendSem }

// sendControl writes one association-control PDU (association,
// Conclude, A-RELEASE, ABRT) on the caller's goroutine: the write slot is
// taken within ctx, the PDU written and the slot released; then the
// RawHook sees it.
func (c *Client) sendControl(ctx context.Context, data []byte) error {
	return c.writeControl(ctx, data, true)
}

// sendReleaseControl writes a PDU of the release that Close makes after
// the Conclude, once the reader stopped reading (the RLRQ, or the ABRT
// after a refused Conclude or an invalid release answer). Its send-side
// observation goes into the place that Close holds in the observation
// queue (holdRelease), before the ConnectionClosed observation; without
// that place it is dropped and counted.
func (c *Client) sendReleaseControl(ctx context.Context, data []byte) error {
	return c.writeControl(ctx, data, false)
}

// writeControl implements sendControl; observe tells whether the
// send-side observation may take a place in the observation queue, and
// is false for the PDUs of Close's release.
func (c *Client) writeControl(ctx context.Context, data []byte, observe bool) error {
	if err := c.acquireSend(ctx); err != nil {
		return err
	}
	reserved, hooked := observe && c.reserveSendHook(), false
	defer func() {
		if reserved && !hooked {
			c.obs.fill(nil, 0) // the transport's Send did not return
		}
	}()
	err := c.sendBounded(ctx, data)
	c.releaseSend()
	hooked = true
	if !observe && c.obs != nil {
		c.releaseHook(RawHookSend, data)
		return err
	}
	c.sendHook(data, reserved)
	return err
}

// sendBounded calls the Transport's Send on a goroutine of its own and
// waits for it at most DialOptions.SendTimeout, and until ctx ends: a
// custom Transport whose Send ignores both its context and Close cannot
// hold the caller (a request's writer, Dial, Close or Abort). When Send
// has not returned by then, it is abandoned and counted, the association
// ends (sendAbandoned) and the error matches ErrOutcomeUnknown, ErrClosed
// and the cause (context.DeadlineExceeded at SendTimeout). A Send that
// calls runtime.Goexit ends the calling goroutine as before, as if it had
// run there.
func (c *Client) sendBounded(ctx context.Context, data []byte) error {
	sctx, cancel := context.WithTimeoutCause(ctx, c.sendTimeout(), errSendTimeout)
	defer cancel()
	const (
		running int32 = iota
		returned
		abandoned
	)
	var state atomic.Int32
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		ok := false
		defer func() {
			if !ok {
				close(exited)
			}
			if !state.CompareAndSwap(running, returned) {
				c.shutdown.callsRunning.Add(-1)
			}
		}()
		var err error
		if cbErr := guard(c.rlog(), "Transport.Send", func() { err = c.conn.Send(sctx, data) }); cbErr != nil {
			err = cbErr
		}
		ok = true
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-exited:
		runtime.Goexit()
	case <-sctx.Done():
	}
	if testHookSendBound != nil {
		testHookSendBound()
	}
	c.shutdown.callsRunning.Add(1)
	if !state.CompareAndSwap(running, abandoned) {
		// Send returned (or exited) as the bound came.
		c.shutdown.callsRunning.Add(-1)
		select {
		case err := <-done:
			return err
		case <-exited:
			runtime.Goexit()
		}
	}
	c.shutdown.calls.Add(1)
	err := classify(fmt.Errorf("mms: send not returned: %w", context.Cause(sctx)), ErrOutcomeUnknown, ErrClosed)
	c.sendAbandoned(err)
	return err
}

// associationEnded returns why the association ended (the reader stopped
// on an error, or a Send was abandoned), or nil.
func (c *Client) associationEnded() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readerErr
}

// sendAbandoned ends the association after a Send was abandoned: the
// pending requests fail with err, nothing more is written, the reader is
// cancelled and the transport closed on a goroutine of its own (its
// Close may not return either). The record goes through the observation
// queue. During the association (Dial or NewClient) there is no tracker
// and no reader yet: the transport is closed and the error returned.
func (c *Client) sendAbandoned(err error) {
	c.mu.Lock()
	if c.readerErr == nil {
		c.readerErr = err
	}
	c.mu.Unlock()
	if c.tracker != nil {
		c.tracker.Close(err)
	}
	if c.readerCancel != nil {
		c.readerCancel()
	}
	c.endTransport()
	c.rlog().Warn("mms: ending association: transport Send not returned", "timeout", c.sendTimeout())
}

// testHookSendBound, when set by a test, runs when a Send's bound ended,
// before the Send is abandoned.
var testHookSendBound func()

// errSendTimeout is the cause of a Send's bound when SendTimeout ended
// it. It matches context.DeadlineExceeded.
var errSendTimeout = fmt.Errorf("send not returned within DialOptions.SendTimeout: %w", context.DeadlineExceeded)

func (c *Client) sendTimeout() time.Duration {
	if d := c.opts.SendTimeout; d > 0 {
		return d
	}
	return defaultSendTimeout
}

// defaultSendTimeout is the default of DialOptions.SendTimeout.
const defaultSendTimeout = 5 * time.Second

// holdRelease takes, before Close sends the Conclude and while the reader
// runs, a place in the observation queue for the RawHook observations of
// the release that Close makes once the reader stopped reading, so that
// they are delivered before the ConnectionClosed observation. It reports
// whether it took one; endRelease gives it back.
func (c *Client) holdRelease() bool {
	if c.obs == nil || c.opts.RawHook == nil || !c.obs.reserve() {
		return false
	}
	c.obs.beginRelease()
	c.releaseHeld.Store(true)
	return true
}

func (c *Client) endRelease(held bool) {
	if held {
		c.releaseHeld.Store(false)
		c.obs.fill(nil, 0)
		c.obs.endRelease()
	}
}

// releaseHook queues the RawHook observation of a PDU of Close's release
// in the place Close holds; without it the observation is dropped and
// counted.
func (c *Client) releaseHook(direction string, data []byte) {
	if c.opts.RawHook == nil {
		return
	}
	if !c.releaseHeld.Load() {
		c.obs.dropped.Add(1)
		return
	}
	owned := bytes.Clone(data)
	c.obs.putHeld(func() { c.rawHook(direction, owned) }, len(owned))
}

// reserveSendHook takes, with an observation queue and a RawHook, the
// place of the send-side observation of a PDU whose write starts now, so
// that the observation is delivered before the reader's last one also
// when the reader ends before the writer queues it. It reports false
// without a queue or a RawHook, and once the reader has ended.
func (c *Client) reserveSendHook() bool {
	return c.obs != nil && c.opts.RawHook != nil && c.obs.reserve()
}

// sendHook calls DialOptions.RawHook, if set, for a PDU whose write was
// attempted, with a copy of it that the hook owns. No lock of the client
// is held. With an observation queue it fills the place reserved before
// the write; without one (the reader had ended) the observation is
// dropped and counted.
func (c *Client) sendHook(data []byte, reserved bool) {
	if c.opts.RawHook == nil {
		return
	}
	owned := bytes.Clone(data)
	if c.obs != nil {
		if !reserved {
			c.obs.dropped.Add(1)
			return
		}
		c.obs.fill(func() { c.rawHook(RawHookSend, owned) }, len(owned))
		return
	}
	c.rawHook(RawHookSend, owned)
}

// recvHook queues the DialOptions.RawHook observation of a PDU the reader
// read, with a copy (with a RawHook there always is an observation
// queue).
func (c *Client) recvHook(data []byte) {
	owned := bytes.Clone(data)
	c.obs.put(func() { c.rawHook(RawHookRecv, owned) }, len(owned))
}

// transportReceive is the Transport's Receive; a panic of it is recovered,
// logged and returned as an error matching ErrCallbackFailed.
func (c *Client) transportReceive(ctx context.Context) (data []byte, err error) {
	if cbErr := guard(c.rlog(), "Transport.Receive", func() { data, err = c.conn.Receive(ctx) }); cbErr != nil {
		return nil, cbErr
	}
	return data, err
}

// receiveGraceRaw is how long a Receive of receiveBounded may take to
// return once its context ended and the transport is closed.
const receiveGraceRaw = 100 * time.Millisecond

// receiveBounded calls the Transport's Receive on a goroutine of its own
// and waits for it until ctx ends: the transport is then closed, and a
// Receive that has returned for neither within receiveGraceRaw is
// abandoned and counted, so that a custom Transport whose Receive ignores
// both its context and Close holds neither NewClient nor Close. A Receive
// that calls runtime.Goexit ends the calling goroutine, as if it had run
// there.
func (c *Client) receiveBounded(ctx context.Context) ([]byte, error) {
	const (
		running int32 = iota
		returned
		abandoned
	)
	var (
		state  atomic.Int32
		data   []byte
		err    error
		exited = true
	)
	done := make(chan struct{})
	go func() {
		defer func() {
			if !state.CompareAndSwap(running, returned) {
				c.shutdown.callsRunning.Add(-1)
			}
			close(done)
		}()
		data, err = c.transportReceive(ctx)
		exited = false
	}()
	ended := false
	select {
	case <-done:
	case <-ctx.Done():
		ended = true
		c.closeConn()
		t := time.NewTimer(receiveGraceRaw)
		defer t.Stop()
		select {
		case <-done:
		case <-t.C:
			c.shutdown.callsRunning.Add(1)
			if state.CompareAndSwap(running, abandoned) {
				c.shutdown.calls.Add(1)
				return nil, fmt.Errorf("mms: transport Receive not returned: %w", endedError(ctx, nil))
			}
			c.shutdown.callsRunning.Add(-1)
			<-done // it returned as the bound came
		}
	}
	if exited {
		runtime.Goexit()
	}
	if ended {
		// The transport is closed: what Receive returned is lost, and an
		// error of it may be only that of the Close above.
		return nil, endedError(ctx, err)
	}
	return data, err
}

// endedError returns an error that matches the Err and the Cause of ctx,
// which has ended, and err unless that is nil.
func endedError(ctx context.Context, err error) error {
	for _, e := range []error{context.Cause(ctx), ctx.Err()} {
		switch {
		case err == nil:
			err = e
		case !errors.Is(err, e):
			err = fmt.Errorf("%w: %w", e, err)
		}
	}
	return err
}

func (c *Client) receiveRaw(ctx context.Context) ([]byte, error) {
	data, err := c.receiveBounded(ctx)
	if err != nil {
		return nil, err
	}
	if c.obs != nil {
		// With an observation queue the client reads here only after its
		// reader stopped reading (the release of Close): the observation
		// goes into the place Close holds, as the send-side one of the
		// release request does (sendReleaseControl).
		c.releaseHook(RawHookRecv, data)
		return data, nil
	}
	// Before the reader runs (the association, on the goroutine of Dial
	// or NewClient), the hook is called on the caller's goroutine.
	c.rawHook(RawHookRecv, data)
	return data, nil
}

// rawHook calls DialOptions.RawHook, if set. A hook that does not return
// normally is logged with its stack; the PDU is sent or processed as
// usual.
func (c *Client) rawHook(direction string, data []byte) {
	if hook := c.opts.RawHook; hook != nil {
		_ = guard(c.logger, "RawHook", func() { hook(direction, data) })
	}
}

// ReadRequest specifies what to read from the MMS server.
// Set DomainID and ItemID to read a single named variable.
type ReadRequest struct {
	DomainID DomainID
	ItemID   ItemID
}

// ReadResult holds the result of an MMS Read operation.
type ReadResult struct {
	Value *Value
}

// AccessResult represents the outcome for a single variable in a
// multi-variable Read response.
type AccessResult struct {
	// Value holds the read data on success. Nil when ErrorCode is not DataAccessErrorNone.
	Value *Value
	// ErrorCode is DataAccessErrorNone on success. When Value is nil the server
	// reported a per-variable data access error with this code.
	ErrorCode DataAccessErrorCode
}

// Read sends an MMS Read request for a single named variable and
// returns the read value. If the server reports a per-variable data
// access error, Read returns a [*DataAccessError].
func (c *Client) Read(ctx context.Context, req ReadRequest) (*ReadResult, error) {
	if req.DomainID == "" {
		return nil, invalidArgf("mms: read: empty DomainID")
	}
	if req.ItemID == "" {
		return nil, invalidArgf("mms: read: empty ItemID")
	}

	results, err := c.ReadMultiple(ctx, []ObjectName{
		{Scope: ObjectScopeDomain, Domain: req.DomainID, ItemID: req.ItemID},
	})
	if err != nil {
		return nil, err
	}
	r := results[0]
	if r.Value == nil {
		return nil, &DataAccessError{Code: r.ErrorCode}
	}
	return &ReadResult{Value: r.Value}, nil
}

// ReadMultiple sends an MMS Read request for multiple named variables
// in a single PDU. Returns one [AccessResult] per variable in the
// same order as the input. Each result is either a value or a
// per-variable [DataAccessErrorCode].
//
// All three naming scopes are supported via [ObjectName.Scope]:
// VMD-specific, domain-specific, and association-specific.
func (c *Client) ReadMultiple(ctx context.Context, variables []ObjectName) ([]AccessResult, error) {
	for i, v := range variables {
		if err := validateObjectName(v); err != nil {
			return nil, invalidArgf("mms: read: variable [%d]: %w", i, err)
		}
	}

	invokeID := c.nextInvokeID()

	wireVars := make([]pdu.ObjectNameWire, len(variables))
	for i, v := range variables {
		wireVars[i] = objectNameToWire(v)
	}

	reqBytes, err := pdu.MarshalReadRequest(invokeID, wireVars)
	if err != nil {
		return nil, invalidArgf("mms: marshal read request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceRead {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected Read response, got %s", confirmed.ServiceKind),
		}
	}

	dataValues, err := pdu.UnmarshalReadResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}
	if err := c.checkResponseNesting(ctx, invokeID, "read", dataListNesting(dataValues)); err != nil {
		return nil, err
	}

	if len(dataValues) != len(variables) {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("read response: expected %d results, got %d", len(variables), len(dataValues)),
		}
	}

	results := make([]AccessResult, len(dataValues))
	for i, dv := range dataValues {
		if dv.Tag == pdu.TagDataAccessError {
			code, err := decodeDataAccessError(dv.ErrCode)
			if err != nil {
				return nil, decodeErrorf("mms: read result [%d]: %w", i, err)
			}
			results[i] = AccessResult{ErrorCode: code}
		} else {
			val, err := dataValueToValue(dv)
			if err != nil {
				return nil, decodeErrorf("mms: read result [%d]: %w", i, err)
			}
			results[i] = AccessResult{Value: val, ErrorCode: DataAccessErrorNone}
		}
	}

	c.logger.Debug("mms: read",
		"invoke_id", invokeID,
		"service", "Read",
		"variables", len(variables),
		"results", len(results),
	)

	return results, nil
}

// WriteRequest specifies what to write to the MMS server.
type WriteRequest struct {
	DomainID DomainID
	ItemID   ItemID
	Value    *Value
}

// WriteResult holds the result of an MMS Write operation.
type WriteResult struct{}

// Write sends an MMS Write request for a single named variable.
// If the server reports a per-variable data access error, Write
// returns a [*DataAccessError].
func (c *Client) Write(ctx context.Context, req WriteRequest) (*WriteResult, error) {
	if req.DomainID == "" {
		return nil, invalidArgf("mms: write: empty DomainID")
	}
	if req.ItemID == "" {
		return nil, invalidArgf("mms: write: empty ItemID")
	}
	if req.Value == nil {
		return nil, invalidArgf("mms: write: nil Value")
	}

	invokeID := c.nextInvokeID()

	wireVar := pdu.ObjectNameWire{Scope: pdu.ScopeDomain, DomainID: string(req.DomainID), ItemID: string(req.ItemID)}

	dv, err := valueToDataValue(req.Value)
	if err != nil {
		return nil, invalidArgf("mms: marshal write value: %w", err)
	}
	if err := c.checkSendNesting("write", dv); err != nil {
		return nil, err
	}

	reqBytes, err := pdu.MarshalWriteRequest(invokeID, []pdu.ObjectNameWire{wireVar}, []*pdu.DataValue{dv})
	if err != nil {
		return nil, invalidArgf("mms: marshal write request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceWrite {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected Write response, got %s", confirmed.ServiceKind),
		}
	}

	items, err := pdu.UnmarshalWriteResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}

	if len(items) != 1 {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("write response: expected 1 result, got %d", len(items)),
		}
	}

	item := items[0]
	if !item.Success {
		code, err := decodeDataAccessError(item.ErrCode)
		if err != nil {
			return nil, decodeErrorf("mms: write: %w", err)
		}
		return nil, &DataAccessError{Code: code}
	}

	c.logger.Debug("mms: write",
		"invoke_id", invokeID,
		"service", "Write",
		"domain_id", req.DomainID,
		"item_id", req.ItemID,
	)

	return &WriteResult{}, nil
}

// ReadVariables sends an MMS Read request for multiple variables,
// each optionally qualified with alternate access selectors for
// component, array-element, or array-range addressing.
func (c *Client) ReadVariables(ctx context.Context, variables []VariableSpec) ([]AccessResult, error) {
	if len(variables) == 0 {
		return nil, invalidArgf("mms: read: no variables specified")
	}
	for i, v := range variables {
		if err := validateObjectName(v.Name); err != nil {
			return nil, invalidArgf("mms: read: variable [%d]: %w", i, err)
		}
		if err := validateAccessSelectors(v.AlternateAccess); err != nil {
			return nil, invalidArgf("mms: read: variable [%d]: %w", i, err)
		}
		if err := c.checkAccessNesting("read", i, v.AlternateAccess); err != nil {
			return nil, err
		}
	}

	invokeID := c.nextInvokeID()

	wireVars := make([]pdu.VariableSpecWire, len(variables))
	for i, v := range variables {
		wireVars[i] = variableSpecToWire(v)
	}

	reqBytes, err := pdu.MarshalReadRequestWithAccess(invokeID, wireVars)
	if err != nil {
		return nil, invalidArgf("mms: marshal read request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceRead {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected Read response, got %s", confirmed.ServiceKind),
		}
	}

	dataValues, err := pdu.UnmarshalReadResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}
	if err := c.checkResponseNesting(ctx, invokeID, "read", dataListNesting(dataValues)); err != nil {
		return nil, err
	}

	if len(dataValues) != len(variables) {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("read response count mismatch: requested %d, got %d", len(variables), len(dataValues)),
		}
	}

	results := make([]AccessResult, len(dataValues))
	for i, dv := range dataValues {
		if dv.Tag == pdu.TagDataAccessError {
			code, err := decodeDataAccessError(dv.ErrCode)
			if err != nil {
				return nil, decodeErrorf("mms: read result [%d]: %w", i, err)
			}
			results[i] = AccessResult{ErrorCode: code}
		} else {
			val, err := dataValueToValue(dv)
			if err != nil {
				return nil, decodeErrorf("mms: read result [%d]: %w", i, err)
			}
			results[i] = AccessResult{Value: val, ErrorCode: DataAccessErrorNone}
		}
	}

	c.logger.Debug("mms: readVariables",
		"invoke_id", invokeID,
		"service", "Read",
		"variables", len(variables),
		"results", len(results),
	)

	return results, nil
}

// WriteVariables sends an MMS Write request for multiple variables,
// each optionally qualified with alternate access selectors.
// Returns per-variable results preserving partial-success semantics.
func (c *Client) WriteVariables(ctx context.Context, variables []VariableSpec, values []*Value) ([]WriteAccessResult, error) {
	if len(variables) != len(values) {
		return nil, invalidArgf("mms: write: %d variables but %d values", len(variables), len(values))
	}
	for i, v := range variables {
		if err := validateObjectName(v.Name); err != nil {
			return nil, invalidArgf("mms: write: variable [%d]: %w", i, err)
		}
		if err := validateAccessSelectors(v.AlternateAccess); err != nil {
			return nil, invalidArgf("mms: write: variable [%d]: %w", i, err)
		}
		if err := c.checkAccessNesting("write", i, v.AlternateAccess); err != nil {
			return nil, err
		}
	}
	for i, val := range values {
		if val == nil {
			return nil, invalidArgf("mms: write: nil value at index %d", i)
		}
	}

	invokeID := c.nextInvokeID()

	wireVars := make([]pdu.VariableSpecWire, len(variables))
	for i, v := range variables {
		wireVars[i] = variableSpecToWire(v)
	}

	wireValues := make([]*pdu.DataValue, len(values))
	for i, val := range values {
		dv, err := valueToDataValue(val)
		if err != nil {
			return nil, invalidArgf("mms: marshal write value [%d]: %w", i, err)
		}
		wireValues[i] = dv
	}
	if err := c.checkSendNesting("write", wireValues...); err != nil {
		return nil, err
	}

	reqBytes, err := pdu.MarshalWriteRequestWithAccess(invokeID, wireVars, wireValues)
	if err != nil {
		return nil, invalidArgf("mms: marshal write request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceWrite {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected Write response, got %s", confirmed.ServiceKind),
		}
	}

	items, err := pdu.UnmarshalWriteResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}

	if len(items) != len(variables) {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("write response count mismatch: sent %d, got %d", len(variables), len(items)),
		}
	}

	results := make([]WriteAccessResult, len(items))
	for i, item := range items {
		var errCode DataAccessErrorCode
		if !item.Success {
			var decErr error
			errCode, decErr = decodeDataAccessError(item.ErrCode)
			if decErr != nil {
				return nil, decodeErrorf("mms: write result [%d]: %w", i, decErr)
			}
		} else {
			errCode = DataAccessErrorNone
		}
		results[i] = WriteAccessResult{
			Index:     i,
			Success:   item.Success,
			ErrorCode: errCode,
		}
	}

	c.logger.Debug("mms: writeVariables",
		"invoke_id", invokeID,
		"service", "Write",
		"variables", len(variables),
	)

	return results, nil
}

// ReadComponent reads a single structure component by name.
func (c *Client) ReadComponent(ctx context.Context, name ObjectName, component string) (*ReadResult, error) {
	results, err := c.ReadVariables(ctx, []VariableSpec{{
		Name:            name,
		AlternateAccess: []AccessSelector{{Component: component}},
	}})
	if err != nil {
		return nil, err
	}
	r := results[0]
	if r.Value == nil {
		return nil, &DataAccessError{Code: r.ErrorCode}
	}
	return &ReadResult{Value: r.Value}, nil
}

// WriteComponent writes a single structure component by name.
func (c *Client) WriteComponent(ctx context.Context, name ObjectName, component string, value *Value) error {
	results, err := c.WriteVariables(ctx,
		[]VariableSpec{{Name: name, AlternateAccess: []AccessSelector{{Component: component}}}},
		[]*Value{value},
	)
	if err != nil {
		return err
	}
	if !results[0].Success {
		return &DataAccessError{Code: results[0].ErrorCode}
	}
	return nil
}

// ReadByIndex reads a single element from an array or structure variable
// using a zero-based integer index. In MMS, index-based alternate access
// applies to both ordered structure elements and array elements.
// For arrays, this is equivalent to [Client.ReadArrayElement].
// ReadByIndex is preferred over ReadArrayElement.
func (c *Client) ReadByIndex(ctx context.Context, name ObjectName, index int) (*ReadResult, error) {
	results, err := c.ReadVariables(ctx, []VariableSpec{{
		Name:            name,
		AlternateAccess: []AccessSelector{{Index: &index}},
	}})
	if err != nil {
		return nil, err
	}
	r := results[0]
	if r.Value == nil {
		return nil, &DataAccessError{Code: r.ErrorCode}
	}
	return &ReadResult{Value: r.Value}, nil
}

// Deprecated: ReadArrayElement is identical to [Client.ReadByIndex].
// Use ReadByIndex instead.
func (c *Client) ReadArrayElement(ctx context.Context, name ObjectName, index int) (*ReadResult, error) {
	results, err := c.ReadVariables(ctx, []VariableSpec{{
		Name:            name,
		AlternateAccess: []AccessSelector{{Index: &index}},
	}})
	if err != nil {
		return nil, err
	}
	r := results[0]
	if r.Value == nil {
		return nil, &DataAccessError{Code: r.ErrorCode}
	}
	return &ReadResult{Value: r.Value}, nil
}

// WriteArrayElement writes a single array element by zero-based index.
func (c *Client) WriteArrayElement(ctx context.Context, name ObjectName, index int, value *Value) error {
	results, err := c.WriteVariables(ctx,
		[]VariableSpec{{Name: name, AlternateAccess: []AccessSelector{{Index: &index}}}},
		[]*Value{value},
	)
	if err != nil {
		return err
	}
	if !results[0].Success {
		return &DataAccessError{Code: results[0].ErrorCode}
	}
	return nil
}

// ReadArrayRange reads a contiguous range of array elements.
func (c *Client) ReadArrayRange(ctx context.Context, name ObjectName, start, count int) (*ReadResult, error) {
	results, err := c.ReadVariables(ctx, []VariableSpec{{
		Name:            name,
		AlternateAccess: []AccessSelector{{IndexRange: &IndexRange{Start: start, Count: count}}},
	}})
	if err != nil {
		return nil, err
	}
	r := results[0]
	if r.Value == nil {
		return nil, &DataAccessError{Code: r.ErrorCode}
	}
	return &ReadResult{Value: r.Value}, nil
}

// ReadObject reads a single variable by [ObjectName], supporting
// all three scopes (VMD, domain, association).
func (c *Client) ReadObject(ctx context.Context, name ObjectName) (*ReadResult, error) {
	results, err := c.ReadMultiple(ctx, []ObjectName{name})
	if err != nil {
		return nil, err
	}
	r := results[0]
	if r.Value == nil {
		return nil, &DataAccessError{Code: r.ErrorCode}
	}
	return &ReadResult{Value: r.Value}, nil
}

// WriteObject writes a single variable by [ObjectName], supporting
// all three scopes (VMD, domain, association).
func (c *Client) WriteObject(ctx context.Context, name ObjectName, value *Value) (*WriteResult, error) {
	if err := validateObjectName(name); err != nil {
		return nil, invalidArgf("mms: write: %w", err)
	}
	if value == nil {
		return nil, invalidArgf("mms: write: nil Value")
	}

	invokeID := c.nextInvokeID()

	wireVar := objectNameToWire(name)
	dv, err := valueToDataValue(value)
	if err != nil {
		return nil, invalidArgf("mms: marshal write value: %w", err)
	}
	if err := c.checkSendNesting("write", dv); err != nil {
		return nil, err
	}

	reqBytes, err := pdu.MarshalWriteRequest(invokeID, []pdu.ObjectNameWire{wireVar}, []*pdu.DataValue{dv})
	if err != nil {
		return nil, invalidArgf("mms: marshal write request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceWrite {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected Write response, got %s", confirmed.ServiceKind),
		}
	}

	items, err := pdu.UnmarshalWriteResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}

	if len(items) != 1 {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("write response: expected 1 result, got %d", len(items)),
		}
	}

	if !items[0].Success {
		code, err := decodeDataAccessError(items[0].ErrCode)
		if err != nil {
			return nil, decodeErrorf("mms: writeObject: %w", err)
		}
		return nil, &DataAccessError{Code: code}
	}

	c.logger.Debug("mms: writeObject",
		"invoke_id", invokeID,
		"service", "Write",
		"scope", name.Scope,
		"item_id", name.ItemID,
	)

	return &WriteResult{}, nil
}

// ReadNamedVariableList reads all values from a named variable list
// in a single PDU using the variableListName addressing form.
func (c *Client) ReadNamedVariableList(ctx context.Context, listName ObjectName, opts ...ReadNamedVariableListOptions) ([]AccessResult, error) {
	if err := validateObjectName(listName); err != nil {
		return nil, invalidArgf("mms: read NVL: %w", err)
	}

	var opt ReadNamedVariableListOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	invokeID := c.nextInvokeID()

	var reqBytes []byte
	var err error
	if opt.SpecificationWithResult {
		reqBytes, err = pdu.MarshalReadRequestByListNameWithSpec(invokeID, objectNameToWire(listName), true)
	} else {
		reqBytes, err = pdu.MarshalReadRequestByListName(invokeID, objectNameToWire(listName))
	}
	if err != nil {
		return nil, invalidArgf("mms: marshal read NVL request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceRead {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected Read response, got %s", confirmed.ServiceKind),
		}
	}

	dataValues, err := pdu.UnmarshalReadResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}
	if err := c.checkResponseNesting(ctx, invokeID, "read", dataListNesting(dataValues)); err != nil {
		return nil, err
	}

	results := make([]AccessResult, len(dataValues))
	for i, dv := range dataValues {
		if dv.Tag == pdu.TagDataAccessError {
			code, err := decodeDataAccessError(dv.ErrCode)
			if err != nil {
				return nil, decodeErrorf("mms: read result [%d]: %w", i, err)
			}
			results[i] = AccessResult{ErrorCode: code}
		} else {
			val, err := dataValueToValue(dv)
			if err != nil {
				return nil, decodeErrorf("mms: read NVL result [%d]: %w", i, err)
			}
			results[i] = AccessResult{Value: val, ErrorCode: DataAccessErrorNone}
		}
	}

	c.logger.Debug("mms: readNamedVariableList",
		"invoke_id", invokeID,
		"service", "Read",
		"list_name", listName.ItemID,
		"results", len(results),
	)

	return results, nil
}

// WriteNamedVariableList writes all values to a named variable list
// in a single PDU using the variableListName addressing form.
// Returns per-variable results preserving partial-success semantics.
func (c *Client) WriteNamedVariableList(ctx context.Context, listName ObjectName, values []*Value) ([]WriteAccessResult, error) {
	if err := validateObjectName(listName); err != nil {
		return nil, invalidArgf("mms: write NVL: %w", err)
	}
	for i, val := range values {
		if val == nil {
			return nil, invalidArgf("mms: write NVL: nil value at index %d", i)
		}
	}

	invokeID := c.nextInvokeID()

	wireValues := make([]*pdu.DataValue, len(values))
	for i, val := range values {
		dv, err := valueToDataValue(val)
		if err != nil {
			return nil, invalidArgf("mms: write NVL: marshal value [%d]: %w", i, err)
		}
		wireValues[i] = dv
	}
	if err := c.checkSendNesting("write NVL", wireValues...); err != nil {
		return nil, err
	}

	reqBytes, err := pdu.MarshalWriteRequestByListName(invokeID, objectNameToWire(listName), wireValues)
	if err != nil {
		return nil, invalidArgf("mms: marshal write NVL request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceWrite {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected Write response, got %s", confirmed.ServiceKind),
		}
	}

	items, err := pdu.UnmarshalWriteResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}

	if len(items) != len(values) {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("write NVL response count mismatch: sent %d, got %d", len(values), len(items)),
		}
	}

	results := make([]WriteAccessResult, len(items))
	for i, item := range items {
		var errCode DataAccessErrorCode
		if !item.Success {
			var decErr error
			errCode, decErr = decodeDataAccessError(item.ErrCode)
			if decErr != nil {
				return nil, decodeErrorf("mms: write result [%d]: %w", i, decErr)
			}
		} else {
			errCode = DataAccessErrorNone
		}
		results[i] = WriteAccessResult{
			Index:     i,
			Success:   item.Success,
			ErrorCode: errCode,
		}
	}

	c.logger.Debug("mms: writeNamedVariableList",
		"invoke_id", invokeID,
		"service", "Write",
		"list_name", listName.ItemID,
	)

	return results, nil
}

// validateAccessSelectors validates an alternate access selector chain.
func validateAccessSelectors(selectors []AccessSelector) error {
	for i, sel := range selectors {
		kinds := 0
		if sel.Component != "" {
			kinds++
		}
		if sel.Index != nil {
			kinds++
		}
		if sel.IndexRange != nil {
			kinds++
		}
		if kinds == 0 {
			return invalidArgf("selector [%d]: no field set (need exactly one of Component, Index, or IndexRange)", i)
		}
		if kinds > 1 {
			return invalidArgf("selector [%d]: multiple fields set (need exactly one of Component, Index, or IndexRange)", i)
		}
		if sel.Index != nil && *sel.Index < 0 {
			return invalidArgf("selector [%d]: negative index %d", i, *sel.Index)
		}
		if sel.IndexRange != nil {
			if sel.IndexRange.Start < 0 {
				return invalidArgf("selector [%d]: negative range start %d", i, sel.IndexRange.Start)
			}
			if sel.IndexRange.Count <= 0 {
				return invalidArgf("selector [%d]: range count must be > 0, got %d", i, sel.IndexRange.Count)
			}
		}
	}
	return nil
}

func variableSpecToWire(v VariableSpec) pdu.VariableSpecWire {
	w := pdu.VariableSpecWire{Name: objectNameToWire(v.Name)}
	for _, sel := range v.AlternateAccess {
		ws := pdu.AccessSelectorWire{Component: sel.Component}
		if sel.Index != nil {
			ws.HasIndex = true
			ws.Index = *sel.Index
		}
		if sel.IndexRange != nil {
			ws.IndexRange = &pdu.IndexRangeWire{
				LowIndex:         sel.IndexRange.Start,
				NumberOfElements: sel.IndexRange.Count,
			}
		}
		w.AlternateAccess = append(w.AlternateAccess, ws)
	}
	return w
}

func variableSpecFromWire(w pdu.VariableSpecWire) (VariableSpec, error) {
	on, err := objectNameFromWire(w.Name)
	if err != nil {
		return VariableSpec{}, err
	}
	vs := VariableSpec{Name: on}
	for _, ws := range w.AlternateAccess {
		sel := AccessSelector{Component: ws.Component}
		if ws.HasIndex {
			idx := ws.Index
			sel.Index = &idx
		}
		if ws.IndexRange != nil {
			sel.IndexRange = &IndexRange{
				Start: ws.IndexRange.LowIndex,
				Count: ws.IndexRange.NumberOfElements,
			}
		}
		vs.AlternateAccess = append(vs.AlternateAccess, sel)
	}
	return vs, nil
}

// NameListRequest specifies the scope and filter for a GetNameList operation.
type NameListRequest struct {
	ObjectClass   ObjectClass
	Scope         ObjectScope // zero value = ObjectScopeVMD
	DomainID      DomainID    // required when Scope is ObjectScopeDomain
	ContinueAfter string      // continuation token; empty for first request
}

// NameListResult holds the result of a GetNameList operation.
type NameListResult struct {
	Names       []string
	MoreFollows bool
}

// GetNameList retrieves a list of named objects from the server.
//
// Use [NameListRequest.ContinueAfter] to page through large lists.
// Set it to the last name from the previous result when
// [NameListResult.MoreFollows] is true.
func (c *Client) GetNameList(ctx context.Context, req NameListRequest) (*NameListResult, error) {
	if int(req.ObjectClass) < 0 || int(req.ObjectClass) > int(ObjectClassOperatorStation) {
		return nil, invalidArgf("mms: getnamelist: unknown object class %d", int(req.ObjectClass))
	}
	switch req.Scope {
	case ObjectScopeVMD, ObjectScopeAssociation:
		// valid
	case ObjectScopeDomain:
		if req.DomainID == "" {
			return nil, invalidArgf("mms: getnamelist: domain scope requires non-empty DomainID")
		}
	default:
		return nil, invalidArgf("mms: getnamelist: unknown scope %d", int(req.Scope))
	}

	invokeID := c.nextInvokeID()

	scope := objectScopeToWireUnchecked(req.Scope)
	reqBytes, err := pdu.MarshalGetNameListRequest(
		invokeID, int(req.ObjectClass), scope,
		string(req.DomainID), req.ContinueAfter,
	)
	if err != nil {
		return nil, invalidArgf("mms: marshal getnamelist request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceGetNameList {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected GetNameList response, got %s", confirmed.ServiceKind),
		}
	}

	result, err := pdu.UnmarshalGetNameListResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}

	c.logger.Debug("mms: getnamelist",
		"invoke_id", invokeID,
		"service", "GetNameList",
		"names", len(result.Names),
		"more_follows", result.MoreFollows,
	)

	return &NameListResult{
		Names:       result.Names,
		MoreFollows: result.MoreFollows,
	}, nil
}

// GetNameListAll retrieves all named objects by automatically handling
// continuation. It repeatedly calls [Client.GetNameList] until
// MoreFollows is false.
//
// As a safety measure, GetNameListAll detects stalled pagination (where
// the server sends a continuation point it already sent) and returns an
// error.
//
// Note: this method accumulates all names in memory, at most
// [DialOptions.MaxNameListAll] (default 1,000,000); more end it with an
// error matching [ErrProtocol]. For servers with very large name lists,
// prefer using [Client.GetNameList] directly with explicit pagination
// control.
func (c *Client) GetNameListAll(ctx context.Context, req NameListRequest) ([]string, error) {
	return c.getNameListAll(ctx, req, limitOf(c.opts.MaxNameListAll, maxListAll))
}

func (c *Client) getNameListAll(ctx context.Context, req NameListRequest, limit int) ([]string, error) {
	var all []string
	seen := map[string]bool{req.ContinueAfter: true}
	for {
		result, err := c.GetNameList(ctx, req)
		if err != nil {
			return nil, err
		}
		if len(result.Names) > limit-len(all) {
			return nil, &ProtocolError{
				Phase:   PhaseMMS,
				Message: fmt.Sprintf("getnamelist: more than %d names", limit),
			}
		}
		all = append(all, result.Names...)
		if !result.MoreFollows || len(result.Names) == 0 {
			return all, nil
		}
		nextToken := result.Names[len(result.Names)-1]
		if seen[nextToken] {
			return nil, &ProtocolError{
				Phase:   PhaseMMS,
				Message: fmt.Sprintf("getnamelist: pagination stalled (continuation token %q sent before)", nextToken),
			}
		}
		seen[nextToken] = true
		req.ContinueAfter = nextToken
	}
}

// VariableAccessAttributes holds the result of a
// GetVariableAccessAttributes operation.
type VariableAccessAttributes struct {
	Deletable bool
	TypeSpec  TypeSpec
}

// GetVariableAccessAttributes retrieves the type specification and
// attributes of a named variable from the server.
func (c *Client) GetVariableAccessAttributes(ctx context.Context, name ObjectName) (*VariableAccessAttributes, error) {
	if err := validateObjectName(name); err != nil {
		return nil, invalidArgf("mms: getvaraccess: %w", err)
	}

	invokeID := c.nextInvokeID()

	wireName := objectNameToWire(name)
	reqBytes, err := pdu.MarshalGetVarAccessRequest(invokeID, wireName)
	if err != nil {
		return nil, invalidArgf("mms: marshal getvaraccess request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceGetVariableAccessAttrs {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected GetVariableAccessAttributes response, got %s", confirmed.ServiceKind),
		}
	}

	result, err := pdu.UnmarshalGetVarAccessResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}
	if err := c.checkResponseNesting(ctx, invokeID, "getvaraccess", typeSpecNesting(&result.TypeSpec)); err != nil {
		return nil, err
	}

	ts, err := typeSpecFromWire(result.TypeSpec)
	if err != nil {
		return nil, decodeErrorf("mms: getvaraccess: convert type spec: %w", err)
	}

	c.logger.Debug("mms: getvaraccess",
		"invoke_id", invokeID,
		"service", "GetVariableAccessAttributes",
		"type", ts.Type.String(),
		"deletable", result.Deletable,
	)

	return &VariableAccessAttributes{
		Deletable: result.Deletable,
		TypeSpec:  ts,
	}, nil
}

// DefineNamedVariableListRequest specifies a named variable list to create.
// Variables may include alternate access selectors for component or
// index-based member addressing.
type DefineNamedVariableListRequest struct {
	ListName  ObjectName
	Variables []VariableSpec
}

// DefineNamedVariableList creates a named variable list on the server.
func (c *Client) DefineNamedVariableList(ctx context.Context, req DefineNamedVariableListRequest) error {
	if err := validateObjectName(req.ListName); err != nil {
		return invalidArgf("mms: define named variable list: list name: %w", err)
	}
	if len(req.Variables) == 0 {
		return invalidArgf("mms: define named variable list: no variables")
	}
	for i, v := range req.Variables {
		if err := validateObjectName(v.Name); err != nil {
			return invalidArgf("mms: define named variable list: variable [%d]: %w", i, err)
		}
		if err := c.checkAccessNesting("define named variable list", i, v.AlternateAccess); err != nil {
			return err
		}
	}

	invokeID := c.nextInvokeID()

	wireListName := objectNameToWire(req.ListName)
	wireVars := make([]pdu.VariableSpecWire, len(req.Variables))
	for i, v := range req.Variables {
		wireVars[i] = variableSpecToWire(v)
	}

	reqBytes, err := pdu.MarshalDefineNamedVarListRequest(invokeID, wireListName, wireVars)
	if err != nil {
		return invalidArgf("mms: marshal define named var list request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return err
	}

	if confirmed.ServiceKind != pdu.ServiceDefineNamedVariableList {
		return &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected DefineNamedVariableList response, got %s", confirmed.ServiceKind),
		}
	}

	c.logger.Debug("mms: define named variable list",
		"invoke_id", invokeID,
		"service", "DefineNamedVariableList",
		"list_name", req.ListName.ItemID,
		"variables", len(req.Variables),
	)

	return nil
}

// NamedVariableListAttributes holds the result of a
// GetNamedVariableListAttributes operation. Variables preserves
// alternate access selectors when present in the server response.
type NamedVariableListAttributes struct {
	Deletable bool
	Variables []VariableSpec
}

// GetNamedVariableListAttributes retrieves the attributes of a named
// variable list from the server.
func (c *Client) GetNamedVariableListAttributes(ctx context.Context, listName ObjectName) (*NamedVariableListAttributes, error) {
	if err := validateObjectName(listName); err != nil {
		return nil, invalidArgf("mms: getnamedvarlistattrs: %w", err)
	}

	invokeID := c.nextInvokeID()

	wireName := objectNameToWire(listName)
	reqBytes, err := pdu.MarshalGetNamedVarListAttrsRequest(invokeID, wireName)
	if err != nil {
		return nil, invalidArgf("mms: marshal get named var list attrs request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceGetNamedVariableListAttrs {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected GetNamedVariableListAttributes response, got %s", confirmed.ServiceKind),
		}
	}

	result, err := pdu.UnmarshalGetNamedVarListAttrsResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}

	variables := make([]VariableSpec, len(result.Variables))
	for i, wn := range result.Variables {
		vs, err := variableSpecFromWire(wn)
		if err != nil {
			return nil, decodeErrorf("mms: variable [%d]: %w", i, err)
		}
		variables[i] = vs
	}

	c.logger.Debug("mms: get named variable list attributes",
		"invoke_id", invokeID,
		"service", "GetNamedVariableListAttributes",
		"deletable", result.Deletable,
		"variables", len(variables),
	)

	return &NamedVariableListAttributes{
		Deletable: result.Deletable,
		Variables: variables,
	}, nil
}

// DeleteNamedVariableListResult holds the result of a
// DeleteNamedVariableList operation.
type DeleteNamedVariableListResult struct {
	NumberMatched int
	NumberDeleted int
}

// DeleteNamedVariableList deletes one or more named variable lists from
// the server.
func (c *Client) DeleteNamedVariableList(ctx context.Context, listNames []ObjectName) (*DeleteNamedVariableListResult, error) {
	if len(listNames) == 0 {
		return nil, invalidArgf("mms: delete named variable list: no list names")
	}
	for i, n := range listNames {
		if err := validateObjectName(n); err != nil {
			return nil, invalidArgf("mms: delete named variable list: name [%d]: %w", i, err)
		}
	}

	invokeID := c.nextInvokeID()

	wireNames := make([]pdu.ObjectNameWire, len(listNames))
	for i, n := range listNames {
		wireNames[i] = objectNameToWire(n)
	}

	reqBytes, err := pdu.MarshalDeleteNamedVarListRequest(invokeID, wireNames)
	if err != nil {
		return nil, invalidArgf("mms: marshal delete named var list request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceDeleteNamedVariableList {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected DeleteNamedVariableList response, got %s", confirmed.ServiceKind),
		}
	}

	result, err := pdu.UnmarshalDeleteNamedVarListResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}

	c.logger.Debug("mms: delete named variable list",
		"invoke_id", invokeID,
		"service", "DeleteNamedVariableList",
		"matched", result.NumberMatched,
		"deleted", result.NumberDeleted,
	)

	return &DeleteNamedVariableListResult{
		NumberMatched: result.NumberMatched,
		NumberDeleted: result.NumberDeleted,
	}, nil
}

// DeleteAllDomainNVLs deletes all deletable named variable lists in the
// specified domain (scopeOfDelete=2). The server iterates all NVLs in
// the domain and deletes those that are marked as deletable.
func (c *Client) DeleteAllDomainNVLs(ctx context.Context, domain string) (*DeleteNamedVariableListResult, error) {
	if domain == "" {
		return nil, invalidArgf("mms: delete all domain NVLs: empty domain name")
	}

	invokeID := c.nextInvokeID()

	reqBytes, err := pdu.MarshalDeleteNVLDomainScopeRequest(invokeID, domain)
	if err != nil {
		return nil, invalidArgf("mms: marshal delete domain NVLs request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceDeleteNamedVariableList {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected DeleteNamedVariableList response, got %s", confirmed.ServiceKind),
		}
	}

	result, err := pdu.UnmarshalDeleteNamedVarListResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}

	c.logger.Debug("mms: delete all domain NVLs",
		"invoke_id", invokeID,
		"service", "DeleteNamedVariableList",
		"domain", domain,
		"matched", result.NumberMatched,
		"deleted", result.NumberDeleted,
	)

	return &DeleteNamedVariableListResult{
		NumberMatched: result.NumberMatched,
		NumberDeleted: result.NumberDeleted,
	}, nil
}

// DeleteAllVMDNVLs deletes all deletable VMD-scoped named variable lists
// (scopeOfDelete=3). The server iterates all VMD-scoped NVLs and deletes
// those that are marked as deletable.
func (c *Client) DeleteAllVMDNVLs(ctx context.Context) (*DeleteNamedVariableListResult, error) {
	invokeID := c.nextInvokeID()

	reqBytes, err := pdu.MarshalDeleteNVLVMDScopeRequest(invokeID)
	if err != nil {
		return nil, invalidArgf("mms: marshal delete VMD NVLs request: %w", err)
	}

	confirmed, err := c.sendConfirmed(ctx, invokeID, reqBytes)
	if err != nil {
		return nil, err
	}

	if confirmed.ServiceKind != pdu.ServiceDeleteNamedVariableList {
		return nil, &ProtocolError{
			Phase:   PhaseMMS,
			Message: fmt.Sprintf("expected DeleteNamedVariableList response, got %s", confirmed.ServiceKind),
		}
	}

	result, err := pdu.UnmarshalDeleteNamedVarListResponse(confirmed.ServiceData)
	if err != nil {
		return nil, decodeErrorf("mms: %w", err)
	}

	c.logger.Debug("mms: delete all VMD NVLs",
		"invoke_id", invokeID,
		"service", "DeleteNamedVariableList",
		"matched", result.NumberMatched,
		"deleted", result.NumberDeleted,
	)

	return &DeleteNamedVariableListResult{
		NumberMatched: result.NumberMatched,
		NumberDeleted: result.NumberDeleted,
	}, nil
}

// validateObjectName checks that a public ObjectName has valid field
// combinations: non-empty ItemID, domain scope requires non-empty Domain,
// and scope must be a known value.
func validateObjectName(n ObjectName) error {
	if n.ItemID == "" {
		return invalidArgf("empty ItemID")
	}
	if err := validateIdentifier("ItemID", string(n.ItemID)); err != nil {
		return err
	}
	switch n.Scope {
	case ObjectScopeVMD, ObjectScopeAssociation:
		// valid
	case ObjectScopeDomain:
		if n.Domain == "" {
			return invalidArgf("domain scope requires non-empty Domain")
		}
		if err := validateIdentifier("Domain", string(n.Domain)); err != nil {
			return err
		}
	default:
		return invalidArgf("unknown scope %d", int(n.Scope))
	}
	return nil
}

// MaxIdentifierLength is maxIdentifier of the IEC 61850-8-1 MMS profile
// (8-1 Annex F.3.2): an Identifier has 1 to 64 characters.
const MaxIdentifierLength = 64

// isIdentifierChar reports whether c is in the Identifier character set
// A-Z a-z 0-9 $ _ (ISO 9506-2 clause 7.5.2).
func isIdentifierChar(c byte) bool {
	switch {
	case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '$', c == '_':
		return true
	}
	return false
}

// validateIdentifier checks the length of an outbound or registered
// Identifier: 1..maxIdentifier characters, maxIdentifier 64 (ISO 9506-2
// clause 7.5.2, IEC 61850-8-1 Annex F.3.2 and clause 24.2.2.1). The
// character set is not enforced here: peers serve names outside it (the
// iec61850-interop fixture and libiec61850 use "visible-string"), and a
// client must be able to address what a server lists. Use
// [ValidateIdentifier] for the strict check. Names decoded from a peer
// are not checked.
func validateIdentifier(what, s string) error {
	if s == "" || len(s) > MaxIdentifierLength {
		return invalidArgf("%s %q: an Identifier has 1..%d characters (ISO 9506-2 clause 7.5.2)", what, s, MaxIdentifierLength)
	}
	return nil
}

// ValidateIdentifier reports whether name is a strict MMS Identifier
// (ISO 9506-2 clause 7.5.2): 1..[MaxIdentifierLength] characters from
// A-Z a-z 0-9 $ _. The client and server only enforce the length, so
// that names peers use outside the character set stay reachable; call
// this to check names you define yourself. The error matches
// [ErrInvalidArgument].
func ValidateIdentifier(name string) error {
	if err := validateIdentifier("Identifier", name); err != nil {
		return err
	}
	for i := 0; i < len(name); i++ {
		if c := name[i]; !isIdentifierChar(c) {
			return invalidArgf("Identifier %q: character %q is outside the Identifier character set A-Z a-z 0-9 $ _ (ISO 9506-2 clause 7.5.2)", name, c)
		}
	}
	return nil
}

// objectNameToWire converts a public ObjectName to internal wire format.
func objectNameToWire(n ObjectName) pdu.ObjectNameWire {
	return pdu.ObjectNameWire{
		Scope:    objectScopeToWireUnchecked(n.Scope),
		DomainID: string(n.Domain),
		ItemID:   string(n.ItemID),
	}
}

// objectNameFromWire converts an internal wire ObjectName to public format.
func objectNameFromWire(wn pdu.ObjectNameWire) (ObjectName, error) {
	scope, err := objectScopeFromWire(wn.Scope)
	if err != nil {
		return ObjectName{}, err
	}
	return ObjectName{
		Scope:  scope,
		Domain: DomainID(wn.DomainID),
		ItemID: ItemID(wn.ItemID),
	}, nil
}

// wireNameToObjectName converts a wire name to public ObjectName.
// Returns an error for unknown wire scope values.
func wireNameToObjectName(wn pdu.ObjectNameWire) (ObjectName, error) {
	return objectNameFromWire(wn)
}

// objectScopeFromWire converts a wire scope constant to public ObjectScope.
// Returns an error for unknown wire scope values.
func objectScopeFromWire(s int) (ObjectScope, error) {
	switch s {
	case pdu.ScopeVMD:
		return ObjectScopeVMD, nil
	case pdu.ScopeDomain:
		return ObjectScopeDomain, nil
	case pdu.ScopeAssociation:
		return ObjectScopeAssociation, nil
	default:
		return 0, decodeErrorf("mms: unknown wire scope %d", s)
	}
}

// objectScopeToWire converts a public ObjectScope to wire constant.
// objectScopeToWireUnchecked converts a public scope to a wire constant.
// Only valid scopes should be passed; callers must validate first via
// validateObjectName or the switch in GetNameList.
func objectScopeToWireUnchecked(s ObjectScope) int {
	switch s {
	case ObjectScopeDomain:
		return pdu.ScopeDomain
	case ObjectScopeAssociation:
		return pdu.ScopeAssociation
	default:
		return pdu.ScopeVMD
	}
}

// objectScopeToWire converts a public ObjectScope to wire constant,
// returning an error for unknown scope values.
func objectScopeToWire(s ObjectScope) (int, error) {
	switch s {
	case ObjectScopeVMD:
		return pdu.ScopeVMD, nil
	case ObjectScopeDomain:
		return pdu.ScopeDomain, nil
	case ObjectScopeAssociation:
		return pdu.ScopeAssociation, nil
	default:
		return 0, invalidArgf("mms: unknown scope %d", s)
	}
}

// typeSpecFromWire converts an internal TypeSpecWire to the public TypeSpec.
// Returns an error for wire tags that cannot be mapped to a public TypeSpec.
func typeSpecFromWire(ts pdu.TypeSpecWire) (TypeSpec, error) {
	switch ts.Tag {
	case 3: // boolean
		return TypeSpec{Type: ValueTypeBoolean}, nil
	case 4: // bitstring
		return TypeSpec{Type: ValueTypeBitString, Size: ts.Size}, nil
	case 5: // integer
		return TypeSpec{Type: ValueTypeInteger, Size: ts.Size}, nil
	case 6: // unsigned
		return TypeSpec{Type: ValueTypeUnsigned, Size: ts.Size}, nil
	case 7: // float
		return TypeSpec{Type: ValueTypeFloat, FormatWidth: ts.FormatWidth, ExponentWidth: ts.ExpWidth}, nil
	case 9: // octetstring
		return TypeSpec{Type: ValueTypeOctetString, Size: ts.Size}, nil
	case 10: // visiblestring
		return TypeSpec{Type: ValueTypeVisibleString, Size: ts.Size}, nil
	case 12: // binarytime
		size := 4
		if ts.BinTimeFull {
			size = 6
		}
		return TypeSpec{Type: ValueTypeBinaryTime, Size: size}, nil
	case 16: // mmsstring
		return TypeSpec{Type: ValueTypeMmsString, Size: ts.Size}, nil
	case 17: // utctime
		return TypeSpec{Type: ValueTypeUTCTime}, nil
	case 15: // objId
		return TypeSpec{Type: ValueTypeObjectIdentifier}, nil
	case 11: // generalizedtime
		return TypeSpec{Type: ValueTypeGeneralizedTime}, nil
	case 13: // bcd
		return TypeSpec{Type: ValueTypeBCD, Size: ts.Size}, nil
	case 0: // typeName — reference to a named type
		result := TypeSpec{Type: ValueTypeNamedType}
		if ts.TypeName != nil {
			ref, err := objectNameFromWire(*ts.TypeName)
			if err != nil {
				return TypeSpec{}, fmt.Errorf("typeName: %w", err)
			}
			result.TypeName = &ref
		}
		return result, nil
	case 1: // array
		if ts.Element != nil {
			elemTS, err := typeSpecFromWire(*ts.Element)
			if err != nil {
				return TypeSpec{}, fmt.Errorf("array element: %w", err)
			}
			return TypeSpec{Type: ValueTypeArray, Count: ts.Count, Element: &elemTS}, nil
		}
		return TypeSpec{Type: ValueTypeArray, Count: ts.Count}, nil
	case 2: // structure
		elements := make([]TypeSpecElement, len(ts.Components))
		for i, comp := range ts.Components {
			compTS, err := typeSpecFromWire(comp.Type)
			if err != nil {
				return TypeSpec{}, fmt.Errorf("structure component [%d] %q: %w", i, comp.Name, err)
			}
			elements[i] = TypeSpecElement{
				Name: comp.Name,
				Type: compTS,
			}
		}
		return TypeSpec{Type: ValueTypeStructure, Elements: elements}, nil
	default:
		return TypeSpec{}, fmt.Errorf("unsupported TypeSpecification tag [%d]", ts.Tag)
	}
}

// Value ↔ DataValue conversion helpers.

func valueToDataValue(v *Value) (*pdu.DataValue, error) {
	if v == nil {
		return nil, fmt.Errorf("nil value")
	}
	switch v.typ {
	case ValueTypeBoolean:
		return &pdu.DataValue{Tag: pdu.TagDataBoolean, Bool: v.boolVal}, nil
	case ValueTypeInteger:
		return &pdu.DataValue{Tag: pdu.TagDataInteger, Int: v.intVal}, nil
	case ValueTypeUnsigned:
		return &pdu.DataValue{Tag: pdu.TagDataUnsigned, Uint: v.uintVal}, nil
	case ValueTypeFloat:
		// The width is the declared one (MMS-PDU-16); an undeclared
		// width is single precision (IEC 61850 FLOAT32).
		return &pdu.DataValue{Tag: pdu.TagDataFloat, Float: v.floatVal, FloatWide: v.floatWidth == 64}, nil
	case ValueTypeBitString:
		return &pdu.DataValue{Tag: pdu.TagDataBitString, Bytes: copyBytes(v.bytesVal), BitLen: v.bitLen}, nil
	case ValueTypeOctetString:
		return &pdu.DataValue{Tag: pdu.TagDataOctetString, Bytes: copyBytes(v.bytesVal)}, nil
	case ValueTypeVisibleString:
		return &pdu.DataValue{Tag: pdu.TagDataVisibleStr, Str: v.stringVal}, nil
	case ValueTypeMmsString:
		return &pdu.DataValue{Tag: pdu.TagDataMmsString, Str: v.stringVal}, nil
	case ValueTypeUTCTime:
		return &pdu.DataValue{Tag: pdu.TagDataUTCTime, Time: v.timeVal, TimeQuality: v.timeQuality}, nil
	case ValueTypeBinaryTime:
		return &pdu.DataValue{Tag: pdu.TagDataBinaryTime, BinTimeMs: v.binaryTime}, nil
	case ValueTypeArray:
		elems, err := valuesToDataValues(v.elementsVal)
		if err != nil {
			return nil, err
		}
		return &pdu.DataValue{Tag: pdu.TagDataArray, Elements: elems}, nil
	case ValueTypeStructure:
		elems, err := valuesToDataValues(v.elementsVal)
		if err != nil {
			return nil, err
		}
		return &pdu.DataValue{Tag: pdu.TagDataStructure, Elements: elems}, nil
	case ValueTypeGeneralizedTime:
		return &pdu.DataValue{Tag: pdu.TagDataGenTime, Time: v.timeVal}, nil
	case ValueTypeBCD:
		return &pdu.DataValue{Tag: pdu.TagDataBCD, Int: v.intVal}, nil
	case ValueTypeObjectIdentifier:
		oid := make([]int, len(v.oidVal))
		copy(oid, v.oidVal)
		return &pdu.DataValue{Tag: pdu.TagDataObjId, OID: oid}, nil
	case ValueTypeReal:
		return &pdu.DataValue{Tag: pdu.TagDataReal, Float: v.floatVal}, nil
	case ValueTypeBooleanArray:
		return &pdu.DataValue{Tag: pdu.TagDataBooleanArray, Bytes: copyBytes(v.bytesVal), BitLen: v.bitLen}, nil
	case ValueTypeDataAccessError:
		return nil, fmt.Errorf("cannot marshal DataAccessError as writable MMS Data value")
	default:
		return nil, fmt.Errorf("unsupported value type %s", v.typ)
	}
}

func valuesToDataValues(values []*Value) ([]*pdu.DataValue, error) {
	result := make([]*pdu.DataValue, len(values))
	for i, v := range values {
		dv, err := valueToDataValue(v)
		if err != nil {
			return nil, fmt.Errorf("element [%d]: %w", i, err)
		}
		result[i] = dv
	}
	return result, nil
}

func dataValueToValue(dv *pdu.DataValue) (*Value, error) {
	switch dv.Tag {
	case pdu.TagDataBoolean:
		return &Value{typ: ValueTypeBoolean, boolVal: dv.Bool}, nil
	case pdu.TagDataInteger:
		return &Value{typ: ValueTypeInteger, intVal: dv.Int}, nil
	case pdu.TagDataUnsigned:
		return &Value{typ: ValueTypeUnsigned, uintVal: dv.Uint}, nil
	case pdu.TagDataFloat:
		width := uint8(32)
		if dv.FloatWide {
			width = 64
		}
		return &Value{typ: ValueTypeFloat, floatVal: dv.Float, floatWidth: width}, nil
	case pdu.TagDataBitString:
		return &Value{typ: ValueTypeBitString, bytesVal: copyBytes(dv.Bytes), bitLen: dv.BitLen}, nil
	case pdu.TagDataOctetString:
		return &Value{typ: ValueTypeOctetString, bytesVal: copyBytes(dv.Bytes)}, nil
	case pdu.TagDataVisibleStr:
		return &Value{typ: ValueTypeVisibleString, stringVal: dv.Str}, nil
	case pdu.TagDataMmsString:
		return &Value{typ: ValueTypeMmsString, stringVal: dv.Str}, nil
	case pdu.TagDataUTCTime:
		return &Value{typ: ValueTypeUTCTime, timeVal: dv.Time, timeQuality: dv.TimeQuality}, nil
	case pdu.TagDataBinaryTime:
		return &Value{typ: ValueTypeBinaryTime, binaryTime: dv.BinTimeMs}, nil
	case pdu.TagDataArray:
		children, err := dataValuesToValues(dv.Elements)
		if err != nil {
			return nil, err
		}
		return &Value{typ: ValueTypeArray, elementsVal: children}, nil
	case pdu.TagDataStructure:
		children, err := dataValuesToValues(dv.Elements)
		if err != nil {
			return nil, err
		}
		return &Value{typ: ValueTypeStructure, elementsVal: children}, nil
	case pdu.TagDataGenTime:
		return &Value{typ: ValueTypeGeneralizedTime, timeVal: dv.Time}, nil
	case pdu.TagDataBCD:
		return &Value{typ: ValueTypeBCD, intVal: dv.Int}, nil
	case pdu.TagDataObjId:
		oid := make([]int, len(dv.OID))
		copy(oid, dv.OID)
		return &Value{typ: ValueTypeObjectIdentifier, oidVal: oid}, nil
	case pdu.TagDataReal:
		return &Value{typ: ValueTypeReal, floatVal: dv.Float}, nil
	case pdu.TagDataBooleanArray:
		return &Value{typ: ValueTypeBooleanArray, bytesVal: copyBytes(dv.Bytes), bitLen: dv.BitLen}, nil
	case pdu.TagDataAccessError:
		code, err := decodeDataAccessError(dv.ErrCode)
		if err != nil {
			return nil, fmt.Errorf("mms: data value: %w", err)
		}
		return &Value{typ: ValueTypeDataAccessError, accessErr: code}, nil
	default:
		return nil, fmt.Errorf("unknown internal data tag 0x%02x", dv.Tag)
	}
}

func dataValuesToValues(dvs []*pdu.DataValue) ([]*Value, error) {
	result := make([]*Value, len(dvs))
	for i, dv := range dvs {
		v, err := dataValueToValue(dv)
		if err != nil {
			return nil, fmt.Errorf("element [%d]: %w", i, err)
		}
		result[i] = v
	}
	return result, nil
}

// discardHandler is a slog.Handler that discards all log records.
type discardHandler struct{}

func (discardHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardHandler) Handle(context.Context, slog.Record) error { return nil }
func (d discardHandler) WithAttrs([]slog.Attr) slog.Handler      { return d }
func (d discardHandler) WithGroup(string) slog.Handler           { return d }
