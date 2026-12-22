// SPDX-License-Identifier: MIT

package iso

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"runtime/debug"

	"github.com/otfabric/go-cotp"
	"github.com/otfabric/go-mms/internal/panicval"
)

// ConnectionRequest describes a connection a [Listener] has accepted, for
// a connection authorizer ([WithConnectionAuthorizer]). It is a
// description: its slices are copies, and changing it changes nothing.
type ConnectionRequest struct {
	// RemoteAddr is the peer's network address: an address, not an
	// authentication.
	RemoteAddr net.Addr
	// TLS is the state of the connection's TLS session ([WithTLSConfig]),
	// nil without TLS. The peer's certificate is verified
	// cryptographically only when VerifiedChains is not empty, which
	// tls.RequireAndVerifyClientCert (or tls.VerifyClientCertIfGiven with
	// a certificate) ensures; PeerCertificates alone are claimed.
	TLS *tls.ConnectionState
	// CallingTSelector and CalledTSelector are the transport selectors of
	// the COTP connection request (X.224 parameters 0xC1 and 0xC2), nil
	// when absent. They are claimed by the peer.
	CallingTSelector []byte
	CalledTSelector  []byte
}

// WithConnectionAuthorizer makes a [Listener] ask f before it completes
// the COTP handshake of a connection it accepted: after the TLS handshake
// and the checks of X.224 class 0 and [WithCalledTSelector], before the
// Connection Confirm is written and before the MMS association is
// attempted. A nil error accepts; any other error refuses: the listener
// answers the Connection Request with a Disconnect Request, reason 0
// (reason not specified, X.224 clause 13.5.3), and closes the
// connection. The error text stays local. It is supplemental to the
// checks of the transport and TLS ([WithTLSConfig]) and can only refuse
// what they allow; it grants the connection, for its life. To end a
// connection it granted, the application ends its association
// ([mms.ServerConn.Abort]).
//
// It runs on the connection's handshake goroutine: no other connection
// waits for it, and the connection holds one of the listener's 64
// handshake places while it runs, for at most the handshake deadline. ctx
// carries the handshake deadline ([WithHandshakeTimeout]) and ends when
// the listener is closed. A decision that does not let the connection
// through: an error; a panic (logged with its stack); a call of
// runtime.Goexit, after which the connection is closed; and a nil
// returned after ctx ended. At the deadline, or at [Listener.Close], the
// listener closes a connection whose decision has not returned and gives
// its handshake place back; the goroutine lingers until f returns
// ([ListenerStats.Lingering]), and what f returns then is discarded.
//
// It is a [Listener] option: [Dial] and [DialTCP] fail when it is set.
// A nil f leaves the listener without one. Since v1.13.0.
func WithConnectionAuthorizer(f func(ctx context.Context, req ConnectionRequest) error) Option {
	return func(o *Options) {
		o.connAuthorizer = f
	}
}

// SecurityEventKind is the kind of a [SecurityEvent].
type SecurityEventKind int

// The kinds of security events of a [Listener].
const (
	// HandshakeFailed: the TLS or COTP handshake of an accepted
	// connection failed or timed out, and the connection was closed.
	HandshakeFailed SecurityEventKind = iota + 1
	// ConnectionRefused: the connection authorizer refused the
	// connection; the Disconnect Request was written (or its write
	// failed) and the connection closed. Err is the authorizer's error,
	// or says it panicked or returned too late.
	ConnectionRefused
	// CallbackExited: a callback on the handshake goroutine (of the TLS
	// configuration or the connection authorizer) called
	// runtime.Goexit; the connection was closed.
	CallbackExited
)

// String returns the kind's name, for example "connection-refused".
func (k SecurityEventKind) String() string {
	switch k {
	case HandshakeFailed:
		return "handshake-failed"
	case ConnectionRefused:
		return "connection-refused"
	case CallbackExited:
		return "callback-exited"
	default:
		return fmt.Sprintf("SecurityEventKind(%d)", int(k))
	}
}

// SecurityEvent is a security-relevant fact a [Listener] detected before
// it handed a connection to Accept: no MMS association exists yet, so it
// carries the address only.
type SecurityEvent struct {
	Kind SecurityEventKind
	// RemoteAddr is the peer's network address.
	RemoteAddr net.Addr
	// Err is the reason.
	Err error
}

// WithSecurityEvents makes a [Listener] report the facts of
// [SecurityEventKind] to f. f is called on a goroutine of the listener's
// own, in order, after the connection was closed and its handshake place
// given back: an f that blocks holds no handshake place and no other
// connection. The events have a queue and a goroutine apart from the log
// records of [WithLogger] (since v1.27.0): a log handler that blocks, or
// any number of records, neither delays nor drops one. At most 256 events
// wait; one beyond is dropped and counted in
// [ListenerStats.DroppedSecurityEvents]. A panic in f is logged (with
// [WithLogger]) and changes nothing; the event is a copy. Ignored by
// [Dial] and [DialTCP]. Since v1.13.0; before v1.20.0 f was called on the
// handshake goroutine and held the handshake place.
func WithSecurityEvents(f func(SecurityEvent)) Option {
	return func(o *Options) {
		o.securityEvents = f
	}
}

// ErrDecisionEnded is the reason of a connection whose authorizer
// accepted after the handshake deadline or after the listener was
// closed: the connection is refused.
var ErrDecisionEnded = errors.New("iso: decision returned after the handshake ended")

// errCallbackExited reports a callback that called runtime.Goexit.
var errCallbackExited = errors.New("iso: a callback called runtime.Goexit")

// errServerOption is returned by Dial and DialTCP for a Listener option
// that is a decision point.
var errServerOption = errors.New("iso: WithConnectionAuthorizer is a Listener option")

// observe queues the report of e to WithSecurityEvents on the listener's
// events lane: no goroutine of the listener calls it.
func (l *Listener) observe(e SecurityEvent) {
	f := l.opts.securityEvents
	if f == nil {
		return
	}
	l.events.Put(func() {
		defer func() {
			if r := recover(); r != nil && l.log != nil {
				l.log.Error("iso: SecurityEvents did not return normally", "value", panicval.String(r), "stack", string(debug.Stack()))
			}
		}()
		f(e)
	})
}

// onConnect returns the cotp.ServerConfig.OnConnect of a connection, nil
// without a connection authorizer: go-cotp's default policy then applies.
func (l *Listener) onConnect(conn net.Conn, refused *error) func(context.Context, cotp.ConnectIndication) (cotp.AcceptDecision, error) {
	authorize := l.opts.connAuthorizer
	if authorize == nil {
		return nil
	}
	return func(ctx context.Context, ind cotp.ConnectIndication) (cotp.AcceptDecision, error) {
		// go-cotp's default policy, which an OnConnect replaces, checks
		// the configured called selector; go-cotp refused a class other
		// than 0 before it asked.
		if sel := l.opts.calledTSelector; sel != nil && (ind.CalledSelector == nil || !bytes.Equal(sel, ind.CalledSelector)) {
			return cotp.AcceptDecision{Action: cotp.ConnectReject, RejectReason: cotp.ReasonAddressUnknown}, nil
		}
		req := ConnectionRequest{
			RemoteAddr:       conn.RemoteAddr(),
			CallingTSelector: ind.CallingSelector,
			CalledTSelector:  ind.CalledSelector,
		}
		if tc, ok := conn.(*tls.Conn); ok {
			st := tc.ConnectionState()
			req.TLS = &st
		}
		err := l.decide(ctx, authorize, req)
		if err == nil {
			return cotp.AcceptDecision{Action: cotp.ConnectAccept}, nil
		}
		*refused = err
		if l.log != nil {
			l.log.Info("iso: connection refused by the authorizer", "remote_addr", conn.RemoteAddr().String(), "error", err)
		}
		return cotp.AcceptDecision{Action: cotp.ConnectReject, RejectReason: cotp.ReasonNotSpecified}, nil
	}
}

// decide runs the connection authorizer and returns nil when it accepts.
func (l *Listener) decide(ctx context.Context, authorize func(context.Context, ConnectionRequest) error, req ConnectionRequest) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if l.log != nil {
				l.log.Error("iso: connection authorizer did not return normally", "remote_addr", req.RemoteAddr.String(), "value", panicval.String(r), "stack", string(debug.Stack()))
			}
			err = fmt.Errorf("iso: connection authorizer did not return normally: %s", panicval.String(r))
		}
	}()
	err = authorize(ctx, req)
	if err == nil && (l.isClosed() || ctx.Err() != nil) {
		err = ErrDecisionEnded
	}
	return err
}

// isClosed reports whether Close was called.
func (l *Listener) isClosed() bool {
	select {
	case <-l.closed:
		return true
	default:
		return false
	}
}
