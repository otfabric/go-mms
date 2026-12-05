// SPDX-License-Identifier: MIT

package mms

import (
	"fmt"
	"time"

	"github.com/otfabric/go-mms/internal/pdu"
)

// Metrics receives operational events from a [Client] or [Server]. Set it
// with [DialOptions.Metrics] or [ServerOptions.Metrics]; when nil, events
// are dropped ([NopMetrics]).
//
// go-mms has no metrics dependency. Adapt this interface to the metrics
// library of your choice (Prometheus, OpenTelemetry, expvar, ...); see
// OBSERVABILITY.md for a Prometheus example.
//
// On a client, methods are called synchronously on the goroutine that
// completed the operation; on a server, on a goroutine of the server's
// own, in order, after the operation (since v1.21.0): at most 256 events
// wait, and one beyond, or one whose method calls runtime.Goexit, is
// dropped and counted in [Server.DroppedMetricsEvents]. Implementations
// must be safe for concurrent use and should return quickly. Embed [NopMetrics] in your implementation so that methods
// added to this interface in later minor releases do not break your build.
type Metrics interface {
	// ObserveRequest is called once per confirmed service request: by the
	// client when the response (or error) is delivered to the caller, and
	// by the server after the response, ServiceError or Reject was written
	// to the transport (or its write failed). A write is not an answer the
	// peer received. Before v1.13.0 the server called it before the write.
	ObserveRequest(RequestEvent)

	// ObserveConnection is called when an association is established,
	// rejected or ends. On a client, the end (ConnectionClosed) is
	// reported on the reader goroutine before [Client.Done] is closed, or
	// with [DialOptions.ObservationQueue] on the client's observation
	// goroutine after it; the other states on the goroutine of Dial. On a
	// server, every state is reported on the server's metrics goroutine,
	// after the association's MaxAssociations slot was given back for
	// ConnectionRejected and ConnectionClosed (since v1.21.0; before, on
	// the association's Serve goroutine).
	ObserveConnection(ConnectionEvent)
}

// NopMetrics is a [Metrics] implementation that discards all events. Embed
// it in custom implementations to stay forward compatible.
type NopMetrics struct{}

// ObserveRequest implements [Metrics].
func (NopMetrics) ObserveRequest(RequestEvent) {}

// ObserveConnection implements [Metrics].
func (NopMetrics) ObserveConnection(ConnectionEvent) {}

// ObserveReportDropped implements [ReportDropObserver].
func (NopMetrics) ObserveReportDropped(ReportDroppedEvent) {}

// ReportDropObserver is implemented by a [Metrics] that counts the
// InformationReports a full report queue loses ([DialOptions.ReportQueue]).
// When the Metrics of [DialOptions.Metrics] implements it, the client
// calls ObserveReportDropped once for every lost report, on the client's
// observation goroutine ([DialOptions.ObservationQueue]), so a handler
// that blocks does not hold it back. A full observation queue drops the
// event too, counted in [ObservationStats.Dropped]; [Client.ReportStats]
// counts every loss. [NopMetrics] implements it and discards the event.
type ReportDropObserver interface {
	ObserveReportDropped(ReportDroppedEvent)
}

// ReportDroppedEvent describes one InformationReport that a full report
// queue dropped.
type ReportDroppedEvent struct {
	// RemoteAddr is the peer address when the transport implements
	// [RemoteAddrTransport], otherwise "".
	RemoteAddr string
	// Full is the queue's policy: [ReportDropNewest] or
	// [ReportDropOldest]; a report lost after a [ReportWait] wait is
	// reported as ReportDropNewest.
	Full ReportQueueFull
	// Dropped is the number of reports the client has dropped, this one
	// included.
	Dropped uint64
}

// Role says which side of an association reported an event.
type Role int

// Roles.
const (
	RoleClient Role = iota
	RoleServer
)

// String returns "client" or "server".
func (r Role) String() string {
	switch r {
	case RoleClient:
		return "client"
	case RoleServer:
		return "server"
	default:
		return fmt.Sprintf("Role(%d)", int(r))
	}
}

// Service identifies an MMS confirmed service, for example in a
// [RequestEvent]. Its String method returns the ISO 9506 service name
// ("Read", "GetNameList", ...), suitable as a metrics label.
type Service int

// Confirmed services handled by go-mms.
const (
	ServiceStatus                         = Service(pdu.ServiceStatus)
	ServiceGetNameList                    = Service(pdu.ServiceGetNameList)
	ServiceIdentify                       = Service(pdu.ServiceIdentify)
	ServiceRead                           = Service(pdu.ServiceRead)
	ServiceWrite                          = Service(pdu.ServiceWrite)
	ServiceGetVariableAccessAttributes    = Service(pdu.ServiceGetVariableAccessAttrs)
	ServiceDefineNamedVariableList        = Service(pdu.ServiceDefineNamedVariableList)
	ServiceGetNamedVariableListAttributes = Service(pdu.ServiceGetNamedVariableListAttrs)
	ServiceDeleteNamedVariableList        = Service(pdu.ServiceDeleteNamedVariableList)
	ServiceFileOpen                       = Service(pdu.ServiceFileOpen)
	ServiceFileRead                       = Service(pdu.ServiceFileRead)
	ServiceFileClose                      = Service(pdu.ServiceFileClose)
	ServiceFileRename                     = Service(pdu.ServiceFileRename)
	ServiceFileDelete                     = Service(pdu.ServiceFileDelete)
	ServiceFileDirectory                  = Service(pdu.ServiceFileDirectory)
	ServiceObtainFile                     = Service(pdu.ServiceObtainFile)
	ServiceReadJournal                    = Service(pdu.ServiceReadJournal)
	ServiceUnknown                        = Service(pdu.ServiceUnknown)

	// ServiceInitializeJournal and ServiceGetDomainAttributes are served
	// by [Server]; the client does not send them. Before v1.13.0 the
	// server reported them as ServiceUnknown;
	// [ServerOptions.LegacyServiceUnknown] restores that in its request
	// events (since v1.14.0).
	ServiceInitializeJournal   = Service(pdu.ServiceInitializeJournal)
	ServiceGetDomainAttributes = Service(pdu.ServiceGetDomainAttributes)
)

// String returns the ISO 9506 name of the service.
func (s Service) String() string {
	if s < 0 || s > ServiceGetDomainAttributes {
		return fmt.Sprintf("Service(%d)", int(s))
	}
	return pdu.ServiceKind(s).String()
}

// serviceFromTag maps a ConfirmedServiceRequest CHOICE tag to a Service.
func serviceFromTag(tag int) Service {
	return Service(pdu.ClassifyServiceTag(tag))
}

// RequestEvent describes one completed confirmed request.
type RequestEvent struct {
	Role     Role
	Service  Service
	InvokeID InvokeID
	// Duration is the time from sending the request to receiving the
	// response (client) or from receiving the request to sending the
	// response (server).
	Duration time.Duration
	// Err is nil on success. On the client it is the error returned to the
	// caller (inspect it with errors.Is / errors.As, e.g. [*ServiceError]).
	// On the server it is the handler error that was turned into a
	// ConfirmedErrorPDU, or the error that prevented sending the response.
	Err error
	// AssociationID identifies the server's association ([ServerConn.ID]),
	// as in [SecurityEvent]; 0 on the client. It is a key, not a metric
	// label. Since v1.13.0.
	AssociationID uint64
}

// ConnectionState is the association state reported in a
// [ConnectionEvent].
type ConnectionState int

// Connection states.
const (
	// ConnectionEstablished: the association was accepted.
	ConnectionEstablished ConnectionState = iota
	// ConnectionRejected: the association attempt failed or was rejected
	// (for example by the server's Authenticator). Err holds the reason.
	ConnectionRejected
	// ConnectionClosed: an established association ended. Err is nil after
	// an orderly Conclude or Release and holds the cause otherwise.
	ConnectionClosed
)

// String returns "established", "rejected" or "closed".
func (s ConnectionState) String() string {
	switch s {
	case ConnectionEstablished:
		return "established"
	case ConnectionRejected:
		return "rejected"
	case ConnectionClosed:
		return "closed"
	default:
		return fmt.Sprintf("ConnectionState(%d)", int(s))
	}
}

// ConnectionEvent describes an association state change.
type ConnectionEvent struct {
	Role  Role
	State ConnectionState
	// RemoteAddr is the peer address when the transport implements
	// [RemoteAddrTransport], otherwise "".
	RemoteAddr string
	Err        error
	// AssociationID identifies the server's association attempt
	// ([ServerConn.ID]), as in [SecurityEvent], also for a rejected one;
	// 0 on the client. It is a key, not a metric label. Since v1.13.0.
	AssociationID uint64
}

func metricsOrNop(m Metrics) Metrics {
	if m == nil {
		return NopMetrics{}
	}
	return m
}

func remoteAddrOf(t Transport) string {
	if ra, ok := t.(RemoteAddrTransport); ok {
		if a := ra.RemoteAddr(); a != nil {
			return a.String()
		}
	}
	return ""
}

// metricsSink returns the configured Metrics or NopMetrics. Clients built
// directly in tests may have no metrics set.
func (c *Client) metricsSink() Metrics {
	return metricsOrNop(c.metrics)
}
