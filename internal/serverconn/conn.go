// SPDX-License-Identifier: MIT

// Package serverconn manages per-connection server state for one MMS
// association. It handles the request→dispatch→response pipeline with
// serialized confirmed request handling.
package serverconn

import (
	"context"
	"encoding/asn1"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-mms/internal/berutil"
	"github.com/otfabric/go-mms/internal/codec"
	"github.com/otfabric/go-mms/internal/isostack"
	"github.com/otfabric/go-mms/internal/panicval"
	"github.com/otfabric/go-mms/internal/pdu"
)

// Transport matches the public mms.Transport interface.
type Transport interface {
	Send(ctx context.Context, data []byte) error
	Receive(ctx context.Context) ([]byte, error)
	Close() error
}

// ServiceHandler is called for each confirmed service request.
// serviceTag is the CHOICE tag number from the request. The handler
// returns the response tag number, whether the response is constructed,
// the response payload, or an error.
type ServiceHandler func(ctx context.Context, invokeID codec.InvokeID, serviceTag int, serviceBody []byte) (respTag int, constructed bool, respPayload []byte, err error)

// ServiceError indicates the handler wants to produce a ConfirmedErrorPDU.
// Fields carries the optional ServiceError components (ISO 9506-2
// clause 7.4.1).
type ServiceError struct {
	ErrorClass int
	ErrorCode  int
	Fields     codec.ServiceErrorFields
}

// RejectError indicates the handler wants the request answered with a
// RejectPDU carrying the request's invokeID as originalInvokeID
// (ISO 9506-2 clause 8.6). Type is the rejectReason alternative
// (RejectConfirmedRequest for a confirmed request) and Reason its value.
type RejectError struct {
	Type   int
	Reason int
}

func (e *RejectError) Error() string {
	return fmt.Sprintf("reject: type=%d reason=%d", e.Type, e.Reason)
}

// RejectPDU rejectReason alternatives and values used by the server
// (ISO 9506-2 clause 8.6).
const (
	RejectConfirmedRequest = 1
	RejectPDUError         = 5
	RejectCancelRequest    = 6

	// confirmed-requestPDU reasons.
	ReasonOther                = 0
	ReasonUnrecognizedService  = 1
	ReasonInvalidInvokeID      = 3
	ReasonInvalidArgument      = 4
	ReasonMaxRecursionExceeded = 8
	ReasonValueOutOfRange      = 9

	// pdu-error reasons.
	ReasonUnknownPDUType = 0
	ReasonInvalidPDU     = 1

	// cancel-requestPDU reasons.
	ReasonCancelOther           = 0
	ReasonCancelInvalidInvokeID = 1
)

func (e *ServiceError) Error() string {
	return fmt.Sprintf("service error: class=%d code=%d", e.ErrorClass, e.ErrorCode)
}

// Conn manages one MMS association.
type Conn struct {
	// sendSem serializes writes (capacity 1). A channel instead of a
	// mutex so that the wait for it observes a context.
	sendSem   chan struct{}
	transport Transport
	logger    *slog.Logger
	handler   ServiceHandler
	mmsOpts   MMSOptions
	contexts  isostack.Contexts

	// abandonSend, abandonClose and panicked are the hooks of the options
	// New got (Abandon, AbandonClose or else Abandon, Panicked). They never
	// change: a close or a timer on another goroutine reads them while
	// AcceptAssociation replaces mmsOpts.
	abandonSend, abandonClose func() (returned func())
	panicked                  func(method string, value any) error

	pendingReq        *isostack.AssociateRequest
	pendingInitReq    *pdu.InitiateRequest
	pendingNegotiated MMSOptions
	pendingNesting    bool

	// closeOnce starts the transport's Close once (startClose); closing
	// is that call and closeErr its result, read after closing.done.
	// closeStarted is set before the Close starts: nothing is written
	// after it.
	closeOnce    sync.Once
	closing      *watchedCall
	closeErr     error
	closeStarted atomic.Bool
}

// MMSOptions are the negotiated MMS parameters for this connection.
type MMSOptions struct {
	MaxPDUSize                int
	MaxOutstandingCalling     int
	MaxOutstandingCalled      int
	DataStructureNestingLevel int

	// ServicesSupportedCalled is the server's servicesSupportedCalled
	// (IEC 61850-8-1 Table 111). Empty means the Table 111 mandatory
	// services only.
	ServicesSupportedCalled asn1.BitString
	// ParameterCBB is the parameter CBB the server supports; the answer
	// is the proposal AND this (Table 112). Empty means
	// DefaultParameterCBB.
	ParameterCBB asn1.BitString

	// ReleaseTimeout bounds the wait for the client's A-RELEASE (FINISH)
	// after a Conclude-Response. Zero means DefaultReleaseTimeout; a
	// negative value does not wait.
	ReleaseTimeout time.Duration

	// WriteTimeout bounds every server write: a confirmed response,
	// Reject, ServiceError, refusal, abort or release response, and
	// (together with the caller's deadline) an unconfirmed send. A write
	// it cuts closes the transport. Zero or a negative value means
	// DefaultWriteTimeout.
	WriteTimeout time.Duration

	// IdleTimeout, when positive, bounds the wait for the peer's next PDU
	// once the association is established: Serve then aborts the
	// association (ABRT within idleAbortTimeout, then transport close)
	// and returns an error matching ErrIdle. Zero or a negative value
	// sets no limit.
	IdleTimeout time.Duration

	// RespondingAPTitle / RespondingAEQualifier are sent in the AARE
	// when the AP-title is non-empty (ISO 8650-1).
	RespondingAPTitle     []int
	RespondingAEQualifier int

	// Responded, when set, is called after the answer to a confirmed
	// request (response, ServiceError or Reject) was written, with the
	// error of the write (nil when it was written), or with the error
	// that ended the request before an answer was written. It runs on the
	// Serve goroutine.
	Responded func(invokeID codec.InvokeID, err error)

	// Rejected, when set, is called before the connection writes a
	// Reject PDU it decided itself or that the handler returned, with the
	// rejected PDU's invokeID (hasInvokeID false when the Reject carries
	// none), the reject type and the reason. It runs on the Serve
	// goroutine.
	Rejected func(invokeID codec.InvokeID, hasInvokeID bool, rejectType, reason int)

	// Abandon, when set, is called when the connection stopped waiting
	// for a call of the transport that has not returned at its bound: a
	// Send past the write's bound, or the transport's Close of an idle
	// abort past idleAbortTimeout. It runs library code only, on the
	// goroutine that stopped waiting, and returns the function the
	// abandoned call's own goroutine calls when the call finally returns.
	Abandon func() (returned func())

	// AbandonClose, when set, is called instead of Abandon for the
	// transport's Close.
	AbandonClose func() (returned func())

	// Panicked, when set, is called on the goroutine that recovered a
	// panic with value raised by the transport's method (Send, Receive or
	// Close), and returns the error that reports it. It runs library code
	// only.
	Panicked func(method string, value any) error
}

// New creates a new server connection.
func New(t Transport, logger *slog.Logger, handler ServiceHandler, opts MMSOptions) *Conn {
	c := &Conn{
		sendSem:      make(chan struct{}, 1),
		transport:    t,
		logger:       logger,
		handler:      handler,
		mmsOpts:      opts,
		contexts:     isostack.DefaultContexts,
		abandonSend:  opts.Abandon,
		abandonClose: opts.AbandonClose,
		panicked:     opts.Panicked,
	}
	if c.abandonClose == nil {
		c.abandonClose = opts.Abandon
	}
	return c
}

// transportCall runs fn, which calls the transport's method, and returns
// its error. A panic of the transport is recovered and returned as an
// error (MMSOptions.Panicked): it ends the association, not the process,
// whatever goroutine the call runs on. runtime.Goexit is left alone.
func (c *Conn) transportCall(method string, fn func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			if p := c.panicked; p != nil {
				err = p(method, v)
				return
			}
			err = fmt.Errorf("serverconn: transport %s panicked: %s", method, panicval.String(v))
		}
	}()
	return fn()
}

// transportReceive is the transport's Receive through transportCall.
func (c *Conn) transportReceive(ctx context.Context) (data []byte, err error) {
	err = c.transportCall("Receive", func() (err error) {
		data, err = c.transport.Receive(ctx)
		return err
	})
	return data, err
}

// Serve runs the request/response loop until the client disconnects
// or an unrecoverable error occurs.
func (c *Conn) Serve(ctx context.Context) error {
	for {
		data, err := c.receive(ctx)
		if err != nil {
			return fmt.Errorf("serverconn: receive: %w", err)
		}

		mmsPayload, err := isostack.DecodeData(c.contexts, data)
		if err != nil {
			if isFinish(data) {
				return c.handleUnexpectedRelease(ctx)
			}
			return fmt.Errorf("serverconn: decode data: %w", err)
		}

		if err := c.dispatchPDU(ctx, mmsPayload); err != nil {
			if errors.Is(err, errConcluded) {
				return nil
			}
			return err
		}
	}
}

// ErrIdle is the cause of a receive that MMSOptions.IdleTimeout ended. It
// matches context.DeadlineExceeded.
var ErrIdle = fmt.Errorf("serverconn: association idle: %w", context.DeadlineExceeded)

// idleAbortTimeout bounds the ABRT the server sends to an idle peer.
const idleAbortTimeout = time.Second

// receive waits for the peer's next PDU, at most MMSOptions.IdleTimeout
// when it is positive: the association is then aborted (ABRT, bounded by
// idleAbortTimeout), the transport closed (which also ends a Receive that
// does not watch its context), and the error matches ErrIdle. The abort
// runs once, started by the idle timer or, when Receive saw the timeout
// first, by receive itself, so that the ABRT is always attempted. Each
// step of the abort is bounded: a Send of the ABRT that has not returned
// at idleAbortTimeout, and a Close that has not returned idleAbortTimeout
// after it started, are abandoned and counted (MMSOptions.Abandon), so
// receive returns at most 2*idleAbortTimeout after the abort started.
func (c *Conn) receive(ctx context.Context) ([]byte, error) {
	if c.mmsOpts.IdleTimeout <= 0 {
		return c.transportReceive(ctx)
	}
	rctx, cancel := context.WithTimeoutCause(ctx, c.mmsOpts.IdleTimeout, ErrIdle)
	defer cancel()
	idle := func() bool { return errors.Is(context.Cause(rctx), ErrIdle) }
	aborted := make(chan struct{})
	var started atomic.Bool
	abort := func() {
		if !started.CompareAndSwap(false, true) {
			return
		}
		defer close(aborted)
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), idleAbortTimeout)
		_ = c.SendAbort(actx)
		cancel()
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), idleAbortTimeout)
		defer cancel()
		_ = c.CloseWithin(cctx)
	}
	stop := context.AfterFunc(rctx, func() {
		if idle() {
			abort()
		}
	})
	data, err := c.transportReceive(rctx)
	stop()
	if !idle() {
		return data, err
	}
	go abort() // returns at once when the timer started it
	// Library code only, each wait in it bounded.
	<-aborted
	if err == nil {
		err = errors.New("PDU read as the association was aborted")
	}
	return nil, errors.Join(ErrIdle, err)
}

// errConcluded ends Serve after a Conclude exchange.
var errConcluded = errors.New("serverconn: concluded")

// dispatchPDU handles one MMS PDU received after the association is
// established. A PDU that cannot be processed is answered with a RejectPDU
// (ISO 9506-2 clause 8.6) instead of being dropped, so the peer's request
// does not wait for its timeout; the association continues.
func (c *Conn) dispatchPDU(ctx context.Context, mmsPayload []byte) error {
	if c.mmsOpts.MaxPDUSize > 0 && len(mmsPayload) > c.mmsOpts.MaxPDUSize {
		c.logger.Warn("mms: PDU exceeds negotiated size", "size", len(mmsPayload), "max", c.mmsOpts.MaxPDUSize)
		return c.rejectOversized(ctx, mmsPayload)
	}

	kind, content, err := pdu.DecodePdu(mmsPayload)
	if err != nil {
		c.logger.Warn("mms: malformed PDU", "error", err)
		reason := ReasonInvalidPDU
		if errors.Is(err, pdu.ErrUnknownPduType) {
			reason = ReasonUnknownPDUType
		}
		return c.sendReject(ctx, 0, false, RejectPDUError, reason)
	}

	switch kind {
	case pdu.PduConcludeRequest:
		if err := c.handleConclude(ctx); err != nil {
			return err
		}
		return errConcluded
	case pdu.PduConfirmedRequest:
		return c.handleConfirmedRequest(ctx, content)
	case pdu.PduCancelRequest:
		return c.handleCancelRequest(ctx, content)
	default:
		c.logger.Warn("mms: unexpected PDU kind", "kind", kind)
		return nil
	}
}

// rejectOversized answers a PDU larger than the negotiated
// localDetailCalled. For a Confirmed-Request whose invokeID can be read,
// IEC 61850-8-1 clause 8.1.3.5 (Write) and 8.1.3.6.1 (DefineNamedVariableList)
// require Reject confirmed-requestPDU value-out-of-range (ISO 9506-2
// clause 8.6); otherwise Reject pdu-error invalid-pdu without an invokeID.
// Only the invokeID, the first element inside the outer tag, is read: the
// rest of the PDU is not decoded.
func (c *Conn) rejectOversized(ctx context.Context, mmsPayload []byte) error {
	if invokeID, ok := pdu.RecoverRequestInvokeID(mmsPayload); ok {
		return c.sendReject(ctx, invokeID, true, RejectConfirmedRequest, ReasonValueOutOfRange)
	}
	return c.sendReject(ctx, 0, false, RejectPDUError, ReasonInvalidPDU)
}

func (c *Conn) handleConfirmedRequest(ctx context.Context, content []byte) error {
	invokeID, serviceRaw, err := codec.UnmarshalConfirmedRequest(content)
	if err != nil {
		c.logger.Warn("mms: malformed confirmed request", "error", err)
		return c.rejectEnvelope(ctx, err)
	}

	err = c.answerConfirmed(ctx, invokeID, serviceRaw)
	if c.mmsOpts.Responded != nil {
		c.mmsOpts.Responded(invokeID, err)
	}
	return err
}

// answerConfirmed runs the handler for one confirmed request and writes
// its answer.
func (c *Conn) answerConfirmed(ctx context.Context, invokeID codec.InvokeID, serviceRaw asn1.RawValue) error {
	respTag, constructed, respPayload, err := c.handler(ctx, invokeID, serviceRaw.Tag, serviceRaw.Bytes)
	if err != nil {
		if rejErr, ok := errors.AsType[*RejectError](err); ok {
			return c.sendReject(ctx, invokeID, true, rejErr.Type, rejErr.Reason)
		}
		if svcErr, ok := errors.AsType[*ServiceError](err); ok {
			return c.sendData(ctx, codec.MarshalConfirmedErrorFields(invokeID, svcErr.ErrorClass, svcErr.ErrorCode, svcErr.Fields))
		}
		return c.sendError(ctx, invokeID, 7, 1) // access: object-access-unsupported
	}

	respPdu, err := codec.MarshalConfirmedResponse(invokeID, respTag, constructed, respPayload)
	if err != nil {
		return fmt.Errorf("serverconn: marshal response: %w", err)
	}

	// A response that does not fit the negotiated PDU size is answered
	// with ServiceError service pdu-size (IEC 61850-8-1 clauses
	// 8.1.3.4.3.2, 8.1.3.4.3.5 and Table 17: value 3 of ISO 9506:1990).
	if c.mmsOpts.MaxPDUSize > 0 && len(respPdu) > c.mmsOpts.MaxPDUSize {
		c.logger.Warn("mms: response exceeds negotiated PDU size",
			"invoke_id", invokeID, "size", len(respPdu), "max", c.mmsOpts.MaxPDUSize)
		return c.sendError(ctx, invokeID, ErrorClassService, ErrorCodePDUSize)
	}

	return c.sendData(ctx, respPdu)
}

// sendReject reports a Reject PDU to MMSOptions.Rejected and writes it.
func (c *Conn) sendReject(ctx context.Context, invokeID codec.InvokeID, hasInvokeID bool, rejectType, reason int) error {
	if c.mmsOpts.Rejected != nil {
		c.mmsOpts.Rejected(invokeID, hasInvokeID, rejectType, reason)
	}
	if hasInvokeID {
		return c.sendData(ctx, codec.MarshalRejectPDU(invokeID, rejectType, reason))
	}
	return c.sendData(ctx, codec.MarshalRejectPDUNoInvokeID(rejectType, reason))
}

// rejectEnvelope answers a Confirmed-Request whose envelope could not be
// decoded: with originalInvokeID when it was read (reason
// invalid-argument), without it otherwise (reason invalid-invokeID when
// the invokeID is outside Unsigned32, pdu-error invalid-pdu when it is
// unreadable). ISO 9506-2 clause 8.6.
func (c *Conn) rejectEnvelope(ctx context.Context, err error) error {
	envErr, _ := errors.AsType[*codec.EnvelopeError](err)
	switch {
	case envErr != nil && envErr.HasInvokeID:
		return c.sendReject(ctx, envErr.InvokeID, true, RejectConfirmedRequest, ReasonInvalidArgument)
	case envErr != nil && envErr.InvalidInvokeID:
		return c.sendReject(ctx, 0, false, RejectConfirmedRequest, ReasonInvalidInvokeID)
	default:
		return c.sendReject(ctx, 0, false, RejectPDUError, ReasonInvalidPDU)
	}
}

// ServiceError class service (4), code pdu-size (3) (IEC 61850-8-1
// Table 17): sent when a response does not fit the negotiated PDU size.
const (
	ErrorClassService = 4
	ErrorCodePDUSize  = 3
)

// NestingLevel returns the negotiated dataStructureNestingLevel, or the
// locally configured level before the association is accepted.
func (c *Conn) NestingLevel() int {
	return c.mmsOpts.DataStructureNestingLevel
}

// MaxPDUSize returns the negotiated maximum MMS PDU size, or the locally
// configured maximum before the association is accepted.
func (c *Conn) MaxPDUSize() int {
	return c.mmsOpts.MaxPDUSize
}

func (c *Conn) sendError(ctx context.Context, invokeID codec.InvokeID, errorClass, errorCode int) error {
	errPdu := codec.MarshalConfirmedError(invokeID, errorClass, errorCode)
	return c.sendData(ctx, errPdu)
}

// DefaultWriteTimeout bounds a server write when MMSOptions.WriteTimeout
// is not positive.
const DefaultWriteTimeout = 10 * time.Second

// writeContext returns the context of a write: the write's bound is the
// earliest of the write timeout, ctx's deadline and deadline (when it is
// not zero), and the context ends lead before it (sendLead, or half the
// time left when that is less), so that a transport Send that honours
// its context returns before the bound. sendBounded waits lead past the
// context's deadline before it abandons the Send.
func (c *Conn) writeContext(ctx context.Context, deadline time.Time) (wctx context.Context, cancel context.CancelFunc, lead time.Duration) {
	timeout := c.mmsOpts.WriteTimeout
	if timeout <= 0 {
		timeout = DefaultWriteTimeout
	}
	bound := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(bound) {
		bound = dl
	}
	if !deadline.IsZero() && deadline.Before(bound) {
		bound = deadline
	}
	lead = max(0, min(sendLead, time.Until(bound)/2))
	wctx, cancel = context.WithDeadline(ctx, bound.Add(-lead))
	return wctx, cancel, lead
}

// acquire waits for the send lock until ctx ends.
func (c *Conn) acquire(ctx context.Context) error {
	select {
	case c.sendSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Conn) release() { <-c.sendSem }

// write sends one encoded frame under the send lock, bounded by ctx and
// the write timeout. When the lock or the write is not obtained in time
// the writer of the association is stalled, or the stream is broken:
// the transport is closed, which ends Serve. The transport's Send runs on
// a goroutine of its own (sendBounded): one that ignores its context and
// Close is abandoned at the bound. So is the transport's Close
// (CloseWithin): write waits for it until ctx ends, at most closeTimeout.
func (c *Conn) write(ctx context.Context, data []byte) error {
	wctx, cancel, lead := c.writeContext(ctx, time.Time{})
	defer cancel()
	if err := c.acquire(wctx); err != nil {
		_ = c.CloseWithin(ctx)
		return err
	}
	err := c.sendBounded(wctx, lead, data)
	if err != nil {
		_ = c.CloseWithin(ctx)
	}
	return err
}

// ErrSendAbandoned is matched by the error of a write whose transport
// Send had not returned at its bound (the write timeout, or the earlier
// deadline of the caller): it was abandoned and counted
// (MMSOptions.Abandon), whether the frame reached the peer is unknown,
// and the transport is closed. It also matches the bound's cause,
// context.DeadlineExceeded for a deadline.
var ErrSendAbandoned = errors.New("serverconn: transport Send not returned at its bound")

// ErrClosing is the error of a write after the transport's Close started:
// nothing is written.
var ErrClosing = errors.New("serverconn: transport closing")

// sendLead is how much earlier than the write's bound the context of the
// transport's Send ends (at most half the time left), so that a Send that
// honours its context returns before the bound and is not counted as
// abandoned.
const sendLead = 20 * time.Millisecond

// sendBounded calls the transport's Send with the send lock held, on a
// goroutine of its own that gives the lock back when Send returns, and
// waits for it until ctx ends, and lead longer when ctx ended by its
// deadline (the write's bound; writeContext); when ctx has ended
// already, or the transport's Close has started, Send is not called. A
// Send that has not returned by then is abandoned (MMSOptions.Abandon):
// it keeps the send lock, so nothing more is written on the association,
// until it returns. A Send that calls runtime.Goexit ends the calling
// goroutine, as if it had run there.
func (c *Conn) sendBounded(ctx context.Context, lead time.Duration, data []byte) error {
	if err := contextEnded(ctx); err != nil {
		// The bound has passed before the write started: nothing is
		// written.
		c.release()
		return err
	}
	if c.closeStarted.Load() {
		c.release()
		return ErrClosing
	}
	call := c.watch(c.abandonSend)
	var err error
	go func() {
		defer call.finish()
		defer c.release()
		err = c.transportCall("Send", func() error { return c.transport.Send(ctx, data) })
		call.returned = true
	}()
	select {
	case <-call.done:
	case <-ctx.Done():
		if lead > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// The write's bound is lead after ctx's deadline.
			t := time.NewTimer(lead)
			select {
			case <-call.done:
			case <-t.C:
			}
			t.Stop()
		}
		if call.abandon() {
			return fmt.Errorf("%w: %w", ErrSendAbandoned, context.Cause(ctx))
		}
		<-call.done
	}
	if !call.returned {
		runtime.Goexit()
	}
	return err
}

// testHookBound, when set by a test, runs when the connection stops
// waiting for a call, before the call is abandoned. It is atomic: a
// timer that ends the wait may run it while the test resets it.
var testHookBound atomic.Pointer[func(*watchedCall)]

// The states of a watched call.
const (
	callRunning int32 = iota
	callFinished
	callAbandoned
)

// watchedCall is a call of the transport on a goroutine that the
// connection may stop waiting for. done is closed when the goroutine
// finished it, returned is set before when the call returned (not
// runtime.Goexit).
type watchedCall struct {
	account  func() (returned func()) // counts the call when it is abandoned; may be nil
	state    atomic.Int32
	done     chan struct{}
	recorded chan struct{} // closed once abandon recorded the call
	returned bool
	release  func()
}

func (c *Conn) watch(account func() (returned func())) *watchedCall {
	return &watchedCall{account: account, done: make(chan struct{}), recorded: make(chan struct{})}
}

// finish ends the call on its own goroutine; a call that was abandoned
// gives back what abandon took.
func (w *watchedCall) finish() {
	if !w.state.CompareAndSwap(callRunning, callFinished) {
		<-w.recorded
		if w.release != nil {
			w.release()
		}
	}
	close(w.done)
}

// abandon stops waiting for the call and reports whether it still ran
// and is now abandoned, counted once; false: it finished as the bound
// came, and done is (about to be) closed, or another waiter abandoned
// it already.
func (w *watchedCall) abandon() bool {
	if hook := testHookBound.Load(); hook != nil {
		(*hook)(w)
	}
	if !w.state.CompareAndSwap(callRunning, callAbandoned) {
		return false
	}
	if w.account != nil {
		w.release = w.account()
	}
	close(w.recorded)
	return true
}

func (c *Conn) sendData(ctx context.Context, mmsPdu []byte) error {
	return c.write(ctx, isostack.EncodeData(c.contexts, mmsPdu))
}

// SendUnconfirmed sends a pre-encoded MMS unconfirmed PDU (e.g.
// InformationReport) over the connection. Safe for concurrent use with
// the Serve loop.
//
// The wait for earlier writes ends with ctx: a write that has not started
// when ctx is done, or whose deadline has passed, is skipped, nothing of
// it is on the wire and the association stays usable (a writer stalled
// on a peer that stopped reading is ended by the write timeout).
// Cancelling ctx ends the caller's wait, not a started write: abandoning
// a PDU half-written would corrupt the stream. A write in progress
// continues in the background, bounded by the earlier of the deadline of
// ctx and the write timeout. A write that fails, or that a deadline cuts,
// leaves the stream unusable, so the transport is closed, which ends
// Serve.
func (c *Conn) SendUnconfirmed(ctx context.Context, mmsPdu []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.acquire(ctx); err != nil {
		return err
	}
	// A write whose deadline passed while it waited is skipped.
	if err := contextEnded(ctx); err != nil {
		c.release()
		return err
	}
	dl, _ := ctx.Deadline()
	wctx, cancel, lead := c.writeContext(context.WithoutCancel(ctx), dl)
	data := isostack.EncodeData(c.contexts, mmsPdu)
	done := make(chan error, 1)
	go func() {
		defer cancel()
		err := c.sendBounded(wctx, lead, data)
		if err != nil {
			_ = c.CloseWithin(context.Background())
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// contextEnded returns ctx.Err(), or context.DeadlineExceeded once the
// deadline of ctx has passed, also before its timer has fired.
func contextEnded(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok && !time.Now().Before(dl) {
		return context.DeadlineExceeded
	}
	return nil
}

// Close closes the transport, ending Serve, and waits for its Close at
// most closeTimeout (CloseWithin).
func (c *Conn) Close() error {
	return c.CloseWithin(context.Background())
}

// closeTimeout bounds every Close of the transport: one that has not
// returned closeTimeout after it started is abandoned and counted
// (MMSOptions.Abandon), whether or not anyone waits for it.
const closeTimeout = time.Second

// ErrCloseNotReturned is matched by the error of CloseWithin when the
// transport's Close had not returned at the end of the wait: it is
// abandoned and counted (MMSOptions.Abandon), at the latest closeTimeout
// after it started.
var ErrCloseNotReturned = errors.New("serverconn: transport Close not returned at its bound")

// errCloseExited is the error of a transport Close that called
// runtime.Goexit: only its own goroutine ended.
var errCloseExited = errors.New("serverconn: transport Close called runtime.Goexit")

// StartClose starts the transport's Close, once for the connection, on a
// goroutine of its own, and returns without waiting for it. From then on
// nothing is written. A Close that has not returned closeTimeout after
// it started is abandoned and counted (MMSOptions.Abandon) by a timer
// that runs library code only.
func (c *Conn) StartClose() { c.startClose() }

func (c *Conn) startClose() *watchedCall {
	c.closeOnce.Do(func() {
		c.closeStarted.Store(true)
		call := c.watch(c.abandonClose)
		c.closing = call
		overdue := time.AfterFunc(closeTimeout, func() { call.abandon() })
		go func() {
			defer call.finish()
			defer overdue.Stop()
			c.closeErr = c.transportCall("Close", c.transport.Close)
			call.returned = true
		}()
	})
	return c.closing
}

// CloseWithin starts the transport's Close (StartClose) and waits for it
// until ctx ends, and at most closeTimeout after it started. A Close that
// has not returned when a wait that began before ctx ended ends is
// abandoned and counted then (MMSOptions.Abandon); when ctx had ended
// before the wait began, the Close's own bound counts it. It returns the
// Close's error, or an error matching ErrCloseNotReturned and the cause
// of the bound.
func (c *Conn) CloseWithin(ctx context.Context) error {
	waited := contextEnded(ctx) == nil
	call := c.startClose()
	cause := context.DeadlineExceeded
	select {
	case <-call.done:
	case <-call.recorded:
	case <-ctx.Done():
		cause = context.Cause(ctx)
		if waited {
			call.abandon()
		}
	}
	if call.state.Load() != callFinished {
		return fmt.Errorf("%w: %w", ErrCloseNotReturned, cause)
	}
	<-call.done
	if !call.returned {
		return errCloseExited
	}
	return c.closeErr
}

// handleCancelRequest handles CancelRequestPDU. Since requests are
// processed synchronously, there is never an in-flight request to
// cancel — respond with CancelError (invokeID-unknown).
func (c *Conn) handleCancelRequest(ctx context.Context, content []byte) error {
	invokeID, err := berutil.DecodeUnsigned(content)
	if err != nil || invokeID > codec.MaxInvokeID {
		// Cancel-RequestPDU ::= Unsigned32; a malformed one is answered
		// with Reject cancel-requestPDU (ISO 9506-2 clause 8.6).
		c.logger.Warn("mms: malformed cancel request", "error", err)
		reason := ReasonCancelOther
		if err == nil {
			reason = ReasonCancelInvalidInvokeID
		}
		return c.sendReject(ctx, 0, false, RejectCancelRequest, reason)
	}
	cancelErr := codec.MarshalCancelError(codec.InvokeID(invokeID), 10, 1) // cancel: invoke-id-unknown
	return c.sendData(ctx, cancelErr)
}
