# Observability

go-mms reports through two independent channels, both off by default:

- **Logging** via Go's `log/slog` (`DialOptions.Logger`,
  `ServerOptions.Logger`, `iso.WithLogger`).
- **Metrics** via the `Metrics` interface (`DialOptions.Metrics`,
  `ServerOptions.Metrics`). go-mms has no metrics dependency; you adapt
  the interface to Prometheus, OpenTelemetry, expvar, etc.
- **Security events** via `ServerOptions.SecurityEvents` and
  `iso.WithSecurityEvents`: typed facts for audit and detection (see
  [Security events](#security-events)).

## Metrics

```go
type Metrics interface {
    ObserveRequest(RequestEvent)
    ObserveConnection(ConnectionEvent)
}
```

| Type | Fields / values |
|------|-----------------|
| `RequestEvent` | `Role`, `Service`, `InvokeID`, `Duration`, `Err`, `AssociationID` (server) |
| `ConnectionEvent` | `Role`, `State`, `RemoteAddr`, `Err`, `AssociationID` (server) |
| `ReportDroppedEvent` | `RemoteAddr`, `Full` (`ReportDropNewest` or `ReportDropOldest`), `Dropped` (reports the client's queue has dropped so far) |
| `Role` | `RoleClient` (`"client"`), `RoleServer` (`"server"`) |
| `ConnectionState` | `ConnectionEstablished`, `ConnectionRejected`, `ConnectionClosed` (`"established"`, `"rejected"`, `"closed"`) |
| `Service` | `ServiceStatus`, `ServiceGetNameList`, `ServiceIdentify`, `ServiceRead`, `ServiceWrite`, `ServiceGetVariableAccessAttributes`, `ServiceDefineNamedVariableList`, `ServiceGetNamedVariableListAttributes`, `ServiceDeleteNamedVariableList`, `ServiceFileOpen`, `ServiceFileRead`, `ServiceFileClose`, `ServiceFileRename`, `ServiceFileDelete`, `ServiceFileDirectory`, `ServiceObtainFile`, `ServiceReadJournal`, `ServiceUnknown`, `ServiceInitializeJournal`, `ServiceGetDomainAttributes` (the last two since v1.13.0; before, `ServiceUnknown`, which `ServerOptions.LegacyServiceUnknown` restores in request events, see below); `String()` returns the ISO 9506 name (`"Read"`, `"GetNameList"`, ...) |

Semantics:

- `ObserveRequest` is called once per confirmed request: on the client when
  the response or error is delivered to the caller (`Duration` = send to
  response), on the server after the response, error or Reject PDU was
  written to the transport (`Duration` = request received to answer
  written; before v1.13.0 the server reported before the write). `Err` is
  nil on success; on the client it is the error returned to the caller,
  on the server the handler error turned into a ConfirmedErrorPDU, joined
  with the error of the write when the write failed. A response written
  is not a response the peer received, nor an effect a device carried out.
- `AssociationID` (server) is `ServerConn.ID` of the association the
  event belongs to: unique among the associations of the process, never
  reused, zero for the client. It joins a request event, the
  `SecurityEvent`s and the connection events of one association. Do not
  use it as a metric label.
- `ObserveConnection` is called when an association is established,
  rejected (`Err` holds the reason, e.g. an `Authenticator` rejection) or
  closed (`Err` nil after an orderly Conclude/Release, and on the
  client after `Close`/`Abort`; the cause otherwise). `RemoteAddr` is set when the
  transport implements `RemoteAddrTransport`.
- `ObserveReportDropped` is optional: a `Metrics` that also implements
  `ReportDropObserver` is called once per InformationReport that a full
  `DialOptions.ReportQueue` loses, on the client's observation goroutine
  (since v1.18.0; before, without an observation queue, on the reader).
  `Client.ReportStats().Lost` counts the same losses without a `Metrics`,
  and the next delivered report announces them in
  `InformationReportIndication.LostBefore`. `NopMetrics`
  implements it. The client finds it by a type assertion on the
  configured `Metrics` value: a wrapper around another `Metrics` must
  implement and forward `ObserveReportDropped`, or drops go unreported
  without a word. Assert it at compile time, as the example below does.
- Methods run synchronously on the goroutine that completed the operation:
  implementations must be safe for concurrent use and return quickly. A
  method that does not return normally is logged at Error level
  (`mms: callback did not return normally`); the event is lost and the
  operation it reports goes on.
- Nil means `NopMetrics`. Embed `NopMetrics` in your implementation so
  methods added in later minor releases do not break your build.

Use `Service.String()`, `Role.String()` and `ConnectionState.String()` as
labels; they are low-cardinality. Do not use `RemoteAddr`, `InvokeID` or
error messages as labels. For an error label, classify with `errors.Is`
(see [ERRORS.md](ERRORS.md)).

Since v1.13.0 the server reports InitializeJournal and GetDomainAttributes
with `Service` values of their own, so their label is `InitializeJournal`
and `GetDomainAttributes`; before, both were `Unknown`. A dashboard or
alert that counts them under `Unknown` keeps working with
`ServerOptions.LegacyServiceUnknown` set (since v1.14.0): the server's
`RequestEvent` for these two services carries `ServiceUnknown`, and the
`mms: request` and `mms: request failed` log lines say `Unknown`. It does
not change the `AuthorizationRequest` or the `SecurityEvent` of a request,
which always name its own service. The client does not send these
services, so its request events are the same either way.

### Example: Prometheus adapter

Example only — go-mms does not depend on `prometheus/client_golang`; copy
this into your application.

```go
import (
    "errors"

    mms "github.com/otfabric/go-mms"
    "github.com/prometheus/client_golang/prometheus"
)

type promMetrics struct {
    mms.NopMetrics // forward compatibility
    requests    *prometheus.CounterVec
    duration    *prometheus.HistogramVec
    connections *prometheus.CounterVec
}

// The optional interface is found by type assertion: assert it.
var _ mms.ReportDropObserver = (*promMetrics)(nil)

func newPromMetrics(reg prometheus.Registerer) *promMetrics {
    m := &promMetrics{
        requests: prometheus.NewCounterVec(prometheus.CounterOpts{
            Name: "mms_requests_total",
            Help: "Confirmed MMS requests by role, service and outcome.",
        }, []string{"role", "service", "result"}),
        duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
            Name:    "mms_request_duration_seconds",
            Help:    "Confirmed MMS request duration.",
            Buckets: prometheus.DefBuckets,
        }, []string{"role", "service"}),
        connections: prometheus.NewCounterVec(prometheus.CounterOpts{
            Name: "mms_connection_events_total",
            Help: "MMS association state changes.",
        }, []string{"role", "state"}),
    }
    reg.MustRegister(m.requests, m.duration, m.connections)
    return m
}

func (m *promMetrics) ObserveRequest(e mms.RequestEvent) {
    role, svc := e.Role.String(), e.Service.String()
    m.requests.WithLabelValues(role, svc, result(e.Err)).Inc()
    m.duration.WithLabelValues(role, svc).Observe(e.Duration.Seconds())
}

func (m *promMetrics) ObserveConnection(e mms.ConnectionEvent) {
    m.connections.WithLabelValues(e.Role.String(), e.State.String()).Inc()
}

func result(err error) string {
    switch {
    case err == nil:
        return "ok"
    case errors.Is(err, mms.ErrServiceRejected):
        return "service_error"
    case errors.Is(err, mms.ErrInvokeTimeout):
        return "timeout"
    case errors.Is(err, mms.ErrClosed):
        return "closed"
    default:
        return "error"
    }
}

// Wiring:
//   m := newPromMetrics(prometheus.DefaultRegisterer)
//   client, err := iso.Dial(ctx, addr, iso.WithClientDialOptions(mms.DialOptions{Metrics: m}))
//   srv := mms.NewServer(mms.ServerOptions{Metrics: m})
```

### OpenTelemetry

The same shape maps onto OpenTelemetry metrics: an `Int64Counter` for
requests and connection events and a `Float64Histogram` for
`RequestEvent.Duration`, with `role`/`service`/`state` as attributes. go-mms
does not create spans; `ObserveRequest` is called after the request
completes, so it can record a span retroactively (start time =
now − `Duration`) if per-request traces are needed.

## Security events

Since v1.13.0 the server and the ISO listener report the security-relevant
facts they detect as typed values
([OBS-R02](https://github.com/otfabric/engineering/blob/main/standards/observability.md#security-relevant-facts)).
The library adds no severity or schema: what a fact means for a site is the
application's to say.

### Security-event capacity

Security facts have a queue, a goroutine and a loss count that log records, metrics
and raw PDUs do not share
([OBS-R03](https://github.com/otfabric/engineering/blob/main/standards/observability.md)):
no number of those, and no `slog.Handler`, `Metrics` or `RawHook` that blocks, takes a
fact's place or holds it back.

| Facts | Admission | Saturation | Delivery | Shutdown |
|---|---|---|---|---|
| `ServerOptions.SecurityEvents` | 256 wait, for the whole server | the newest is dropped, `Server.DroppedSecurityEvents()` | in order, one at a time, on a goroutine of the server | `Shutdown` hands them over within its bound, discards the rest (same counter) and counts a call still running (`Abandoned`, `AbandonedRunning`) |
| `iso.WithSecurityEvents` | 256 wait, for the listener | the newest is dropped, `ListenerStats.DroppedSecurityEvents` | in order, one at a time, on a goroutine of the listener | `Close` hands them over within the handshake timeout, discards the rest (same counter) and counts a call still running (`AbandonedEvents`) |
| The client's `ConnectionClosed` observation (`Metrics.ObserveConnection`) | a place of its own; there is one per client | never dropped for want of a place | on a goroutine of its own, after the observations queued before it and, with a `RawHook`, the release that `Close` makes, whose PDUs it observes; for callbacks that are behind it waits at most 1 s (half of `DrainTimeout` when that is less) after that | `Close` and `Abort` wait for it within their bound; at the bound it no longer waits for the others and is delivered, for which they wait 100 ms more, and one still running then is counted as abandoned (`CloseStats`). When they give up the reader itself, held in a custom `Transport`'s `Receive`, it is dropped, counted (`ObservationStats.DroppedConnectionClosed`) |

A `SecurityEvents` function that blocks loses its own events, counted, and nothing
else. The client reports no other security fact through a queue: a refused
association is the error of `Dial`, and why an association ended is `Client.Err`.

```go
srv := mms.NewServer(mms.ServerOptions{
    SecurityEvents: func(e mms.SecurityEvent) { /* return at once */ },
})
ln, err := iso.Listen(addr, iso.WithSecurityEvents(func(e iso.SecurityEvent) { /* ... */ }))
```

| `mms.SecurityEventKind` | Stage it names | `Err` |
|---|---|---|
| `SecurityAuthentication` | the `Authenticator` decided; before the AARE is written | nil accepts; the refusal otherwise (`ErrDecisionEnded` for a late accept) |
| `SecurityAssociationAccepted` | the accepting AARE was written and the association registered | nil |
| `SecurityAssociationRefused` | an attempt ended without an association (refused, failed, timed out, limit reached) | the reason (`ErrAuthenticationFailed`, `ErrLimitReached`, `ErrDecisionEnded`, `ErrAssociationFailed`, ...) |
| `SecurityDecision` | the `Authorizer` decided a request; before it is carried out or answered | nil allows; the refusal otherwise |
| `SecurityRejected` | the server decided to answer a PDU with a Reject; before the write | `*RejectError` |
| `SecurityCallbackExited` | a callback called `runtime.Goexit` on Serve's goroutine; the transport was closed | matches `ErrCallbackExited` |
| `SecurityAssociationClosed` | an established association ended; Serve is returning | nil after an orderly Conclude/Release, the cause otherwise |

| `iso.SecurityEventKind` | Stage it names |
|---|---|
| `HandshakeFailed` | the TLS or COTP handshake failed or timed out, also one that completed after its deadline; the connection was closed |
| `ConnectionRefused` | the connection authorizer refused; the DR was written (or its write failed) and the connection closed |
| `CallbackExited` | a TLS callback or the connection authorizer called `runtime.Goexit`; the connection was closed |

- **Keys.** Every `mms.SecurityEvent` carries `AssociationID`
  (`ServerConn.ID`: unique in the process, from 1, never reused, assigned
  when Serve starts, so also before an association exists) and
  `RemoteAddr`; a request's event carries `Service`, `InvokeID` and
  `HasInvokeID`. The same `AssociationID` is on `RequestEvent` and
  `ConnectionEvent`, so a decision, the answer `Metrics` reports and the
  close of its association can be joined. An `iso.SecurityEvent` is from
  before an association exists and carries the address only.
  `InvokeIDFromContext` gives a handler the invoke ID of the request it
  serves.
- **Stages.** A decision is not an answer: `SecurityDecision` is reported
  before the request is carried out, `Metrics.ObserveRequest` after its
  answer was written. Neither says that the peer received the answer or
  that a device carried out a write.
- **Cannot change an outcome.** Events are copies; a panic in the
  observer is logged and changes nothing.
- **Configured means active.** Both are explicit options, which a wrapper
  cannot hide.
- **Delivery.** Synchronous, on the goroutine of the association's
  `Server.Serve` (the server) or the connection's handshake goroutine (the
  listener): that association or connection waits while the observer
  runs, the others go on. It must return at once. An application that
  forwards events elsewhere owns the queue, its bound and its drop count.
- **Cheap when unset.** Without `SecurityEvents`, `Authorize` and
  `Metrics`, the server's Read path is pinned at 16 allocations
  (`TestAllocs_RequestPathUnset`, measured with Go 1.26 and 1.27; v1.12.0
  made 15 to 16).
- **Not reported as its own kind:** a request refused by a per-request
  limit (`MaxOpenFiles`, `MaxPeerNVLs`, `MaxAssociationNVLs`,
  `MaxNVLMembers`) is a `RequestEvent` whose `Err` is a ServiceError of
  class resource; input that breaks the session or presentation framing
  ends the association and is reported by `SecurityAssociationClosed`
  with the cause. See
  [KNOWN_LIMITATIONS.md](KNOWN_LIMITATIONS.md#observability-limitations).

## Logging

### Default Behavior

When no logger is configured, go-mms creates a logger backed by an
internal `discardHandler` — a `slog.Handler` whose `Enabled` method
always returns `false`. This means no log records are allocated, formatted,
or written. There is effectively zero overhead.

### Logging Levels

| Level | What is logged | When to use |
|-------|---------------|-------------|
| Disabled (default) | Nothing | Production with no debugging needs |
| `slog.LevelInfo` | Lifecycle events (connected, closed, aborted, concluded, listening) | Basic monitoring |
| `slog.LevelDebug` | All of the above, plus one `mms: request` / `mms: request failed` line per confirmed request (client and server) with service, invoke ID and duration, and per-service protocol summaries (client) | Development |
| `slog.LevelWarn` | Protocol anomalies, authentication rejections, broadcast failures (always emitted when a logger is configured) | Production with a filtered handler |

### Logging on the client's reader, Close and Abort

The client's reader goroutine never calls the handler of `DialOptions.Logger`
(since v1.18.0; before, it did unless `DialOptions.ObservationQueue` was set),
nor do `Close`, `Abort` (their records `mms: closed`, `mms: aborted` and those of
the release) and the client's timers (since v1.19.0). `Close` and `Abort` deliver
their own record within their drain bound (`DialOptions.DrainTimeout`); a record
still queued when the bound ends is discarded and counted.
For the lines the reader logs (association ended, unexpected or malformed PDUs,
responses to unknown invoke IDs, report-queue losses) the reader decides the
level itself (`ObservationQueueOptions.LogLevel`, Info by default: set
`slog.LevelDebug` to receive its Debug lines) and queues each record; the
client's observation goroutine calls `Enabled` and `Handle`. A full queue drops records, counted in
`Client.ObservationStats().Dropped`; `ObservationStats().Anomalies` counts
the PDUs the reader could not use, with or without a queue. A value in a
queued record that has methods (an error) is formatted when the record is
delivered.

### Configuration

Every log message is prefixed `mms:` (client, server and the internal
server connection) or `iso:` (`transport/iso`). Loggers carry a `role`
attribute (`"client"` or `"server"`); per-association loggers also carry
`remote_addr` when the transport implements `RemoteAddrTransport`.

#### Client

Pass a `*slog.Logger` via `DialOptions.Logger`:

```go
logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
    Level: slog.LevelDebug,
}))

client, err := mms.NewClient(ctx, conn, mms.DialOptions{
    Logger: logger,
})
```

#### Server

Pass a `*slog.Logger` via `ServerOptions.Logger`:

```go
logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
    Level: slog.LevelDebug,
}))

srv := mms.NewServer(mms.ServerOptions{
    Logger: logger,
    MMS:    mms.ServerMMSOptions{MaxPDUSize: 65000},
})
```

#### ISO Transport Layer (independent of MMS logger)

MMS and ISO loggers are **separate**. Setting `DialOptions.Logger` or
`ServerOptions.Logger` does **not** enable ISO transport logging, and
`iso.WithLogger` does **not** enable MMS protocol logging.

| Option | Affects |
|--------|---------|
| `DialOptions.Logger` / `ServerOptions.Logger` | MMS association lifecycle, request summaries, server accept/serve |
| `iso.WithLogger` | ISO listener: TLS/COTP handshake failures and timeouts; `iso.Dial`/`iso.DialTCP`: attempts retried under `iso.WithRetry` |

Nil MMS logger → silent discard handler. Nil / omitted `iso.WithLogger` →
silent transport.

```go
ln, err := iso.Listen(":102",
    iso.WithLogger(logger),
)
```

### Log Messages

All client messages carry `role=client` (and `remote_addr` when known);
server messages carry `role=server`, and per-association ones
`remote_addr`.

#### Client — Info Level

| Message | Fields | When |
|---------|--------|------|
| `mms: connected` | `max_pdu_size`, `max_outstanding_calling`, `max_outstanding_called` | Association established |
| `mms: closed` | `abandoned_callback` (only when one was abandoned) | Graceful close (after ConcludeRequest/Response) |
| `mms: aborted` | `abandoned_callback` (only when one was abandoned) | Hard abort (no conclude handshake) |
| `mms: association ended by peer` | `error` | Peer released or aborted the association |

### Logging on the server's shared goroutines

Every record of the server, those of its associations included, is handed to the
handler of `ServerOptions.Logger` on a goroutine of the server, in order (since
v1.20.0; v1.19.0 did so for the accept loop, the join of `ListenAndServe` and
`Server.Shutdown`), so a handler that blocks holds no association, no
`MaxAssociations` slot, no accepting and no `Shutdown`. The handler's `Enabled`,
`WithAttrs` and `WithGroup` are called there too. The queue holds 256 records; a
record it cannot take, or whose `Handle` panics or calls `runtime.Goexit`, is
counted in `Server.DroppedLogRecords()`. `ServerOptions.SecurityEvents` is called on
a second such goroutine (`Server.DroppedSecurityEvents()`), each in order, after
the event (since v1.20.0), and the server's `Metrics` on a third
(`Server.DroppedMetricsEvents()`) in the same way (since v1.21.0).
`Server.Shutdown` ends the three queues within its bound (since v1.23.0): it hands
over what they hold until then, discards what is still queued, counted in these
counters, and counts a call still running in `Server.Abandoned()` and
`Server.AbandonedRunning()` until it returns. Records and events after
`Shutdown` are dropped, counted.

An `iso.Listener` hands its records (`iso.WithLogger`) and its security events
(`iso.WithSecurityEvents`) to the application on two goroutines of its own, each in
order, after the connection was closed and its handshake place given back; 256 of
each wait, and `ListenerStats.DroppedLogRecords` and `DroppedSecurityEvents` count
those dropped (`DroppedEvents` is their sum). Before v1.27.0 both shared one queue
and one goroutine. `Close` hands over what is queued within the handshake timeout,
then discards the rest, counted in the same counters, and counts a call still running
in `ListenerStats.AbandonedEvents` and `AbandonedEventsRunning` (since v1.23.0).

#### Client — Debug Level

| Message | Fields | When |
|---------|--------|------|
| `mms: request` | `service`, `invoke_id`, `duration` | Confirmed request succeeded |
| `mms: request failed` | `service`, `invoke_id`, `duration`, `error` | Confirmed request failed |
| `mms: negotiated` | `max_pdu_size`, `max_outstanding_calling`, `max_outstanding_called`, `nesting_level`, `version` | After MMS Initiate handshake |
| `mms: identify` | `invoke_id`, `service`, `vendor`, `model`, `revision` | After Identify response |
| `mms: status` | `invoke_id`, `service`, `logical`, `physical` | After Status response |
| `mms: read` | `invoke_id`, `service`, `variables`, `results` | After Read response |
| `mms: write` | `invoke_id`, `service`, `domain_id`, `item_id` | After single Write response |
| `mms: readVariables` | `invoke_id`, `service`, `variables`, `results` | After ReadVariables response |
| `mms: writeVariables` | `invoke_id`, `service`, `variables` | After WriteVariables response |
| `mms: writeObject` | `invoke_id`, `service`, `scope`, `item_id` | After WriteObject response |
| `mms: readNamedVariableList` | `invoke_id`, `service`, `list_name`, `results` | After ReadNamedVariableList response |
| `mms: writeNamedVariableList` | `invoke_id`, `service`, `list_name` | After WriteNamedVariableList response |
| `mms: getnamelist` | `invoke_id`, `service`, `names`, `more_follows` | After GetNameList response |
| `mms: getvaraccess` | `invoke_id`, `service`, `type`, `deletable` | After GetVariableAccessAttributes response |
| `mms: define named variable list` | `invoke_id`, `service`, `list_name`, `variables` | After DefineNamedVariableList response |
| `mms: get named variable list attributes` | `invoke_id`, `service`, `deletable`, `variables` | After GetNamedVariableListAttributes response |
| `mms: delete named variable list` | `invoke_id`, `service`, `matched`, `deleted` | After DeleteNamedVariableList response |
| `mms: delete all domain NVLs` | `invoke_id`, `service`, `domain`, `matched`, `deleted` | After `DeleteAllDomainNVLs` |
| `mms: delete all VMD NVLs` | `invoke_id`, `service`, `matched`, `deleted` | After `DeleteAllVMDNVLs` |
| `mms: reader loop stopped` | `error` | Reader goroutine exits (transport error) |
| `mms: reader loop decode error` | `error` | ISO stack decode failure in reader |
| `mms: reader loop PDU size error` | `error` | Received PDU exceeds the negotiated size |
| `mms: reader loop PDU error` | `error` | MMS PDU decode failure in reader |
| `mms: discarding late response during shutdown` | `invoke_id` | Response arrives after Close started |
| `mms: report queue full, report dropped` | `dropped` | A report was lost because `DialOptions.ReportQueue` was full; one line per lost report |

#### Client — Warn Level

| Message | Fields | When |
|---------|--------|------|
| `mms: ending association: abandoned request unanswered` | `invoke_id`, `timeout` | A request whose caller gave up is unanswered after `MMSOptions.AbandonedRequestTimeout` (30 s by default since v1.24.0); counted in `Client.AbandonedRequestStats` |
| `mms: transport Close not returned` | `timeout` | The association ended (the reader stopped, a write failed, or `AbandonedRequestTimeout` passed) and the `Transport`'s `Close` had not returned within `DialOptions.DrainTimeout`; counted in `CloseStats.Abandoned` and, until it returns, `Running`. `Done` and `Err` reported the end without waiting for it (since v1.25.0) |
| `mms: association failed` | `error` | `NewClient` association failed |
| `mms: server rejected conclude` | — | Server sent ConcludeError |
| `mms: reader loop unexpected PDU` | `kind` | Unhandled PDU type in reader |
| `mms: reader cannot extract invoke ID` | `error` | Malformed confirmed response |
| `mms: reader got response for unknown invoke ID` | `invoke_id` | Response with no pending request |
| `mms: reader cannot decode InformationReport` | `error` | Malformed InformationReport |
| `mms: reader cannot convert InformationReport` | `error` | InformationReport conversion failure |
| `mms: report queue full, reports lost` | `lost`, `queue_length`, `full` | The first report lost in an overflow episode of `DialOptions.ReportQueue` (since v1.18.0); `lost` is the total so far. The episode ends when a report is queued again |

#### Client — Error Level

| Message | Fields | When |
|---------|--------|------|
| `mms: callback did not return normally` | `callback`, `value`, `stack` | The `InformationReportHandler`, the `RawHook` or a `Metrics` method did not return normally; the client recovered it and goes on |

#### Server — Info Level

| Message | Fields | When |
|---------|--------|------|
| `mms: server listening` | `addr` | ListenAndServe started |
| `mms: association accepted` | `max_pdu_size`, `max_outstanding_calling` | MMS Initiate accepted |
| `mms: association established` | — | Association registered; requests are served |
| `mms: association failed` | `error` | Association not established (including `AssociationTimeout`, authentication) |
| `mms: concluded` | — | Client sent ConcludeRequest, response sent |
| `mms: released` | — | Client sent session Release, response sent |
| `mms: association ended` | `error` (absent after orderly end) | Per-connection Serve returned |
| `mms: server shut down` | `aborted` | `Server.Shutdown` finished |

#### Server — Debug Level

| Message | Fields | When |
|---------|--------|------|
| `mms: request` | `service`, `invoke_id`, `duration` | Response sent |
| `mms: request failed` | `service`, `invoke_id`, `duration`, `error` | Handler error turned into a ConfirmedErrorPDU, or response not sent |

#### Server — Warn Level

| Message | Fields | When |
|---------|--------|------|
| `mms: PDU exceeds negotiated size` | `size`, `max` | Oversized PDU received; answered with a Reject read from its invokeID alone |
| `mms: malformed PDU` | `error` | PDU decode failure |
| `mms: unexpected PDU kind` | `kind` | Unhandled PDU type |
| `mms: malformed confirmed request` | `error` | Confirmed request decode failure (Reject sent) |
| `mms: response exceeds negotiated PDU size` | `invoke_id`, `size`, `max` | Response too large; Resource error sent instead |
| `mms: malformed cancel request` | `error` | CancelRequest decode failure |
| `mms: authenticator error` | `error` | Authenticator returned an error, or did not return normally |
| `mms: limit reached` | `limit`, `max`, `remote_addr` | An association beyond `ServerOptions.MaxAssociations` was refused |
| `mms: authentication rejected` | — | Authenticator returned `Accept=false` |
| `mms: broadcast send failed` | `remote_addr`, `error` | Broadcast to a connection failed |
| `mms: temporary accept error, retrying` | `error`, `delay`, `suppressed` | Transient accept error in ListenAndServe, retried after `delay` (5 ms doubling to 1 s); at most one line per second, `suppressed` counts the errors not logged since the last line |
| `mms: ListenAndServe stopped waiting for connections inside application code` | `connections`, `timeout` | `ServerOptions.ServeJoinTimeout` passed with `Serve` goroutines still inside a callback; they are counted as abandoned |
| `mms: shutdown stopped waiting for a listener to close` | `error` | `Server.Shutdown`'s context ended while a listener's `Close` still waited (for example for a handshake callback of `transport/iso`) |
| `mms: shutdown stopped waiting for connections` | `connections`, `error` | `Server.Shutdown`'s bound ended with `Serve` calls still running; they are counted as abandoned (since v1.23.0) |
| `mms: authenticator did not return within the association timeout` | `association_timeout` | The `Authenticator` still ran at `ServerOptions.AssociationTimeout`; its `Serve` is counted as abandoned and a late accept refused (since v1.23.0) |
| `mms: authorizer did not return within AuthorizeTimeout; request refused` | `service`, `invoke_id`, `authorize_timeout` | The `Authorizer` had not returned within `ServerOptions.AuthorizeTimeout` (5 s by default); the request was refused, the call is counted in `Server.AuthorizerStats`, `Abandoned` and `AbandonedRunning` (since v1.25.0) |

#### Server — Error Level

| Message | Fields | When |
|---------|--------|------|
| `mms: callback did not return normally` | `callback`, `value`, `stack`; `service`, `invoke_id` for a request | A handler, `Variable` callback, provider method, the `Authenticator` or a `Metrics` method did not return normally; the server recovered it and goes on (a request is answered with ServiceError vmd-state vmd-operational-problem) |

#### ISO Transport — Error Level

| Message | Fields | When |
|---------|--------|------|
| `iso: handshake callback did not return normally, closing connection` | `remote_addr`, `value`, `stack` | A callback of the listener's `tls.Config` did not return normally during a handshake; that connection is closed and the listener goes on |

#### ISO Transport — Warn Level

| Message | Fields | When |
|---------|--------|------|
| `iso: tls handshake failed, closing connection` | `remote_addr`, `error` | TLS handshake failed or timed out on accept |
| `iso: cotp handshake failed, closing connection` | `remote_addr`, `error` | COTP handshake failed or timed out on accept |
| `iso: dial attempt failed, retrying` | `addr`, `attempt`, `delay`, `error` | `Dial`/`DialTCP` attempt failed under `WithRetry` |

### Log Fields

| Field | Type | Description |
|-------|------|-------------|
| `role` | string | `client` or `server` (on every MMS log line) |
| `remote_addr` | string | Peer address (per-association loggers, ISO listener) |
| `duration` | duration | Confirmed request duration (`mms: request`, `mms: request failed`) |
| `invoke_id` | int | MMS invoke ID for request/response correlation |
| `service` | string | MMS service name (`Identify`, `Status`, `Read`, `Write`, `GetNameList`, etc.) |
| `max_pdu_size` | int | Negotiated maximum PDU size in bytes |
| `max_outstanding_calling` | int | Negotiated max outstanding calling requests |
| `max_outstanding_called` | int | Negotiated max outstanding called requests |
| `nesting_level` | int | Negotiated data structure nesting depth |
| `version` | int | Negotiated MMS protocol version |
| `variables` | int | Number of variables in a multi-variable request |
| `results` | int | Number of results returned |
| `names` | int | Number of names in a GetNameList response |
| `more_follows` | bool | Whether more names follow (pagination) |
| `domain_id` | string | MMS domain identifier |
| `item_id` | string | MMS item identifier |
| `list_name` | string | Named variable list identifier |
| `scope` | int | Object scope (0=VMD, 1=domain, 2=association) |
| `vendor` | string | Server vendor name from Identify |
| `model` | string | Server model name from Identify |
| `revision` | string | Server revision from Identify |
| `logical` | int | VMD logical status |
| `physical` | int | VMD physical status |
| `type` | string | Variable type description |
| `deletable` | bool | Whether an object is deletable |
| `matched` | int | Number of matched objects in delete |
| `deleted` | int | Number of actually deleted objects |
| `error` | error/string | Error detail for warning/debug messages |
| `kind` | string/int | PDU kind for unexpected PDU warnings |
| `domain` | string | Domain name (`mms: delete all domain NVLs`) |
| `addr` | string | Listener address, or dial target (`iso: dial attempt failed, retrying`) |
| `attempt` | int | 1-based number of the failed dial attempt |
| `delay` | duration | Wait before the next dial attempt |
| `aborted` | int | Associations aborted by `Server.Shutdown` |
| `abandoned_callback` | string | The goroutine whose application code `Close` or `Abort` stopped waiting for (`reader`, `report delivery`, `observation delivery`) |
| `size` | int | Received PDU size (oversized PDU warning) |
| `max` | int | Negotiated max size (oversized PDU warning), or the value of the limit (`mms: limit reached`) |
| `limit` | string | The `ServerOptions` field of the limit reached (`MaxAssociations`) |
| `callback` | string | The application callback that did not return normally (`handler of <service>`, `Authenticator`, `FileProvider.Close`, `InformationReportHandler`, `RawHook`, `Metrics.ObserveRequest`, `Metrics.ObserveConnection`, `ReportDropObserver.ObserveReportDropped`) |
| `value` | any | What `recover` returned for the callback |
| `stack` | string | The stack of the goroutine the callback ran on |
| `dropped` | int | Reports the client's report queue has dropped so far |

## Raw Wire Hooks

For wire-level debugging, use the `RawHook` field in `DialOptions` to
inspect raw ISO upper-layer bytes on every send and receive:

```go
client, err := mms.NewClient(ctx, conn, mms.DialOptions{
    RawHook: func(direction string, data []byte) {
        fmt.Printf("[%s] %x\n", direction, data)
    },
})
```

The hook operates at the COTP user-data level (session SPDU bytes that
embed presentation, ACSE, and MMS data), not at the decoded MMS PDU level.
The `direction` parameter is `mms.RawHookSend` (`"send"`) or
`mms.RawHookRecv` (`"recv"`).

**Ownership note:** The `data` slice may be reused after the callback
returns. Copy it if you need to retain the data.

Since v1.18.0 both directions are delivered in order on the client's
observation goroutine (`DialOptions.ObservationQueue`), each with a copy of the
payload that the hook owns: a hook that blocks (writing to a file or a pipe)
holds neither the reader nor the goroutine that wrote the PDU. The PDUs of the
orderly release that `Close` makes are delivered too, before the
ConnectionClosed observation, which waits for them at most 1 s (since v1.27.0). A full queue drops payloads, counted in
`Client.ObservationStats().Dropped`: a capture tool compares that count before
and after what it captured. Because delivery is asynchronous, the hook may see a
request's PDUs after the request returned; call `Client.FlushObservations` to
wait for them. The association request and its answer are reported on the
goroutine of `Dial` or `NewClient`, before the queue exists. Before v1.18.0 the
hook ran synchronously by default (a receive on the reader, a send on the
goroutine that wrote it).

`RawHook` is only available on the client side (`DialOptions`). The server
does not currently expose a raw hook.

## Redaction

No authentication-sensitive data is included in log messages. Password
values from ACSE authentication are handled in the internal ACSE layer
and are never passed to the logger. The `Authenticator` callback's
`AuthContext` (which may contain the password) is not logged by the
library — only the accept/reject outcome appears in logs.

## Best Practices

1. **Leave logging disabled in production** unless actively debugging —
   the discard handler has zero allocation overhead.
2. Use `Metrics` rather than logs for request rates, latencies and error
   counts in production.
3. Use `slog.LevelInfo` for basic lifecycle monitoring (connect/close/abort).
4. Use `slog.LevelDebug` during development to see per-request invoke IDs,
   durations and service details.
5. Use `RawHook` for wire-level protocol analysis and packet capture replay.
6. **Avoid blocking in `RawHook` callbacks or `Metrics` methods** — the
   client's ones run on its observation goroutine, so one that blocks
   delays the other observations and, once the queue is full, drops them
   (counted); `Metrics.ObserveRequest` runs on the request's goroutine. No
   lock of the client is held while they run, and `Close` and `Abort` wait
   for them only within their context and `DrainTimeout`.
7. Set `iso.WithLogger` separately from the MMS logger if you need
   visibility into TLS/COTP handshake failures on the server accept path
   or retried dial attempts (MMS logger does not inherit into ISO).
