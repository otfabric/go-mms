# Error Taxonomy

go-mms uses Go's standard error model with sentinel values and typed errors.
Use `errors.Is` for category checks and `errors.As` to extract structured
detail. **Never compare error strings**: messages are for humans and may
change between releases (v1.2.0 added the ISO 9506-2 code name to
`ServiceError.Error()`, for example).

## Classification

Errors are classified by attaching sentinel *kinds* without changing the
message. An internal wrapper exposes them through `Unwrap() []error`, so a
single error can match several sentinels and still match everything in its
original chain (transport errors, `context` errors, typed errors):

| Situation | Matches |
|-----------|---------|
| `NewClient` / `iso.Dial` association failure of any kind | `ErrAssociationFailed` (plus the cause, e.g. `ErrConnectionRejected`, `ErrDecodeFailed`, `*ProtocolError`, `context.DeadlineExceeded`) |
| Peer refused the association (Session REFUSE, CPR, AARE rejected, or an Initiate-ErrorPDU) | `*RejectionError`, `ErrConnectionRejected`, `ErrAssociationFailed`; also `ErrAuthenticationFailed` for ACSE diagnostics 11–14 and `*ServiceError` for the Initiate-ErrorPDU |
| Initiate response outside the proposal (version not 1..proposed, max-services-outstanding not 1..proposed, nesting above the proposal) | `ErrNegotiationFailed`, `ErrAssociationFailed`, `*ProtocolError` (phase `mms`) |
| Session or presentation selector longer than 16 octets | `ErrInvalidArgument`, `ErrAssociationFailed` (nothing is sent) |
| Request larger than the server's localDetailCalled | `ErrInvalidArgument` (nothing is sent) |
| Request Data or AlternateAccess nested deeper than the negotiated dataStructureNestingLevel | `ErrInvalidArgument` (nothing is sent) |
| Response Data or TypeSpecification nested deeper than the negotiated level | `ErrDecodeFailed`; the client sends Reject confirmed-responsePDU max-recursion-exceeded (5) and the association continues |
| Request at the negotiated max-services-outstanding-calling with `MMSOptions.FailFastOutstanding` | `ErrMaxOutstanding` (nothing is sent); without it the request waits and its context error is returned if it ends first |
| Conclude-ErrorPDU during `Close` | `*ServiceError` (class `conclude`), `ErrServiceRejected`; the association is aborted |
| Request after `Close`/`Abort`, or after the association ended | `ErrClosed` |
| Pending request failed because the connection was lost | `ErrClosed` (plus the transport error) |
| Connection ended by an undecodable PDU | `ErrClosed` and `ErrDecodeFailed` |
| Connection ended by a PDU larger than the negotiated maximum | `ErrClosed` and `ErrInvalidPDU` |
| Connection of `transport/iso` ended by a TSDU longer than its bound (see LIMITS.md) | `ErrClosed` and `cotp.ErrTSDUTooLarge` (go-cotp), on the client (`Client.Err`, pending requests) and from `Server.Serve` |
| Request write failed | `ErrClosed` (the transport is closed; other pending requests fail too) |
| Request deadline (context or `DialOptions.RequestTimeout`) | `ErrInvokeTimeout` and `context.DeadlineExceeded` |
| Request context cancelled | `context.Canceled` |
| Invalid caller argument or option | `ErrInvalidArgument` (nothing is sent) |
| Service not in `DialOptions.AllowedServices` | `ErrServiceNotAllowed` (nothing is sent) |
| Malformed response to a request | `ErrDecodeFailed` |
| ConfirmedErrorPDU | `*ServiceError`, `ErrServiceRejected` |
| RejectPDU | `*RejectError`, `*ProtocolError` (phase `mms`), `ErrProtocol` |
| Conclude-ErrorPDU in answer to `Close` | `*ServiceError` (class Conclude), `ErrServiceRejected`; the association is still released |
| `Server.Serve` association failure | `ErrAssociationFailed` (or `*AuthenticationError`) |
| `Server.Serve` association refused beyond `ServerOptions.MaxAssociations` | `ErrLimitReached`, `ErrAssociationFailed`; the client gets a `*RejectionError` with `Transient` set and `InitiateError` resource capability-unavailable |
| Server handler, callback or provider that does not return normally | `ErrCallbackFailed` in the server's `Metrics` request event; the client gets a `*ServiceError` of class vmd-state, code vmd-operational-problem (2) |
| `Server.Serve` when the `Authenticator` does not return normally | `*AuthenticationError`, `ErrAuthenticationFailed`, `ErrCallbackFailed` |
| A request the `Authorizer` refused | the client gets a `*ServiceError` access object-access-denied (3), or the `*ServiceError` or per-variable `*DataAccessError` the Authorizer returned; `SecurityDecision` carries the Authorizer's error |
| A request the `Authorizer` had not decided within `ServerOptions.AuthorizeTimeout`, or that was refused without a call because an abandoned call of its association still ran | the client gets a `*ServiceError` access object-access-denied (3); `SecurityDecision.Err` matches `ErrDecisionTimedOut` (since v1.25.0) |
| A decision that allowed after the event that ended it (`Authorizer` after `Shutdown`, `Abort` or the end of Serve's context; `Authenticator` after `AssociationTimeout` or `Shutdown`) | `ErrDecisionEnded`; the request or association is refused |
| A client write whose `Transport.Send` had not returned at `DialOptions.SendTimeout` or the request's deadline | `ErrOutcomeUnknown` with `ErrClosed` and `context.DeadlineExceeded`; the association ends |
| An application callback that called `runtime.Goexit` | `ErrCallbackExited` and `ErrCallbackFailed` (with `ErrClosed` for the association it ended) in the `Metrics` connection event, `SecurityCallbackExited` and `Client.Err()` |
| `Server.Serve` association ended abnormally | `ErrClosed` |
| `Serve` / `ListenAndServe` after `Server.Shutdown` | `ErrServerClosed` |

`Client.Err()` returns the reason the association ended; it always matches
`ErrClosed`.

## Sentinel Errors

| Sentinel | When returned | Check with |
|----------|---------------|------------|
| `ErrClosed` | Any client method after `Close`/`Abort`, after the peer concluded, released or aborted the association, or after the connection was lost or failed to decode; pending requests fail with it. `Server.Serve` when an established association ends abnormally | `errors.Is(err, mms.ErrClosed)` |
| `ErrInvokeTimeout` | A confirmed request's deadline expired (also matches `context.DeadlineExceeded`) | `errors.Is(err, mms.ErrInvokeTimeout)` |
| `ErrConnectionRejected` | `NewClient`/`Dial` when the peer refuses the association (Session REFUSE, presentation CPR, AARE rejected, Initiate-ErrorPDU); also unwrapped from `*RejectionError` | `errors.Is(err, mms.ErrConnectionRejected)` |
| `ErrAssociationFailed` | `NewClient`/`Dial` when the association fails for any reason; `Server.Serve` when receiving or accepting the association fails (including `ServerOptions.AssociationTimeout`) | `errors.Is(err, mms.ErrAssociationFailed)` |
| `ErrNegotiationFailed` | `NewClient`/`Dial` when the Initiate response negotiates outside the proposal (ISO 9506-2 §8.2) | `errors.Is(err, mms.ErrNegotiationFailed)` |
| `ErrInvalidPDU` | A received PDU exceeds the negotiated maximum PDU size (the client then closes the association) | `errors.Is(err, mms.ErrInvalidPDU)` |
| `ErrDecodeFailed` | PDU decoding failed; also unwrapped from `*DecodeError` | `errors.Is(err, mms.ErrDecodeFailed)` |
| `ErrUnsupported` | Requested feature or operation is not supported | `errors.Is(err, mms.ErrUnsupported)` |
| `ErrServiceRejected` | Peer returned a ConfirmedErrorPDU; also unwrapped from `*ServiceError` | `errors.Is(err, mms.ErrServiceRejected)` |
| `ErrDataAccess` | Per-variable access error in Read/Write; also unwrapped from `*DataAccessError` | `errors.Is(err, mms.ErrDataAccess)` |
| `ErrProtocol` | Protocol-level error; also unwrapped from `*ProtocolError` and `*RejectError` | `errors.Is(err, mms.ErrProtocol)` |
| `ErrServerConnClosed` | `ServerConn` methods after the connection is closed | `errors.Is(err, mms.ErrServerConnClosed)` |
| `ErrMaxOutstanding` | A confirmed request while the negotiated max-services-outstanding-calling requests are outstanding, with `MMSOptions.FailFastOutstanding`; nothing is sent | `errors.Is(err, mms.ErrMaxOutstanding)` |
| `ErrAuthenticationFailed` | Server-side `Serve` when the authenticator rejects the client; also unwrapped from `*AuthenticationError`. Client-side from a `*RejectionError` whose AARE diagnostic is an authentication one (11–14) | `errors.Is(err, mms.ErrAuthenticationFailed)` |
| `ErrFileAccessDenied` | `FileProvider`/`JournalProvider` implementations signal permission errors; server maps it to MMS error class "file", code "file-access-denied" | `errors.Is(err, mms.ErrFileAccessDenied)` |
| `ErrServerClosed` | `Server.Serve` and `Server.ListenAndServe` after `Server.Shutdown` | `errors.Is(err, mms.ErrServerClosed)` |
| `ErrInvalidArgument` | A caller-supplied argument or option is invalid (empty names, nil values, mismatched slices, values that cannot be encoded, bad selectors); the request is not sent | `errors.Is(err, mms.ErrInvalidArgument)` |
| `ErrServiceNotAllowed` | A client request for a confirmed service that `DialOptions.AllowedServices` does not list; the request is not sent and the association stays usable | `errors.Is(err, mms.ErrServiceNotAllowed)` |
| `ErrLimitReached` | `Server.Serve` for an association beyond `ServerOptions.MaxAssociations` | `errors.Is(err, mms.ErrLimitReached)` |
| `ErrCallbackFailed` | An application callback did not return normally and the library recovered it: in the server's `Metrics` request event for a handler, callback or provider, and in the error of `Server.Serve` for the `Authenticator`. The value and the stack are logged at Error level (`mms: callback did not return normally`) | `errors.Is(err, mms.ErrCallbackFailed)` |
| `ErrCallbackExited` | An application callback called `runtime.Goexit`, which the library cannot recover: the server ends the association of a callback on Serve's goroutine and closes its transport; the client ends the association of a callback on its reader or writer, and a report handler on the delivery goroutine loses the report in hand. Always together with `ErrCallbackFailed`. Since v1.13.0 | `errors.Is(err, mms.ErrCallbackExited)` |
| `ErrOutcomeUnknown` | A client write whose `Transport.Send` had not returned at its bound (`DialOptions.SendTimeout`, or the earlier deadline of the request, `Close` or `Abort`): the PDU may have reached the peer, so whether the request was carried out is unknown. The Send is abandoned and counted in `Client.CloseStats`, the association ends. Always together with `ErrClosed`. Since v1.20.0 | `errors.Is(err, mms.ErrOutcomeUnknown)` |
| `ErrDecisionTimedOut` | The reason of a request refused without the `Authorizer`'s decision: it had not returned within `ServerOptions.AuthorizeTimeout`, or it was not called while an abandoned call of the same association still ran (since v1.25.0) | `errors.Is(ev.Err, mms.ErrDecisionTimedOut)` on a `SecurityDecision` event |
| `ErrDecisionEnded` | A decision point allowed after the event that ends it: an `Authorizer` after `Server.Shutdown` started, after `ServerConn.Abort` or after Serve's context ended; an `Authenticator` after `AssociationTimeout` or `Shutdown`. The decision refuses. `iso.ErrDecisionEnded` is the listener's for a connection authorizer. Since v1.13.0 | `errors.Is(err, mms.ErrDecisionEnded)` |
| `ErrNotMMS` | `DecodeTSDU` was given a unit that is not a session SPDU (passive decoding of a capture) | `errors.Is(err, mms.ErrNotMMS)` |

Timeouts and cancellation also match the standard `context.DeadlineExceeded`
and `context.Canceled`.

### Phases

`ProtocolError.Phase` is one of the constants `PhaseSession`
(`"session"`), `PhasePresentation` (`"presentation"`), `PhaseACSE`
(`"acse"`) or `PhaseMMS` (`"mms"`).

## Typed Errors

### `*ServiceError`

Returned when the remote peer sends a ConfirmedErrorPDU in response to a
confirmed service request (Read, Write, GetNameList, etc.).

| Field | Type | Description |
|-------|------|-------------|
| `Class` | `ErrorClass` | MMS error class (VMDState, ApplicationReference, Definition, Resource, Service, Access, File, etc.) |
| `Code` | `int` | Error code within the class |
| `InvokeID` | `InvokeID` | Correlation ID of the failed request |
| `AdditionalCode` | `*int` | Optional additionalCode [1] (ISO 9506-2 clause 7.4.1); nil when absent |
| `AdditionalDescription` | `string` | Optional additionalDescription [2]; `""` when absent |
| `ServiceSpecific` | `*ServiceSpecificInfo` | Optional serviceSpecificInfo [3] (`Kind` is the alternative's tag, `Raw` its contents, `Value` for the single-INTEGER alternatives such as DeleteNamedVariableList numberDeleted); nil when absent |
| `ModifierPosition` | `*uint32` | Optional modifierPosition of the Confirmed-ErrorPDU; nil when absent |

The client accepts every errorClass alternative 0..12 and reports a
missing or malformed errorClass as `ErrDecodeFailed` instead of inventing a
value.

- **Unwraps to:** `ErrServiceRejected`
- **Check with:** `errors.As(err, &se)` and/or `errors.Is(err, mms.ErrServiceRejected)`
- **`CodeName()`** returns the ISO 9506-2 name of `Code` within `Class`
  (e.g. `"object-non-existent"` for class Access, code 2), or `""` when the
  code is not defined for the class and for class Others. `Error()` includes
  it, e.g. `mms: service error: class=Access code=2 (object-non-existent) invokeID=7`.
  Switch on `Class` and `Code`, not on the message.

**Server side.** An Identify or Status handler (`HandleIdentify`,
`HandleStatus`) that returns a `*ServiceError` (possibly wrapped) has its
`Class` and `Code` sent in the ConfirmedErrorPDU; other handler errors are
sent as class Access, code 1. `FileProvider` and `JournalProvider` errors
are mapped by kind (`fs.ErrNotExist`, `fs.ErrPermission`,
`ErrFileAccessDenied`, other). The additional fields above are sent when
set. A response that does not fit the negotiated PDU size is answered with
class Service, code pdu-size (3) (IEC 61850-8-1 Table 17).

Requests the server cannot serve get a RejectPDU, not a ServiceError (ISO
9506-2 clause 8.6, IEC 61850-8-1 clause 8.1.3.4):

| Request | RejectPDU |
|---------|-----------|
| Service not implemented, or not configured (no handler or provider) | confirmed-requestPDU unrecognized-service (1) |
| Malformed service body (Status included) | confirmed-requestPDU invalid-argument (4) |
| Invoke ID outside 0..2^31−1, or not a universal INTEGER | confirmed-requestPDU invalid-invokeID (3) |
| Larger than the negotiated PDU size | confirmed-requestPDU value-out-of-range (9) |
| Data nested deeper than the negotiated nesting level | confirmed-requestPDU max-recursion-exceeded (8) |
| Write whose listOfData count differs from the variables | confirmed-requestPDU invalid-argument (4) |
| Malformed Cancel-RequestPDU | cancel-requestPDU invalid-invokeID (1) |
| Unknown PDU type / undecodable PDU | pdu-error unknown-pdu-type (0) / invalid-pdu (1) |

A GetNameList that conflicts with IEC 61850-8-1 Table 15 (domain names in
a non-VMD scope, journals in association scope) is answered with class
Service, code object-constraint-conflict.

### `*DecodeError`

Returned when a received PDU cannot be decoded (malformed BER/ASN.1).

| Field | Type | Description |
|-------|------|-------------|
| `Offset` | `int` | Byte offset in the PDU where the error was detected |
| `Tag` | `byte` | The BER tag at the error location |
| `Message` | `string` | Human-readable description |

- **Unwraps to:** `ErrDecodeFailed`
- **Check with:** `errors.As(err, &de)` and/or `errors.Is(err, mms.ErrDecodeFailed)`

### `*DataAccessError`

Returned by single-variable convenience methods (`Read`, `Write`,
`ReadObject`, `WriteObject`, `ReadComponent`, `WriteComponent`,
`ReadByIndex`, `ReadArrayElement`, `WriteArrayElement`,
`ReadArrayRange`) when the server reports a per-variable access error
within an otherwise successful response.

| Field | Type | Description |
|-------|------|-------------|
| `Code` | `DataAccessErrorCode` | One of the `DataAccessError*` constants (see below) |

- **Unwraps to:** `ErrDataAccess`
- **Check with:** `errors.As(err, &dae)` and/or `errors.Is(err, mms.ErrDataAccess)`

**Server side.** A `Variable.Read` or `Variable.Write` callback that
returns a `*DataAccessError` (possibly wrapped) with a valid code (0–11) has
that code sent in the access result. Any other callback error is sent as
`DataAccessErrorTemporarilyUnavailable`.

#### `DataAccessErrorCode` values

| Constant | Value | Meaning |
|----------|-------|---------|
| `DataAccessErrorNone` | -1 | No error (Go-only sentinel; never sent on the wire) |
| `DataAccessErrorObjectInvalidated` | 0 | Object has been invalidated |
| `DataAccessErrorHardwareFault` | 1 | Hardware fault |
| `DataAccessErrorTemporarilyUnavailable` | 2 | Temporarily unavailable |
| `DataAccessErrorObjectAccessDenied` | 3 | Access denied |
| `DataAccessErrorObjectUndefined` | 4 | Object does not exist |
| `DataAccessErrorInvalidAddress` | 5 | Invalid address |
| `DataAccessErrorTypeUnsupported` | 6 | Type unsupported |
| `DataAccessErrorTypeInconsistent` | 7 | Type inconsistent |
| `DataAccessErrorObjectAttributeInconsistent` | 8 | Object attribute inconsistent |
| `DataAccessErrorObjectAccessUnsupported` | 9 | Object access unsupported |
| `DataAccessErrorObjectNonExistent` | 10 | Object non-existent |
| `DataAccessErrorObjectValueInvalid` | 11 | Object value invalid |

Values 0–11 match the ISO 9506-2 `DataAccessError` wire encoding. The
go-mms server answers a Read or Write of an unknown domain or variable with
`ObjectNonExistent`, as libiec61850 does, and an alternate access that does
not match the variable's type with `ObjectUndefined`. The
deprecated aliases `DataAccessErrorTemporarilyUnavail`,
`DataAccessErrorObjectAccessUnsup`, `DataAccessErrorTypeMismatch`
(= `TypeUnsupported`) and `DataAccessErrorObjectExists`
(= `ObjectAttributeInconsistent`) remain for compatibility.

### `*ProtocolError`

Returned when a wire-level protocol violation is detected at any layer
of the ISO stack.

| Field | Type | Description |
|-------|------|-------------|
| `Phase` | `string` | ISO stack layer: `PhaseSession`, `PhasePresentation`, `PhaseACSE` or `PhaseMMS` |
| `Message` | `string` | Human-readable description |

- **Unwraps to:** `ErrProtocol`
- **Check with:** `errors.As(err, &pe)` and/or `errors.Is(err, mms.ErrProtocol)`

Common `*ProtocolError` situations:
- Unexpected PDU type in a confirmed response
- Invoke ID mismatch between request and response
- Peer sent a Reject PDU (returned as `*RejectError`, which unwraps to a `*ProtocolError`)
- Missing MMS Initiate Response in accepted association
- Pagination stall in `GetNameListAll`
- Connection closed before conclude response

### `*RejectError`

Returned when the peer answers a confirmed request with an MMS RejectPDU.

| Field | Type | Description |
|-------|------|-------------|
| `Type` | `RejectType` | Which PDU kind was rejected (the rejectReason CHOICE alternative) |
| `Reason` | `int` | Reject code within `Type` (e.g. 1 = unrecognized-service for `RejectConfirmedRequest`) |
| `InvokeID` | `InvokeID` | Invoke ID echoed by the peer, valid when `HasInvokeID` |
| `HasInvokeID` | `bool` | Whether the RejectPDU carried an invoke ID |

- **Unwraps to:** `*ProtocolError` with `Phase == PhaseMMS`, and through it
  `ErrProtocol`. Code written for earlier releases that checked
  `errors.Is(err, mms.ErrProtocol)` or `errors.As(err, &pe)` keeps working.
- **Check with:** `errors.As(err, &re)`

`RejectType` values (`String()` returns the ISO 9506-2 name):

| Constant | Value | Name |
|----------|------:|------|
| `RejectConfirmedRequest` | 1 | `confirmed-requestPDU` |
| `RejectConfirmedResponse` | 2 | `confirmed-responsePDU` |
| `RejectConfirmedError` | 3 | `confirmed-errorPDU` |
| `RejectUnconfirmed` | 4 | `unconfirmedPDU` |
| `RejectPDUError` | 5 | `pdu-error` |
| `RejectCancelRequest` | 6 | `cancel-requestPDU` |
| `RejectCancelResponse` | 7 | `cancel-responsePDU` |
| `RejectCancelError` | 8 | `cancel-errorPDU` |
| `RejectConcludeRequest` | 9 | `conclude-requestPDU` |
| `RejectConcludeResponse` | 10 | `conclude-responsePDU` |
| `RejectConcludeError` | 11 | `conclude-errorPDU` |

### `*AuthenticationError`

Returned server-side by `Server.Serve` when the configured authenticator
rejects the client during association establishment.

| Field | Type | Description |
|-------|------|-------------|
| `Reason` | `string` | Human-readable rejection reason |

- **Unwraps to:** `ErrAuthenticationFailed`
- **Check with:** `errors.As(err, &ae)` and/or `errors.Is(err, mms.ErrAuthenticationFailed)`

### `*RejectionError`

Returned by `NewClient`/`Dial` when the server refuses the association: a
Session REFUSE (ISO 8327-1) with its presentation CPR (ISO 8823-1), an ACSE
AARE with result rejected (ISO 8650-1), or an accepting AARE that carries an
Initiate-ErrorPDU (ISO 9506-2 §8.2). Fields the refusal did not carry are -1.

| Field | Type | Description |
|-------|------|-------------|
| `SessionReason` | `int` | REFUSE reason code: 0 no reason, 1 user congestion, 2 rejection by the user (carries the CPR), 129–134 session provider |
| `ProviderReason` | `int` | CPR provider-reason: 0 reason-not-specified, 1 temporary-congestion, 2 local-limit-exceeded, … |
| `ACSEResult` | `int` | AARE result: 1 rejected-permanent, 2 rejected-transient (0 when an accepting AARE carried an Initiate-ErrorPDU) |
| `DiagnosticSource` | `int` | 1 acse-service-user, 2 acse-service-provider |
| `Diagnostic` | `int` | result-source-diagnostic: user 1 no-reason-given, 2 application-context-name-not-supported, 11 authentication-mechanism-name-not-recognized, 13 authentication-failure, 14 authentication-required, …; provider 1 no-reason-given, 2 no-common-acse-version |
| `InitiateError` | `*ServiceError` | Decoded Initiate-ErrorPDU (e.g. access / object-access-denied, initiate / version-incompatible), nil when absent |
| `Transient` | `bool` | Temporary refusal (session congestion, presentation temporary-congestion, ACSE rejected-transient) |

- **Unwraps to:** `ErrConnectionRejected`; `ErrAuthenticationFailed` for diagnostics 11–14; `InitiateError`
- **Retry:** `IsRetryable` returns `Transient`
- **Check with:** `errors.As(err, &re)`

The go-mms server refuses with REFUSE + CPR + AARE: authentication failures
carry diagnostic 13 (14 without credentials, 11 for an unknown mechanism) and
an Initiate-ErrorPDU access / object-access-denied; Initiate parameters it
cannot accept carry an Initiate-ErrorPDU of class initiate (IEC 61850-8-1
Table 13). Peers that close the transport instead (libiec61850 on an
authentication failure) produce a plain association failure.

## `ErrorClass` values

The `ErrorClass` type categorizes MMS service errors from
ConfirmedErrorPDU responses (the `Class` field of `*ServiceError`).

| Constant | Value | Meaning |
|----------|-------|---------|
| `ErrorClassVMDState` | 0 | VMD state error |
| `ErrorClassAppReference` | 1 | Application reference error |
| `ErrorClassDefinition` | 2 | Definition error |
| `ErrorClassResource` | 3 | Resource error |
| `ErrorClassService` | 4 | Service error |
| `ErrorClassServicePreempt` | 5 | Service preempted |
| `ErrorClassTimeResolution` | 6 | Time resolution error |
| `ErrorClassAccess` | 7 | Access error |
| `ErrorClassInitiate` | 8 | Initiate error |
| `ErrorClassConclude` | 9 | Conclude error |
| `ErrorClassCancel` | 10 | Cancel error |
| `ErrorClassFile` | 11 | File error |
| `ErrorClassOthers` | 12 | Other error |

## Error Wrapping Model

Every typed error implements `Unwrap()` returning its sentinel:

```
*ServiceError        → ErrServiceRejected
*DecodeError         → ErrDecodeFailed
*DataAccessError     → ErrDataAccess
*ProtocolError       → ErrProtocol
*RejectError         → *ProtocolError (phase mms) → ErrProtocol
*AuthenticationError → ErrAuthenticationFailed
```

This means `errors.Is` works transitively — checking for the sentinel
matches both the bare sentinel and the typed error that wraps it.

Transport and context errors are wrapped with `fmt.Errorf("mms: ...: %w", err)`,
preserving the original error for `errors.Is` checks (e.g.,
`context.DeadlineExceeded`, `context.Canceled`, `io.EOF`). Sentinel kinds
(see [Classification](#classification)) are added on top without changing
the message.

## Usage Examples

### Checking for a closed connection

```go
_, err := client.Identify(ctx)
if errors.Is(err, mms.ErrClosed) {
    log.Println("client was already closed")
}
```

### Checking for a remote service error

```go
_, err := client.Read(ctx, mms.ReadRequest{DomainID: "D", ItemID: "V"})
var se *mms.ServiceError
if errors.As(err, &se) {
    fmt.Printf("service error: class=%s code=%d (%s) invokeID=%d\n",
        se.Class, se.Code, se.CodeName(), se.InvokeID)
    if se.Class == mms.ErrorClassAccess && se.Code == 2 { // object-non-existent
        // ...
    }
}
```

### Checking for a per-variable data access error

```go
_, err := client.Read(ctx, mms.ReadRequest{DomainID: "D", ItemID: "V"})
var dae *mms.DataAccessError
if errors.As(err, &dae) {
    fmt.Printf("data access error: %s\n", dae.Code)
    switch dae.Code {
    case mms.DataAccessErrorObjectNonExistent, mms.DataAccessErrorObjectUndefined:
        // variable does not exist on the server (servers use either code)
    }
}
```

### Checking for timeout / cancellation

```go
ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()

_, err := client.Read(ctx, mms.ReadRequest{DomainID: "D", ItemID: "V"})
if errors.Is(err, mms.ErrInvokeTimeout) { // also matches context.DeadlineExceeded
    log.Println("request timed out")
}
if errors.Is(err, context.Canceled) {
    log.Println("request was cancelled")
}
```

### Checking for a protocol error

```go
_, err := client.Identify(ctx)
var pe *mms.ProtocolError
if errors.As(err, &pe) {
    fmt.Printf("protocol error at %s layer: %s\n", pe.Phase, pe.Message)
}
```

### Checking for a Reject PDU

```go
_, err := client.Identify(ctx)
var re *mms.RejectError
if errors.As(err, &re) {
    fmt.Printf("rejected: %s reason=%d\n", re.Type, re.Reason)
}
```

### Checking for an invalid argument

```go
_, err := client.Read(ctx, mms.ReadRequest{DomainID: "", ItemID: "V"})
if errors.Is(err, mms.ErrInvalidArgument) {
    // caller bug; nothing was sent and the association is unaffected
}
```

### Detecting a lost association

```go
<-client.Done()
err := client.Err() // matches mms.ErrClosed; wraps the cause
```

### Checking for association rejection during connect

```go
client, err := mms.NewClient(ctx, transport, opts)
if re, ok := errors.AsType[*mms.RejectionError](err); ok {
    log.Println("server refused the association:", re, "retry:", re.Transient)
    if errors.Is(err, mms.ErrAuthenticationFailed) {
        log.Println("check the credentials")
    }
} else if errors.Is(err, mms.ErrAssociationFailed) {
    log.Println("association failed:", err)
}
```

### Handling per-variable errors in multi-variable reads

```go
results, err := client.ReadMultiple(ctx, []mms.ObjectName{
    {Scope: mms.ObjectScopeDomain, Domain: "D", ItemID: "var1"},
    {Scope: mms.ObjectScopeDomain, Domain: "D", ItemID: "var2"},
    {Scope: mms.ObjectScopeDomain, Domain: "D", ItemID: "var3"},
})
if err != nil {
    // Transport, protocol, or service-level failure — no results at all.
    log.Fatal(err)
}

// ReadMultiple does NOT return a *DataAccessError as err.
// Instead, each AccessResult has its own ErrorCode field.
for i, r := range results {
    if r.ErrorCode != 0 {
        fmt.Printf("variable [%d]: access error %s\n", i, r.ErrorCode)
        continue
    }
    fmt.Printf("variable [%d]: %v\n", i, r.Value)
}
```

### Handling per-variable errors in multi-variable writes

```go
results, err := client.WriteVariables(ctx,
    []mms.VariableSpec{
        {Name: mms.ObjectName{Scope: mms.ObjectScopeDomain, Domain: "D", ItemID: "v1"}},
        {Name: mms.ObjectName{Scope: mms.ObjectScopeDomain, Domain: "D", ItemID: "v2"}},
    },
    []*mms.Value{mms.NewInteger(42), mms.NewFloat(3.14)},
)
if err != nil {
    log.Fatal(err)
}

for _, r := range results {
    if !r.Success {
        fmt.Printf("write [%d] failed: %s\n", r.Index, r.ErrorCode)
    }
}
```

### Server-side authentication error handling

```go
err := server.Serve(ctx, conn)
var authErr *mms.AuthenticationError
if errors.As(err, &authErr) {
    log.Printf("client authentication failed: %s", authErr.Reason)
}
```

### Server shutdown

```go
go func() { _ = srv.Shutdown(shutdownCtx) }()
if err := srv.ListenAndServe(ctx, ln); !errors.Is(err, mms.ErrServerClosed) {
    log.Fatal(err)
}
```

### Server-side service error from a handler

```go
srv.HandleIdentify(func(ctx context.Context, _ mms.IdentifyRequest) (*mms.ServerIdentity, error) {
    // Sent on the wire as class Access, code 3 (object-access-denied).
    return nil, &mms.ServiceError{Class: mms.ErrorClassAccess, Code: 3}
})
```

### Server-side file access denied

```go
// In a FileProvider implementation:
func (p *myProvider) Open(ctx context.Context, name string, opts mms.FileOpenOptions) (mms.FileHandle, uint32, error) {
    if !p.hasPermission(name) {
        return nil, 0, mms.ErrFileAccessDenied
    }
    // ...
}
```

## Decision Tree

```
err from client method
├── errors.Is(err, mms.ErrInvalidArgument)
│   └── Caller bug — nothing was sent; fix the arguments
├── errors.Is(err, mms.ErrClosed)
│   └── Association ended — client.Err() has the cause; reconnect (mms.Retry) or exit
├── errors.Is(err, mms.ErrInvokeTimeout)  (also context.DeadlineExceeded)
│   └── Request timed out — retry or widen deadline; the association stays up
├── errors.Is(err, context.Canceled)
│   └── Caller cancelled — usually intentional
├── errors.Is(err, mms.ErrServiceRejected)
│   └── errors.As(err, &se) → inspect se.Class, se.Code
├── errors.Is(err, mms.ErrDataAccess)
│   └── errors.As(err, &dae) → inspect dae.Code
├── errors.Is(err, mms.ErrProtocol)
│   ├── errors.As(err, &re) → RejectPDU: inspect re.Type, re.Reason
│   └── errors.As(err, &pe) → inspect pe.Phase, pe.Message
├── errors.Is(err, mms.ErrDecodeFailed)
│   └── errors.As(err, &de) → inspect de.Offset, de.Tag
├── errors.Is(err, mms.ErrConnectionRejected)
│   └── Peer rejected association — check credentials / config
├── errors.Is(err, mms.ErrAssociationFailed)
│   └── Association could not be established — mms.IsRetryable(err) says whether to retry
└── other
    └── Transport-level or unexpected error — inspect err.Error()
```
