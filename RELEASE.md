# go-mms Releases

## v1.28.2

**Date:** 2026-12-26
**Previous release:** v1.28.1

### Fixed

- `Close` and `Abort` whose bound ends while another callback blocks wait, as documented, up to 100 ms for the `ConnectionClosed` observation they start then. When that callback began quickly enough, it was taken for one that already ran at the bound: `Close` returned just before the observation was delivered, and counted it in `CloseStats.Abandoned`. The observation itself was not lost. `TestClose_BlockedRawHookDeliversConnectionClosed` failed in about 0.7 % of its runs under the race detector.

### Documentation

- [PROTOCOL.md](PROTOCOL.md) introduces MMS to readers who do not know it.
- The engineering policy pin is 1.12.

---

## v1.28.1

**Date:** 2026-12-22
**Previous release:** v1.28.0

A client whose context ends during the association always gets an error that matches the context's. A patch: no exported identifier or option changes.

### Fixed

- `iso.Dial` and `NewClient` could return an error that did not match `context.Canceled` or `context.DeadlineExceeded` ("use of closed network connection") when their context ended while they waited for the association response: the transport is closed then, and its `Receive` could report only that. Since v1.27.0. With a context cancelled with a cause, the error now matches both the cause and `ctx.Err()`. `TestNewClient_ContextErrorKept`.

---

## v1.28.0

**Date:** 2026-12-22
**Previous release:** v1.27.0

An `Authorizer` or custom `Transport` call that the server stopped waiting for is charged to the source of its association, so what one source leaves behind stays within its share of `MaxAssociations`. No exported identifier is added, removed or changed. Minor: see Breaking. No option restores the behaviour before.

### Breaking

- **An abandoned call keeps the place of its association, and of its source's share.** Before: a call of the `Authorizer` that had not returned at `AuthorizeTimeout`, or of a custom `Transport` past its bound, held a place of `MaxAssociations` beside its association's, charged to no source, and the source's share was free again when the association ended. One source whose requests are decided slowly could therefore take every place. Now: an association holds one place, of `MaxAssociations` and of `MaxAssociationsPerSource`, until it has ended and every such call for it has returned. Who notices: a source that associates again while calls of its ended associations run is refused (`MaxAssociationsPerSource`) once they and its associations are its share; other sources, and associations that stay open beside such a call, find more places. Migration: make the `Authorizer` return within `AuthorizeTimeout`; watch `AuthorizerStats.Running`.
- **A connection is closed unread when its source's share is held by connections with a `Receive` or `Send` that did not return** (`ErrLimitReached`). Before: only when such calls held every place of `MaxAssociations`. Who notices: servers on a custom `Transport` that blocks. Migration: make the calls return.
- **An association keeps its place while `FileProvider.Close` closes the files it left open.** Before: its place and its source's share were given back first, so one source that opened a file, disconnected and repeated could, with a slow `Close`, hold every connection `ListenAndServe` keeps open. Now: they are given back when the handles are closed, and the end of the association is logged and reported (`ConnectionClosed`, `SecurityAssociationClosed`) after that instead of before. Who notices: servers whose `FileProvider.Close` is slow: a source that associates again meanwhile is refused at its share, and the end is reported late, or not at all when `Close` never returns. Migration: make `Close` return when its context ends (10 s).

### Fixed

- A slow `FileProvider.Close` at the end of the associations of one source kept other sources out. `TestServer_FileCloseAtTheEndStaysInTheShare`.
- Abandoned `Authorizer` calls of one source kept other sources out. `TestAuthorizer_AbandonedCallsStayInTheirSourcesShare`, `TestServer_PlaceOfAConnection`, `TestServe_SourceWithStuckTransfersRefusedUnread`.

### Docs

- API.md, LIMITS.md, TIMEOUT_AND_CLOSE.md, KNOWN_LIMITATIONS.md (a custom `Transport` whose `Close` blocks), docs/upgrading.md.

---

## v1.27.0

**Date:** 2026-12-22
**Previous release:** v1.26.0

What one callback, custom `Transport` or observer can hold is bounded and counted in the places that were left, a panic of application code in them no longer ends the process, and security events have a queue and a goroutine that ordinary observations do not share. The repository moves to otfabric/engineering policy 1.11 (CONC-R01, CONC-R02, OBS-R03; ADR-0021, ADR-0022). Minor: see Breaking and [docs/upgrading.md](docs/upgrading.md#to-v1270). No option or zero value restores the behaviour before. New `iso.ListenerStats.RefusedLingering`, `DroppedLogRecords` and `DroppedSecurityEvents`, and `ObservationStats.DroppedConnectionClosed`; no exported identifier is removed or changed.

### Breaking

- **At most 128 connections of an `iso.Listener` handshake or linger together.** Before: a handshake goroutine whose connection authorizer or `tls.Config` callback did not return kept only its peer's share, so their number grew with the number of peers. Now: the listener closes a connection when it is accepted while 128 are handshaking or lingering, counted in `ListenerStats.RefusedLingering`. Who notices: listeners with a callback that does not return; after 128 such calls nothing is accepted until one does. Migration: honour the callback's `ctx`; watch `Lingering`.
- **The log records and security events of an `iso.Listener` are delivered on a goroutine each.** Before: one queue of 256 and one goroutine for both. Now: 256 each, and no order between a record and an event. Who notices: programs whose `slog.Handler` and `WithSecurityEvents` function share state without a lock. Migration: guard it.
- **The client's `ConnectionClosed` observation waits for the others at most 1 s** (half of `DrainTimeout` when that is less). Before: it was always the last observation, and never came while a `RawHook` or log handler blocked. Now: it has a goroutine of its own, waits (with a `RawHook`) for the release that `Close` makes and then at most that long, and can overlap an observation still running after that wait; `Abort` and `Close` deliver it also when they give up a running callback, for which they may take 100 ms longer than their bound. Who notices: programs that take it as the last call. Migration: `FlushObservations` or `Close`; guard state that a `Metrics` shares with a `RawHook`.
- **`ListenAndServe` closes each transport on a goroutine of its own**, as `Abort` does since v1.26.0: it waits at most 1 s, then counts the call in `Abandoned` and `AbandonedRunning`, and it holds a place of `MaxAssociations` until it returns. While such calls hold every place, no connection is accepted. Before: the `Close` was waited for without a bound, uncounted and without a place. Who notices: servers on a custom `Transport` whose `Close` blocks. Migration: make it return.
- **A `Receive` that does not return before the association request holds a place of `MaxAssociations`** from 1 s after `AssociationTimeout` until it returns, counted in `Abandoned`; with every place held, a connection is refused before it is read (`ErrLimitReached`). Before: uncounted, without a place. Who notices: servers on a custom `Transport` whose `Receive` returns for neither its context nor `Close`. Migration: make it return.
- **`ListenAndServe` keeps a bounded number of connections open**: `MaxAssociations` and 16 to 128 more (as many as `MaxAssociations` within those), counted from `Accept` until the transport's `Close` returned; at the bound it accepts nothing until one ends. One source has at most `MaxAssociationsPerSource` and 8 more connections that have not sent their association request (at most half of those 16 to 128); a further one is closed without being read (`ErrLimitReached`; also with `Serve`). Before: both were unbounded. Who notices: servers whose clients open many connections at once, or hold them open without associating. Migration: raise `MaxAssociations`, and for many waiting connections from one source `MaxAssociationsPerSource` as well.
- **With every place of `MaxAssociations` held by calls that do not return, a connection is closed unread.** An abandoned call of an `Authorizer`, or of a custom `Transport` other than its `Close`, holds a place. Before: a further connection was read and answered with a refusal, whose `Send` could be one more call that does not return, without a bound. Now: it is closed with nothing read or sent (`ErrAssociationFailed`, `ErrLimitReached`). Who notices: servers whose `Authorizer` or `Transport` does not return; their peers see the connection close instead of an AARE. Migration: make the call honour its context.
- **`iso`: `Close` under TLS takes at most about 500 ms.** Before: up to 5 s, which `crypto/tls` allows for its close_notify alert, when the peer read nothing. Now the TCP connection is closed then. Who notices: a peer that stopped reading does not get the alert; its connection ends or is reset without it. Migration: none.
- **`ListenAndServe` waits for its listener's `Close` at most `ServeJoinTimeout`** (5 s by default), then counts it. Before: without a bound. Who notices: servers whose listener takes longer to close; `ListenAndServe` then returns before. Migration: raise `ServeJoinTimeout`.
- **`NewClient` and `Client.Close` do not wait for a `Transport` that does not return.** `NewClient` returns 100 ms after its context ended although `Receive` has not, and waits 1 s for `Close` when the association failed (the error then says so); the release of `Client.Close` counts such a `Receive` in `CloseStats`. Before: they waited without a bound. Migration: none.
- **A panic of a custom `Transport` ends its association, not the process**, logged with its stack, with an error matching `ErrCallbackFailed`. Before: on a goroutine of the library it ended the process; on the caller's it reached the caller of `Serve` or `NewClient`. Who notices: programs that recover it there. Migration: check for `ErrCallbackFailed`.

### Fixed

- **A client whose transport called `runtime.Goexit` in `Close` or `Abort` stayed up.** The association was not closed and, with a `Logger`, the observation queue's goroutine never ended. The transport is now closed and both end (`TestClose_GoexitInSendEndsTheClient`).
- An `Authenticator` that returned an error whose `Error` method panics, such as a typed nil pointer, made `Serve` panic, which under `ListenAndServe` ended the process. The association is now refused (`ErrCallbackFailed`). The `As`, `Is` and `Unwrap` methods of a handler's error are called only under the same guard. `TestServer_AuthenticatorErrorMethodPanics`, `TestServer_HandlerErrorMethodPanics`, `TestServer_HandlerErrorNotWalkedOutsideTheGuard`.
- A `Logger` that blocked, or many log records, delayed and dropped the security events of an `iso.Listener`. `TestListener_BlockedLoggerDoesNotHoldSecurityEvents`.
- A `RawHook` or log handler that blocked held the client's `ConnectionClosed` observation back for good. `TestClient_BlockedRawHookDoesNotHoldConnectionClosed`, `TestClose_BlockedRawHookDeliversConnectionClosed`.

### Added

- `iso.ListenerStats.RefusedLingering`, `DroppedLogRecords`, `DroppedSecurityEvents` (`DroppedEvents` is the sum of the last two), `ObservationStats.DroppedConnectionClosed`.
- `Server.AbandonedRunning` counts the listener `Close` calls that `Shutdown` and `ListenAndServe` stopped waiting for.

### Corrections

- KNOWN_LIMITATIONS.md said that a panic of a custom `Transport` reaches the caller; on a goroutine of the library it ended the process (fixed above). v1.26.0 said that the server closes a custom `Transport` on a goroutine of its own; that did not hold for the normal end of an association under `ListenAndServe` (fixed above).

### Docs

OBSERVABILITY.md (Security-event capacity: admission, saturation, delivery and shutdown per channel), TESTING.md (OBS-R03, C6, C10, C11), LIMITS.md, KNOWN_LIMITATIONS.md, RACE_NOTES.md, TIMEOUT_AND_CLOSE.md, ARCHITECTURE.md, API.md, docs/upgrading.md (To v1.27.0); docs/api.

---

## v1.26.0

**Date:** 2026-12-09
**Previous release:** v1.25.0

The server closes a custom `Transport` once, on a goroutine of its own, and waits for its `Close` only within a bound: `Server.Shutdown` returns by its bound, and `ServerConn.Abort` and an association whose write failed return at most 1 s after the `Close` started. A `Close` that has not returned then is counted in `Server.Abandoned` and `Server.AbandonedRunning`. A `Send` that returns when its context ends is no longer counted there. No option or zero value restores the behaviour before (otfabric/engineering ADR-0021; CONC-R01, CONC-R02). Minor: when `Shutdown` returns, and what `Abandoned` counts, change (see Breaking and [docs/upgrading.md](docs/upgrading.md#to-v1260)). No exported identifier is added or changed.

### Breaking

- **`Server.Shutdown` returns by its bound.** Before: each association's ABRT had a second of its own, also after the bound (the earlier of the context and `DrainTimeout`), and `Shutdown` then waited for the transport's `Close` without a bound; a custom `Transport` whose `Close` did not return held `Shutdown` past its context and `DrainTimeout`, uncounted. Now: the ABRT and the wait for the `Close` take at most 1 s and end with the bound, so an association still handling a request when the bound ends is closed without an ABRT. The `Close` runs on a goroutine of its own; one that has not returned at the end of the wait is abandoned, counted in `Abandoned`, and in `AbandonedRunning` until it returns. Who notices: servers whose `Shutdown` ends at its bound with a request still running (that peer sees the connection close instead of an ABRT), and servers on a custom `Transport` whose `Close` blocks (`Shutdown` now returns, and `Abandoned` counts the `Close`). Migration: none; watch `Abandoned` and `AbandonedRunning`.
- **`ServerConn.Abort` and a failed write do not wait for a `Close` that does not return.** Before: `Abort`, a write that failed or was cut (on `Serve`'s goroutine or an unsolicited send's) and the timer of `Abort`'s context called a custom `Transport`'s `Close` and waited for it without a bound, holding `Serve` or the caller. Now: the transport is closed once, on a goroutine of its own, and nothing is written once its `Close` started. `Abort` waits for the `Close` until its context ends and at most 1 s after it started; a failed write waits that second. A `Close` that has not returned then is abandoned, counted in `Abandoned` and `AbandonedRunning`; `Abort` returns an error matching `context.DeadlineExceeded` (or its context's error). The idle abort of `IdleTimeout` closes the same way: its `Close` is abandoned 1 s after it started (before, 2 s after the abort started, together with the ABRT). Who notices: servers on a custom `Transport` whose `Close` blocks; code that expects the transport closed when `Serve` or `Abort` returns. Migration: make `Close` return; read `Abandoned` and `AbandonedRunning`.
- **A `Send` that returns when its context ends is not counted in `Abandoned`.** Before: a custom `Transport`'s `Send` got the write's bound as its deadline and returned with it, so it nearly always lost the race with the bound and was counted, `iso.Listener` connections' included. Now: its context ends 20 ms before the write's bound (halfway, when less time is left); such a `Send` returns before the bound and is not counted. A `Send` that ignores its context is abandoned at the bound as before. Who notices: monitoring that reads `Abandoned` after write timeouts. Migration: none.

### Fixed

- `Server.Shutdown` waited without a bound for a custom `Transport`'s `Close`. `TestShutdown_TransportCloseHeldReturnsAtItsBound`.
- `ServerConn.Abort` and `Serve` after a failed write waited without a bound for a custom `Transport`'s `Close`. `TestServerConnAbort_TransportCloseHeldBoundedAndCounted`, `TestServer_FailedWriteWithTransportCloseHeld`.
- A `Send` that honoured its deadline was counted as abandoned. `TestWrite_SendHonouringItsDeadlineNotAbandoned`.
- The client's end of an association left a second goroutine waiting for a `Transport.Close` that did not return, only to stop a timer. `TestReaderEnd_HeldTransportCloseLeavesOnlyItsGoroutine`.

### Corrections

- **Correction to v1.25.0.** Its Breaking entry on `Send` said "`iso.Listener` connections honour both", which reads as their writes not being counted; a `Send` of theirs cut by a write timeout was counted in `Abandoned` nearly always (fixed above). The documentation of `Shutdown` said it waits for application code within its context and at most `DrainTimeout`; it waited for a custom `Transport`'s `Close` without a bound, since v1.19.0 when that sentence was added (fixed above). v1.24.0's release notes and documentation said that a large `AbandonedRequestTimeout`, such as 24 h, comes closest to the behaviour before, with an example; that recommendation is withdrawn and removed from the `AbandonedRequestTimeout` documentation and docs/upgrading.md. No value restores the behaviour before v1.24.0.

### Docs

docs/upgrading.md (To v1.26.0; To v1.24.0 without the recommendation and its example), TIMEOUT_AND_CLOSE.md (Server response writes, Graceful shutdown, tested scenarios), LIMITS.md (the ABRT and `Close` in `Shutdown`, the server's transport `Close`), RACE_NOTES.md, TESTING.md (C1, C7, C10, C11), the documentation of `ServerConn.Abort`, `Server.Shutdown`, `Server.Abandoned` and `MMSOptions.AbandonedRequestTimeout`; docs/api.

### Tests

Deterministic with `testing/synctest`. Each of these fails at v1.25.0 by its assertion and passes now:

- `TestShutdown_TransportCloseHeldReturnsAtItsBound` (at v1.25.0: "Shutdown (DrainTimeout 500ms) has not returned an hour later: it waits for the transport's Close without a bound; Abandoned 0"), `TestShutdown_BusyAssociationWithTransportCloseHeld` ("Shutdown has not returned an hour later").
- `TestServerConnAbort_TransportCloseHeldBoundedAndCounted` ("Abort has not returned an hour later"), `TestServer_FailedWriteWithTransportCloseHeld` ("Serve has not returned an hour after a failed write").
- `TestWrite_SendHonouringItsDeadlineNotAbandoned` (`internal/serverconn`; "abandoned 1, want 0").
- `TestReaderEnd_HeldTransportCloseLeavesOnlyItsGoroutine` ("a goroutine waits for the held Close beside the one that runs it").

New: `TestCloseWithin_HeldCloseAbandonedAtTheWaitsBound`, `TestCloseWithin_EndedContextLeavesTheCountToTheBound`, `TestCloseWithin_OnceWithItsResult`, `TestWriteContext` (`internal/serverconn`); `TestServe_GoexitBeforeTheConnectionClosesTheTransport`. Changed: `TestReceive_IdleAbortCloseIgnoringCancellation` (the `Close` is abandoned 1 s after it started), `TestReceive_IdleTimeout` (the ABRT's `Send` returns `sendLead` before its bound), `TestSendUnconfirmedWriteCarriesDeadline` (the `Send`'s deadline is at most `sendLead` before the caller's), `TestSendErrorsPropagate` (nothing is written once a failed write closed the transport).

---

## v1.25.0

**Date:** 2026-12-05
**Previous release:** v1.24.0

The server waits for its `Authorizer` at most `ServerOptions.AuthorizeTimeout` (5 s by default), and for a custom `Transport`'s `Send` at most its write's bound; past them the call is abandoned, counted and holds one place of `MaxAssociations` until it returns. Per-source accounting covers every connection, the per-source share stays below `MaxAssociations`, and `MaxAssociations` has an upper limit, so no option lets one source, or no limit, take every slot. A client whose association ends on its own no longer waits for a custom `Transport`'s `Close`. No option or zero value restores the behaviour before (otfabric/engineering ADR-0021; CONC-R01, CONC-R02). Minor: defaults change and options are refused that were taken (see Breaking and [docs/upgrading.md](docs/upgrading.md#to-v1250)). New `ServerOptions.AuthorizeTimeout`, `Server.AuthorizerStats`, `ErrDecisionTimedOut`, `MaxAssociationsLimit` and `iso.ListenerStats.LingeringTotal`.

### Breaking

- **The `Authorizer` is bounded by `ServerOptions.AuthorizeTimeout`.** Before: the server called the `Authorizer` on the association's goroutine and waited for it until it returned or `Shutdown` stopped waiting; one that ignored its context held its association, its `MaxAssociations` slot and its source's share without a bound. Now: it runs on a goroutine of its own and the server waits at most `AuthorizeTimeout` (zero: `DefaultAuthorizeTimeout`, 5 s). A call that has not returned then is abandoned and never authorizes: the request is refused and answered (ServiceError access, object-access-denied; the `SecurityDecision` reason matches `ErrDecisionTimedOut`), the call is counted in `Server.AuthorizerStats` (`Abandoned`, `Running`), `Server.Abandoned` and `Server.AbandonedRunning`, logged (`mms: authorizer did not return within AuthorizeTimeout; request refused`), and holds one place of `MaxAssociations` until it returns. While it runs, the association's next requests are refused without a call (`NotCalled`); what it returns later is discarded (`Late`). A negative value or one above `MaxAuthorizeTimeout` (1 minute) is refused by `ServerOptions.Validate`, and so by `Serve` and `ListenAndServe`. Who notices: servers whose `Authorizer` takes longer than 5 s, such as one that asks a remote policy service; those requests are now refused. Migration: decide within the bound and honour `ctx`, which now carries the deadline, or set `AuthorizeTimeout` up to 1 minute.
- **`Serve` no longer waits for a `Send` that ignores cancellation.** Before: a response, an unsolicited send or the ABRT of `IdleTimeout` whose custom `Transport`'s `Send` ignored its context and `Close` held `Serve`, the association's slot and its source's share until it returned. Now: the `Send` runs on a goroutine of its own and is abandoned at its bound (`WriteTimeout`; the earlier of the caller's deadline and `WriteTimeout` for an unsolicited send; 1 s for the ABRT, 2 s with the transport's `Close`). The transport is closed, the association ends, its slot and share are given back and `Serve` returns an error matching `context.DeadlineExceeded`. The `Send` is counted in `Abandoned` and `AbandonedRunning` and holds one place of `MaxAssociations` until it returns. Who notices: servers on a custom `Transport` whose `Send` or `Close` blocks past its context; `iso.Listener` connections honour both. Migration: make `Send` return when its context ends or the transport is closed; watch `AbandonedRunning`.
- **`MaxAssociationsPerSource` stays below `MaxAssociations`.** Before: any share was taken; set to `MaxAssociations` or more it let one source hold every slot, also with an `Authenticator` or `IdleTimeout`, and the default share of 8 did the same for a `MaxAssociations` from 2 to 8. Now: when `MaxAssociations` is above 1, an explicit share of `MaxAssociations` or more is refused by `ServerOptions.Validate` with an error matching `ErrInvalidArgument` that names both options, and so `NewServer` keeps it and `Serve` and `ListenAndServe` return it before they read or accept; zero or a negative share means 8, or `MaxAssociations` − 1 when that is smaller (1 for a `MaxAssociations` of 2). No `Authenticator` or `IdleTimeout` lifts it. `MaxAssociations` 1 is unchanged: its one association is its source's. Who notices: servers that set the share to `MaxAssociations` or more (they no longer serve), and servers with a `MaxAssociations` from 2 to 8 and the default share, where one source now holds one association less than every slot. Migration: a share below `MaxAssociations`; a device that serves one upstream with every association sets `MaxAssociations` to 1 or accepts the share.
- **Per-source accounting covers every connection.** Before: not every connection served was counted against a source. Now: each is, so `MaxAssociationsPerSource` bounds every peer. Who notices: programs and test harnesses that serve more associations than the share at a time from one peer over a transport of their own. Migration: keep such a peer below the share, or set `MaxAssociations` to 1 for a device with one upstream.
- **`MaxAssociations` above `MaxAssociationsLimit` (65535) is refused** by `ServerOptions.Validate`, as above. Before: any value was taken, and `math.MaxInt` removed the bound. Who notices: servers that set a larger value, `math.MaxInt` in particular. Migration: the number of associations the device serves.
- **A client whose association ends on its own does not wait for the `Transport`'s `Close`.** Before: when the reader stopped, a write failed or `AbandonedRequestTimeout` passed, the goroutine that ended the association called a custom `Transport`'s `Close` and waited for it; one that blocked held that goroutine (the `AbandonedRequestTimeout` timer's included) and kept `Done` open. Now: the reader's context is cancelled first, the `Close` runs on a goroutine of its own, and `Done` and `Err` report the end when the reader has ended. A `Close` that has not returned within `DialOptions.DrainTimeout` is counted in `CloseStats` (`Abandoned`, and `Running` until it returns) and logged (`mms: transport Close not returned`). Who notices: clients on a custom `Transport` whose `Close` blocks, and code that expects the transport closed by the time `Done` is. Migration: make `Close` return; read `CloseStats`.

### Consumers

Checked with a local `replace` of this branch (go-iec61850 at its main, iec61850ctl and iec61850-explorer with both replaced): see the PR for the runs. No exported identifier is removed or changed, so all of them build.

- **go-iec61850** (on go-mms v1.24.0) needs a minor of its own when it moves to this release. It passes `ServerOptions.MMS` through, sets `MMS.MaxAssociations` to `MaxConnections` (1024 by default) and installs an mms `Authorizer` whenever its own `Authorize` is set, so all five Breaking entries reach its users: its `Authorize` is bounded by `AuthorizeTimeout`; a `MaxConnections` above 65535 is refused; a `MaxConnections` from 2 to 8 gives one source `MaxConnections` − 1. The documentation of `ServerOptions.MaxConnections` recommends setting the share to `MaxConnections` and names `math.MaxInt` as removing the bound; both are refused now and need rewriting.
- **iec61850ctl** (on go-mms v1.23.0, through go-iec61850) serves `MaxConnections` 5 by default, so the default share becomes 4: a fifth client from one host is refused where it was served. docs/SERVER.md (Limits) says the share matters only above 8 connections; that needs rewriting when it moves.
- **iec61850-explorer** sets a share of 32 with `MaxAssociations` 1024 for its demo IEDs: below the limit, not affected.

### Added

- `ServerOptions.AuthorizeTimeout`, `DefaultAuthorizeTimeout`, `MaxAuthorizeTimeout`, `ErrDecisionTimedOut`; `Server.AuthorizerStats` (`AuthorizerStats`: `Abandoned`, `Running`, `Late`, `NotCalled`).
- `MaxAssociationsLimit`.
- `iso.ListenerStats.LingeringTotal`: every handshake goroutine counted in `Lingering`, deadline expiries and those `Listener.Close` left, also after it returned. `Lingering` is a gauge; this total only grows.

### Fixed

- `InvokeIDFromContext` reports false for a request once its handler has returned, before its answer is written. With the server's writes on a goroutine of their own the client can read the answer first, and a ctx kept by a callback reported the request a moment longer (`TestAuthorizer_InvokeIDAndConn` under `-race -count=50`).

### Corrections

- v1.22.0 stated under Breaking: "Restoring the behaviour before: set `MaxAssociationsPerSource` to `MaxAssociations` … one source may then take every slot again." That recommendation is withdrawn: such a share lets one source take every slot, so it is refused since v1.25.0 (see Breaking). No option restores the behaviour before v1.22.0.
- v1.23.0's Breaking entries did not say who notices. Who notices: servers whose `Logger`, `SecurityEvents` or `Metrics` blocks (`Shutdown` may take up to its bound, and what is queued then is dropped, counted); monitoring that reads `Abandoned` (it counts `Serve` calls held outside a request and an `Authenticator` past `AssociationTimeout`); programs that pass a negative `AssociationTimeout`, `WriteTimeout` or `iso.WithHandshakeTimeout` to disable the bound; and code that calls `Client.Close` from a callback and expects a goroutine of the library to wait out the drain.

### Documentation

docs/upgrading.md (To v1.25.0, with examples; To v1.22.0 without the restore recommendation), TIMEOUT_AND_CLOSE.md (Detecting the end of an association, Server response writes, Authorizer, tested scenarios), API.md, ERRORS.md (`ErrDecisionTimedOut`), LIMITS.md, OBSERVABILITY.md (two new Warn records), KNOWN_LIMITATIONS.md (Decision time), TESTING.md (C1, C5, C6, C7, C10, C11; C6 and L7 name `TestSpec_9506_2_8_2_AbandonedRequestStaysOutstanding`), the documentation of `ServerOptions.Authorize`, `AuthorizeTimeout`, `MaxAssociations`, `MaxAssociationsPerSource`, `ServeJoinTimeout`, `Logger`, `SecurityEvents`, `Metrics`, `Server.Abandoned`, `AbandonedRunning`, `Shutdown`, `iso.ListenerStats`; docs/api.

### Testing

Deterministic with `testing/synctest`. Each of these fails at v1.24.0 (run against it with stand-ins for the new identifiers) and passes now:

- `TestAuthorizer_BoundRefusesAndCounts` (at v1.24.0: "an Authorizer that has not returned for an hour: the request is unanswered"), `TestAuthorizer_AbandonedCallHoldsCapacity` (the bubble deadlocks on the held call), `TestAuthorizer_ShutdownEndsTheWait` ("Serve did not return").
- `TestServer_ResponseWriteWithSendIgnoringCancellation`, `TestServer_IdleAbortWithSendIgnoringCancellation` ("an hour after WriteTimeout/IdleTimeout Serve still waits for the transport's Send"); `TestWrite_SendIgnoringCancellationAbandonedAtBound`, `TestReceive_IdleAbortSendIgnoringCancellation`, `TestReceive_IdleAbortCloseIgnoringCancellation` (the write or receive never returns), `TestSendUnconfirmed_SendIgnoringCancellationAbandoned` (`internal/serverconn`).
- `TestServerOptions_ShareBelowMaxAssociations`, `TestServer_DefaultShareBelowSmallLimits` (at v1.24.0 one source of `MaxAssociations` 2 to 8 holds every slot), `TestServer_DefaultShareIPv6By64`, `TestServer_ShareCountsAssociationsInAuthentication`, `TestServer_ShareHoldsForAuthenticatedSources`, `TestServer_OneAssociationServer`, `TestServerOptions_MaxAssociationsLimit`, `TestServer_ShareCountsEveryConnection` (at v1.24.0, with a share of 2 of 3: "the peer's third association was accepted: it holds every slot").
- `TestAbandonedRequestTimeout_HeldTransportCloseBoundedAndCounted` ("the AbandonedRequestTimeout timer goroutine is held in the Transport's Close"), `TestReaderEnd_HeldTransportCloseDoesNotHoldDone` ("the reader ended but Done is open while the Transport's Close runs").
- `TestListener_LingeringTotalCountsWhatCloseLeaves` (`transport/iso`).

New: `TestAuthorizer_ReturningAtTheBoundStands`, `TestAuthorizer_GoexitStillEndsTheAssociation`, `TestServerOptions_AuthorizeTimeout`, `TestDecisionTimeoutError`, `TestServer_AuthorizeTimeout` (`e2e`), `TestSourceKeyOf`; `TestWrite_SendReturningAtTheBoundNotAbandoned`, `TestWrite_ExpiredBoundWritesNothing`, `TestWrite_SendGoexitEndsTheCaller`, `TestReceive_IdleAbortEndingAtTheBoundNotAbandoned`, `TestReceive_AbandonedWithoutAccount` (`internal/serverconn`); `TestListener_LingeringTotalCountsTheDeadline` (`transport/iso`). Changed: `TestServer_MaxAssociationsPerSource` ("every slot": such a share is now refused), `TestServerOptions_MaxAssociationsPerSource` (a share of 99 instead of 1000), `TestServerLimitMaxAssociations` (`MaxAssociationsLimit` instead of `math.MaxInt`; each association from a host of its own), `TestServer_HeldHandlerHoldsOnlyItsAssociation` (the two associations from hosts of their own), `TestConcludeWithoutRequestEndsAssociation` (waits for the transport's `Close`, which now runs on a goroutine of its own).

---

## v1.24.0

**Date:** 2026-12-05
**Previous release:** v1.23.0

A server that does not answer a request whose caller gave up holds the client's request window for at most `MMSOptions.AbandonedRequestTimeout`, now 30 s by default: if the request is still unanswered then, the association ends, counted. One rule for four timeout options: a negative value is an error at the earliest call that can return one, and zero means the default. No value of them disables the bound (otfabric/engineering ADR-0021; CONC-R01). Minor: a default changes, and so does what four options accept. A large `AbandonedRequestTimeout`, such as 24 h, comes closest to the behaviour before (see Breaking and [docs/upgrading.md](docs/upgrading.md#to-v1240)). New `Client.AbandonedRequestStats`, `DialOptions.Validate`, `ServerOptions.Validate` and `iso.ValidateOptions`.

### Breaking

- **`MMSOptions.AbandonedRequestTimeout` zero means 30 s.** Before: zero kept a sent request whose caller gave up outstanding, holding its invoke ID and its max-services-outstanding-calling slot, until the server answered it. A server that never answered held the slot for as long as the association lasted, and with a small negotiated limit every later request waited for it. Now: when such a request is still unanswered 30 s after its caller gave up, the association ends as when the connection is lost. `Done` is closed, the pending requests fail with `ErrClosed`, `Err` matches `ErrClosed` and `ErrInvokeTimeout`, and the client logs `mms: ending association: abandoned request unanswered`. `Client.AbandonedRequestStats` counts the request `Unanswered` and reports `TimedOut`. The client never reuses the invoke ID on that association and never sends more than the negotiated limit, and a response after the bound is never delivered. Who notices: clients whose requests time out (their context, or `RequestTimeout`) against a server that answers more than 30 s later or never; their association now ends where it went on before. Migration: set `AbandonedRequestTimeout` to the longest late answer you accept; 24 h comes closest to the behaviour before, and no value means no bound.
- **A negative `MMSOptions.AbandonedRequestTimeout` is refused.** Before: it kept such a request outstanding without a bound, as zero did. Now: `NewClient` returns an error matching `ErrInvalidArgument` before it sends anything, and closes the transport as when the association fails; `iso.Dial` returns it before it dials. Who notices: programs that set it negative. Migration: a large positive value.
- **A negative `ServerOptions.AssociationTimeout` or `WriteTimeout` is refused.** Before: in v1.23.0 it meant the default (30 s, 10 s), and earlier it disabled the bound. Now: `NewServer` keeps the error, and the server serves nothing. `Serve` returns the error, matching `ErrInvalidArgument`, before it reads from or writes to the transport, which stays the caller's. `ListenAndServe` returns it before it accepts anything, and closes the listener. Who notices: servers built with a negative value; they no longer serve. Migration: zero for the default, or the longest wait you accept; `ServerOptions.Validate` checks the options where they are built.
- **A negative `iso.WithHandshakeTimeout` is refused.** Before: in v1.23.0 it meant 10 s, and earlier it disabled the bound. Now: `iso.Listen` returns an error matching `mms.ErrInvalidArgument` before it binds, and `iso.Dial` and `iso.DialTCP` return it before they dial. A `Listener` of `iso.NewListener` accepts nothing from its `net.Listener`: `Accept` returns the error, and `Close` closes the `net.Listener` and returns nil. Who notices: programs that pass a negative value. Migration: zero for the default or a positive value; `iso.ValidateOptions` checks the options where they are built.

### Consumers

go-iec61850 (v1.33.0, on go-mms v1.23.0), iec61850-explorer, iec61850ctl, go-mms-trace and iec61850-interop (`own/go-iec61850`) build unchanged: no exported identifier is removed or changed. None of them sets one of the four options to a negative value (searched across their code: the only use is a `WithHandshakeTimeout` mention in go-iec61850's documentation of `DialOptions.ISO`). go-iec61850 passes `DialOptions.MMS`, `ServerOptions.MMS` and `DialOptions.ISO` through to go-mms unchanged, so the new 30 s default and the refusals reach its own users. It therefore needs a minor of its own when it moves to this release, with these Breaking entries in its terms. Its `NewServer` returns an error and can refuse a negative value at construction with `ServerOptions.Validate`. Consumers still below v1.22.0 should move at least to v1.22.0, which fixes [GHSA-xw5f-m965-5xg8](https://github.com/otfabric/go-mms/security/advisories/GHSA-xw5f-m965-5xg8).

### Added

- `Client.AbandonedRequestStats` (`AbandonedRequestStats`): the requests whose caller gave up after they were sent, the ones answered late, the ones still unanswered when the association ended, the ones holding a slot now, and whether `AbandonedRequestTimeout` ended the association.
- `DialOptions.Validate`, `ServerOptions.Validate`, `iso.ValidateOptions`: the refusal of a negative timeout, to check options where they are built.

### Documentation

docs/upgrading.md (To v1.24.0, with examples), TIMEOUT_AND_CLOSE.md (Negative timeouts, Late responses, tested scenarios), API.md (Negative timeouts, `MMSOptions`, `ServerOptions`, `WithHandshakeTimeout`), LIMITS.md, KNOWN_LIMITATIONS.md, OBSERVABILITY.md, TESTING.md (L12, C6, C7), the documentation of `MMSOptions.AbandonedRequestTimeout`, `ServerOptions.AssociationTimeout`, `WriteTimeout`, `NewClient`, `NewServer`, `Server.Serve`, `ListenAndServe`, `iso.WithHandshakeTimeout`, `iso.NewListener`, `Listener.Accept`; docs/api.

### Testing

Deterministic with `testing/synctest`. Each of these fails at v1.23.0 and passes now:

- `TestAbandonedRequest_SilentServerHoldsTheWindowOnlyUntilTheBound`: with the default, the association ends exactly 30 s after the caller gave up. The request waiting for the slot fails with `ErrClosed`, nothing more is sent, and `Err` gives the reason.
- `TestAbandonedRequest_LateAnswerNeverCompletesANewerRequest`: a response after the bound completes no request, and a request with the same invoke ID on a fresh association gets only its own answer.
- `TestAbandonedRequest_OutstandingNeverExceedsTheNegotiatedLimit`: never more than the negotiated limit is outstanding, at the client and at the server, while abandoned requests hold every slot and right after the bound.
- `TestServer_NegativeTimeoutServesNothing`, `TestServer_NegativeTimeoutAcceptsNothing`, `TestNewClient_NegativeAbandonedRequestTimeoutRefused`; `TestListener_NegativeHandshakeTimeoutAcceptsNothing`, `TestValidateOptions_NegativeRefusedBeforeAnyConnection` (`transport/iso`).

New: `TestServerOptions_Validate`, `TestDialOptions_Validate`, `TestAbandonedRequest_AnsweredBeforeTheGiveUpIsNotWatched`, `TestAbandon_Accounting` (`internal/invoke`). Changed: `TestAbandonedRequestTimeoutEndsAssociation` and `TestAbandonedRequestTimeoutAnsweredInTime` check `AbandonedRequestStats`; `TestClient_RequestTimeout` (`e2e`) checks the late answer is counted; `TestShutdownWaitsForAssociatingServe` no longer runs with a negative timeout. `TestServer_NegativeAssociationTimeoutMeansTheDefault` and `TestListener_NegativeHandshakeTimeoutMeansTheDefault` (v1.23.0) are replaced by the tests of the refusal.

---

## v1.23.0

**Date:** 2026-12-05
**Previous release:** v1.22.0

`Server.Shutdown` and `iso.Listener.Close` end the queues of the application's log handler, security events and metrics within their bound, and count what they stop waiting for. `Shutdown` counts every `Serve` it stops waiting for, also one outside a request. `Close` called from a callback leaves no goroutine of the library behind. No timeout option of the server or the listener can be set to wait for a peer without a bound (otfabric/engineering ADR-0021; CONC-R01). Minor: goroutines, counters and the timing of `Shutdown` and `Listener.Close` change, with no option that restores the behaviour before (see Breaking and [docs/upgrading.md](docs/upgrading.md#to-v1230)). New `Server.AbandonedRunning`, `iso.ListenerStats.AbandonedEvents` and `AbandonedEventsRunning`.

### Breaking

- **`Server.Shutdown` ends the queues of `Logger`, `SecurityEvents` and `Metrics`** within its bound (its context and `DrainTimeout`). It hands over what they hold until then. What is still queued at the bound is discarded, counted in `DroppedLogRecords`, `DroppedSecurityEvents` and `DroppedMetricsEvents`, and a call still running is counted in `Abandoned` and `AbandonedRunning` until it returns. Nothing queued is handed to the application after `Shutdown` returned; records and events after it are dropped, counted. Before, `Shutdown` did not touch these queues: a call held on one was not counted, and what was queued behind it ran whenever it returned. `Shutdown` may now take up to its bound when one of these callbacks is slow or blocks.
- **`Server.Shutdown` counts every `Serve` it stops waiting for** in `Abandoned`, once, and in `AbandonedRunning` until it returns: one handling a request, as before, and one inside other application code, such as a `FileProvider`'s `Close` of the handles its association left open or a custom `Transport`. It logs `mms: shutdown stopped waiting for connections`. Before, such a `Serve` was not counted.
- **An `Authenticator` that has not returned at `ServerOptions.AssociationTimeout` is counted then** in `Abandoned` and `AbandonedRunning`, and logged (`mms: authenticator did not return within the association timeout`). Its peer is disconnected and a late accept is refused, as before. `Shutdown` does not count that `Serve` again.
- **`iso.Listener.Close` ends the queue of its log records and security events** within the handshake timeout: what is still queued then is discarded (`ListenerStats.DroppedEvents`) and a call still running counted (`AbandonedEvents`, `AbandonedEventsRunning`). Records and events after `Close` are dropped, counted, among them the refusal of a connection authorizer that returns after `Close`. Before, `Close` did not touch the queue.
- **A negative `ServerOptions.AssociationTimeout`, `ServerOptions.WriteTimeout` or `iso.WithHandshakeTimeout` means the default** (30 s, 10 s and 10 s). Before, a negative value disabled the bound, so an association could wait for its peer, and a connection keep its handshake place, without one.
- **`Client.Close` called from a callback** no longer starts a goroutine that waits for the drain bound after `Close` returned. The delivery goroutine the callback runs on drains the queue behind it, and a timer ends the drain at the same bound, discarding what is still queued and abandoning a callback still running, both counted in `CloseStats` as before.

### Consumers

go-iec61850, iec61850-explorer, iec61850ctl, go-mms-trace and iec61850-interop (`own/go-iec61850`) build unchanged: no exported identifier is removed or changed. None of them sets a negative `AssociationTimeout`, `WriteTimeout` or `iso.WithHandshakeTimeout` (searched across the organisation's code: the only `WithHandshakeTimeout` use outside go-mms is a positive value in a go-iec61850 test). Their servers' `Shutdown` may take up to `DrainTimeout` when their log handler or metrics block, and records after `Shutdown` are dropped, counted.

### Added

- `Server.AbandonedRunning`: how many of the calls counted in `Server.Abandoned` still run.
- `iso.ListenerStats.AbandonedEvents` and `AbandonedEventsRunning`.
- `make test-noinline`: the self-recognition tests of `Close` (`TestOnCallbackGoroutine`, `TestRunAppNotInlined`, `TestClose_From*`) built with `-gcflags=all=-l`, under `-race`. CI runs it in the quality job.

### Documentation

docs/upgrading.md (To v1.23.0, with examples; examples added to To v1.21.0 and To v1.20.0), TIMEOUT_AND_CLOSE.md (Shutdown step 6, the listener's `Close`, the timeouts), LIMITS.md, OBSERVABILITY.md (two new Warn records), API.md, KNOWN_LIMITATIONS.md, TESTING.md (C4, C11; the new target), CONTRIBUTING.md, the documentation of `Server.Shutdown`, `Server.Abandoned`, `ServerOptions.Logger`, `SecurityEvents`, `Metrics`, `AssociationTimeout`, `WriteTimeout`, `iso.WithHandshakeTimeout`, `iso.Listener.Close`, `iso.ListenerStats`, `Client.Close`; docs/api. Two test comments named v1.20.0 where v1.21.0 was meant (`TestServer_HeldMetricsHoldsNoAssociation`, `TestServer_MetricsGoexitOnItsGoroutine`).

### Testing

Deterministic with gates and `testing/synctest`. Each of these fails at v1.22.0 and passes now:

- `TestServer_ShutdownBoundsAndAccountsTheLanes` (`Metrics`, `Logger`, `SecurityEvents`: a held call is counted, and nothing queued behind it runs after `Shutdown` returned), `TestServer_ShutdownCountsAServeHeldOutsideARequest`, `TestServer_AuthenticatorPastAssociationTimeoutCounted`, `TestServer_NegativeAssociationTimeoutMeansTheDefault`.
- `TestClose_FromTheCallbackLeavesNoLibraryGoroutine`.
- `TestListener_CloseBoundsAndAccountsABlockedLogHandler`, `TestListener_CloseDeliversQueuedRecords`, `TestListener_NegativeHandshakeTimeoutMeansTheDefault` (`transport/iso`), `TestWriteTimeoutDefaultAndNegative` (`internal/serverconn`).

New: `TestServer_ShutdownDeliversWhatTheLanesHold`, `TestServer_AuthenticatorInTimeNotCounted`, `TestClose_FromADeepCallbackStack`, `TestClose_FromAGoroutineTheCallbackWaitsForIsBoundedAndCounted`, `TestLane_Stop*` (`internal/lane`). Changed: `TestConnectionAuthorizer_FailureNeverGrants` (the refusal after `Close` is dropped, counted), `TestListener_BlockedLogHandlerHoldsNoPlace` (releases the handler before `Close`), `TestServer_Shutdown_DrainTimeout` (`e2e`: `AbandonedRunning`), tests that set a negative handshake or association timeout to mean "no bound" use a long one. `TestListener_NoHandshakeTimeout` is replaced by `TestListener_NegativeHandshakeTimeoutMeansTheDefault`.

---

## v1.22.0

**Date:** 2026-12-05
**Previous release:** v1.21.1

A default share per source: `ServerOptions.MaxAssociationsPerSource` is 8 by default, and an IPv6 source is its /64, as `iso.Listener` groups its peers. Minor under otfabric/engineering ADR-0021: Decision 1 (a change of a v1 default that bounds a resource, made for a defect the regression tests below demonstrate: with the default options one source could hold every `MaxAssociations` slot) and Decision 3 (no zero value leaves a bound off). No exported identifier is added, removed or changed, and nothing changes on the wire. See Breaking and [docs/upgrading.md](docs/upgrading.md#to-v1220).

### Breaking

- **`ServerOptions.MaxAssociationsPerSource` is 8 by default.** Zero or a negative value means 8; before, they meant no limit, the default. The ninth association from one source is refused like one beyond `MaxAssociations` (AARE rejected-transient with an Initiate-ErrorPDU resource capability-unavailable; logged with limit `MaxAssociationsPerSource`; `Serve` returns an error matching `ErrLimitReached` and `ErrAssociationFailed`). Servers that serve more than 8 associations at a time from one address, such as through a gateway, or tests that connect many clients over TCP from one host, set it.
  - **Restoring the behaviour before:** set `MaxAssociationsPerSource` to `MaxAssociations` (100 by default, or the value you set): one source may then take every slot again. No zero or negative value restores it.
- **IPv6 sources are counted by their /64**: every address of a /64 is one source. An IPv4-mapped IPv6 address is its IPv4 address. Before, each IPv6 address was a source of its own. With `MaxAssociationsPerSource` set to `MaxAssociations` the grouping makes no difference.

`IdleTimeout` stays off by default.

### Consumers

go-iec61850, iec61850-explorer, iec61850ctl, go-mms-trace and iec61850-interop (`own/go-iec61850`) build unchanged. None of them sets `MaxAssociationsPerSource` (searched across the organisation's code). A program of theirs that serves more than 8 associations at a time from one address over TCP sets it; servers over in-memory transports without a remote address are not counted.

### Documentation

LIMITS.md, API.md, TESTING.md (C5), docs/upgrading.md (To v1.22.0, with examples), the documentation of `ServerOptions.MaxAssociationsPerSource`; docs/api.

### Testing

Deterministic with `testing/synctest`. Each of these fails at v1.21.1 and passes now:

- `TestServer_DefaultSourceShareLeavesSlotsForOtherSources` (default options: one source of 100 tries holds 8, the rest refused; another source is served a day later).
- `TestServer_SourceShareGroupsIPv6By64`, `TestServerOptions_MaxAssociationsPerSource` (zero and negative mean 8; the source of IPv4, IPv4-mapped, IPv6 with and without a zone, and other hosts).

Changed: `TestServer_MaxAssociationsPerSource` ("default" replaced by "every slot": a share of `MaxAssociations` lets one source take every slot, the behaviour before).

---

## v1.21.1

**Date:** 2026-12-05
**Previous release:** v1.21.0

Built on go-cotp v1.4.4 (was v1.4.2). No exported identifier of go-mms is added, removed or changed, and nothing changes on the wire.

### Dependencies

- go-cotp v1.4.4 (was v1.4.2; go-cotp RELEASE.md, v1.4.3 and v1.4.4). For the COTP handshakes that `transport/iso` runs (`cotp.Accept` in `Listener`, `cotp.Connect` in `Dial` and `DialTCP`):
  - A failed handshake closes its stream while the handshake's deadline is still set, so a `Close` that flushes to the peer is bounded by that deadline.
  - `Accept` does not apply a connection decision (`WithConnectionAuthorizer`) that returns after its context ended. It sends no CC and closes the stream.
  - A stream whose deadline setter or `Close` panics leaves no lock or reference held.

### Testing

- `TestListener_HandshakeTimeoutLogged` (`transport/iso`) runs over pipes in a `testing/synctest` bubble instead of real TCP with a 30 ms handshake timeout. On a loaded machine the healthy client's own handshake could exceed that timeout and be reset. The test asserts the same behaviour: the silent peer is disconnected at the deadline, the Warn record carries its remote address, and a healthy handshake follows. It fails when the timeout's record is not logged.

---

## v1.21.0

**Date:** 2026-12-05
**Previous release:** v1.20.0

The server's `Metrics` no longer runs on an association's goroutine, `Client.Close` drains what is queued within its bounds also behind a callback that is running, and two optional server limits bound what one source holds (otfabric/engineering ADR-0021; CONC-R01). Minor: goroutines and the timing of `Close` change, with no option that restores the behaviour before (see Breaking and [docs/upgrading.md](docs/upgrading.md#to-v1210)). New `Server.DroppedMetricsEvents`, `ServerOptions.MaxAssociationsPerSource`, `ServerOptions.IdleTimeout`; both options are off by default.

### Breaking

- **The server's `Metrics` methods are called on a goroutine of the server**, in order, after the event, like its log records and `SecurityEvents` since v1.20.0. Before, `ObserveRequest` and `ObserveConnection` ran on the association's goroutine, with its `MaxAssociations` slot held. Those that do not fit (256 queued), or whose method calls `runtime.Goexit`, are counted in `Server.DroppedMetricsEvents`; a method that calls `runtime.Goexit` no longer ends the association. The client's `Metrics` is unchanged.
- **`Client.Close` waits for a callback that is running**, within its context and `DialOptions.DrainTimeout`, and delivers what is queued behind it; only past that bound is the rest discarded and the callback abandoned, both counted in `Client.CloseStats`. Before, `Close` discarded the queue at once behind an observation or report callback that was running when it was called and still running after the release, also when that callback was only slow. Called from a callback (of this client or another), `Close` recognises it and does not wait for it: it returns, counts the callback as abandoned, and the queue drains behind it within the same bound. `Abort` is unchanged.

### Consumers

go-iec61850, iec61850-explorer, iec61850ctl and go-mms-trace build unchanged (no API removed). Tests of them that read a server's metrics right after the event must wait for them. A program that calls `Close` from another goroutine while its callbacks are slow may see `Close` take up to `DrainTimeout`.

### Added

- `Server.DroppedMetricsEvents`.
- `ServerOptions.MaxAssociationsPerSource`: at most that many associations per source (the host of the remote address), refused like `MaxAssociations`. Zero or negative: no limit (the default).
- `ServerOptions.IdleTimeout`: an established association whose peer sends nothing for that long is aborted. Zero or negative: no limit (the default).

### Documentation

LIMITS.md (without an `Authenticator`, one source can fill `MaxAssociations` with idle associations; the two new options), OBSERVABILITY.md (the server's metrics lane), TIMEOUT_AND_CLOSE.md (`Close` waits for a running callback; `Close` from a callback), RACE_NOTES.md, KNOWN_LIMITATIONS.md, API.md, TESTING.md (C1, C4, C5, C10, C11 rows), docs/upgrading.md (To v1.21.0), the documentation of `Client.Close`, `Client.Abort`, `Metrics`, `ObservationQueueOptions`, `ReportQueueOptions`, `InformationReportHandler`, `SetInformationReportInterceptor`; docs/api.

### Testing

Deterministic with gates and `testing/synctest`. Each of these fails at v1.20.0 and passes now:

- `TestServer_HeldMetricsHoldsNoAssociation` (`ObserveRequest`, `ObserveConnection` established: with `MaxAssociations` 2 and every call held, four peers in turn associate and are served), `TestServer_MetricsGoexitOnItsGoroutine`.
- `TestClose_SlowCallbackRunningDeliversTheQueue`, `TestClose_BlockedCallbackAbandonedAtTheBound`, `TestClose_FromTheCallbackDoesNotWaitForItself`, `TestClose_FromAnotherClientsCallback`.

New: `TestOnCallbackGoroutine` (also with `-gcflags=all=-l`), `TestRunAppNotInlined`, `TestServer_MaxAssociationsPerSource`, `TestServerOptions_MaxAssociationsPerSource`, `TestServer_IdleTimeout`, `TestServer_DroppedMetricsEvents` (`e2e`). Changed: `TestClose_RecvHookHeld_ReturnsAtContext`, `TestClose_LoggerHoldsReader_ReturnsAtContext` (`Close` returns at its context), `TestGoexit_ServerCallbacks` (a `Metrics` method that calls `runtime.Goexit` no longer ends the association), `TestServer_AssociationTimeout` (`e2e`); tests that read the server's metrics wait for its queue.

---

## v1.20.0

**Date:** 2026-12-05
**Previous release:** v1.19.0

Application logging and security events never run while a shared admission place is held, and a client's `Transport.Send` is bounded by the library (otfabric/engineering ADR-0021; CONC-R01 and CONC-R02). On the server, every log record and every `SecurityEvents` call runs on a goroutine of the server's own, and an association gives its `MaxAssociations` slot back before the application is told that it ended or was refused. On an `iso.Listener`, log records and `WithSecurityEvents` run on a goroutine of the listener's own, after the handshake place was given back, and a handshake goroutine that lingers past its deadline keeps no handshake place. Minor: defaults and goroutines change, with no option that restores the behaviour before (see Breaking and [docs/upgrading.md](docs/upgrading.md#to-v1200)). New `DialOptions.SendTimeout`, `ErrOutcomeUnknown`, `Server.DroppedSecurityEvents`, `ListenerStats.DroppedEvents`.

The policy pin is not moved in this release.

### Breaking

- **Every record of the server reaches the `slog.Handler` on a goroutine of the server**, in order, after the event; the handler's `Enabled`, `WithAttrs` and `WithGroup` are called there too. Before, the records of an association were written on its goroutine, with its `MaxAssociations` slot held. Those that do not fit (256 queued), or whose handler panics or calls `runtime.Goexit`, are counted in `Server.DroppedLogRecords`. Who notices: tests that read the log right after a request or an association ended.
- **`ServerOptions.SecurityEvents` is called on a goroutine of the server**, in order, after the event; before, synchronously on the association's goroutine, where a `runtime.Goexit` in it ended the association. One that calls `runtime.Goexit` now loses its event, counted in `Server.DroppedSecurityEvents`; a panic is logged as before.
- **An `iso.Listener` hands its log records (`WithLogger`) and `WithSecurityEvents` reports to the application on a goroutine of its own**, after the connection was closed and its handshake place given back; before, on the handshake goroutine, inside the opening. At most 256 wait; `ListenerStats.DroppedEvents` counts those dropped.
- **A lingering handshake goroutine keeps no handshake place.** At its deadline or at `Close` a connection whose opening has not ended gives its place back, however many goroutines linger; each keeps its peer's share (8 per peer). Before, at most 64 lingered and a further connection at its deadline kept its place until its goroutine returned. `ListenerStats.Lingering` is no longer capped at 64.
- **Each client `Transport.Send` is bounded by `DialOptions.SendTimeout`** (5 s by default) as well as the request's deadline, on a goroutine of its own; a write without a request deadline now has one. A Send that has not returned at its bound is abandoned and counted in `Client.CloseStats`, the association ends, and the request fails with an error matching `ErrOutcomeUnknown`, `ErrClosed` and `context.DeadlineExceeded`. `Close` and `Abort` send no PDU on an association that already ended.

### Consumers

go-iec61850, iec61850-explorer, iec61850ctl and go-mms-trace build unchanged (no API removed). Tests of them that read a server's log or security events right after the event must wait for them. A consumer that writes PDUs taking longer than 5 s sets `SendTimeout`.

### Added

- `DialOptions.SendTimeout`, `ErrOutcomeUnknown`.
- `Server.DroppedSecurityEvents`.
- `ListenerStats.DroppedEvents` (`transport/iso`).

### Changed

- An association gives its `MaxAssociations` slot back when it ends, and when its authentication is refused, before its records, `SecurityEvents`, `Metrics` and the `FileProvider`'s `Close` of its handles run.
- The bounded queues of the server and the listener share one implementation (`internal/lane`); the handler's `WithAttrs` and `WithGroup` are applied on the queue's goroutine.
- `ListenerStats.Lingering` counts lingering goroutines without a cap; the `maxLingering` bound is gone.

### Documentation

ERRORS.md (`ErrOutcomeUnknown`), OBSERVABILITY.md (the server's and the listener's lanes), RACE_NOTES.md (application callbacks), TIMEOUT_AND_CLOSE.md (listener, server; tested scenarios), KNOWN_LIMITATIONS.md, LIMITS.md, ARCHITECTURE.md, API.md, TESTING.md (C1, C5, C6, C10 rows), docs/upgrading.md (To v1.20.0), the documentation of `ServerOptions.Logger`, `ServerOptions.SecurityEvents`, `DialOptions.SendTimeout`, `ErrOutcomeUnknown`, `iso.WithLogger`, `iso.WithSecurityEvents`, `Listener`, `ListenerStats`; docs/api.

### Testing

Deterministic with gates and `testing/synctest`. Each of these fails at v1.19.0 and passes now:

- `TestServer_HeldEndOfAssociationCallbackHoldsNoSlot` (8 cases: a held log record of a refused or ended association, a held `SecurityEvents` and a held `Metrics` call; with `MaxAssociations` 1 the next peer associates meanwhile).
- `TestServer_SecurityEventsGoexitAndPanicOnTheirGoroutine`.
- `TestListener_LingeringKeepsNoHandshakePlace`, `TestListener_BlockedSecurityEventsHoldsNoPlace`, `TestListener_BlockedLogHandlerHoldsNoPlace` (`transport/iso`).
- `TestSend_HeldSendFailsAtSendTimeout`, `TestSend_HeldSendBoundsCloseAndAbort` (`Close`, `Abort`).

New for the new behaviour: `TestServer_HeldHandlerHoldsOnlyItsAssociation` (a request handler holds its own association only; `Shutdown` bounds and counts it), `TestSend_ReturnAtTheBoundNotAbandoned`, `TestSend_ExitAtTheBoundNotAbandoned`, `TestSend_HeldAssociationRequestFailsDial` (the association request's `Send` bounded in `Dial` and `NewClient`), `TestLane_*` (`internal/lane`), `TestServer_DroppedSecurityEvents` (`e2e`). Changed: `TestRequestWriteCarriesDeadline` (SendTimeout caps the write's deadline), `TestCloseBoundedByContextWhileWriteStalled` and `TestReaderExitClosesTransport` (the stalled request has no deadline), `TestGoexit_ServerCallbacks` (a `SecurityEvents` that calls `runtime.Goexit` no longer ends the association); tests that read the server's log or security events wait for its queues. Replaced: `TestListener_LingeringIsBounded`, `TestListener_BlockedSecurityEventsGivesBackItsPlaceAtTheDeadline`, `TestLogLane_*`.

---

## v1.19.0

**Date:** 2026-12-05
**Previous release:** v1.18.0

No application code on the client's reader in any configuration, and no shutdown that waits for application code, a `Transport` or a server's answer past a bound of the library's own (otfabric/engineering policy 1.10, ADR-0021; CONC-R01 and CONC-R02). This completes the isolation of v1.18.0 for the findings of the independent review of v1.18.0 (R1–R6, Q2, Q3, the residuals of MMS-1, MMS-7, MMS-8, MMS-9 and MMS-11). Minor: one method is deprecated and defaults change, with no option that restores the behaviour before (see Breaking and [docs/upgrading.md](docs/upgrading.md#to-v1190)). New `Client.WatchReports`, `Client.CloseStats`, `DialOptions.DrainTimeout` and `ConcludeTimeout`, `ServerOptions.DrainTimeout`, `Server.DroppedLogRecords`.

**Correction to v1.18.0.** Its release notes said "Bounded in every configuration now". That was not so, and v1.18.0 is not bounded in these cases: the `InformationReportInterceptor` ran on the reader, so one that blocked held every response, the Conclude-Response and `Client.Done`, also when `Close` was called from another goroutine; `ReportWait` bounded each report's wait, not the wait of a response, so a handler a little faster than `WaitTimeout` held a response for a whole burst of reports; `Close` and `Abort` called the application's `slog.Handler` for their own records on their goroutine, waited past their context for a reader held in a `Transport.Receive` that ignored its context and `Close`, and for a `Transport.Close` that did not return; with a context without a deadline, `Close` waited for a callback that started after it, and for a Conclude-Response the server never sent, without a bound; observations and reports queued behind a held callback stayed queued after `Close` returned, uncounted; abandoned `FlushObservations` calls filled the observation queue with markers; the restart after a callback's `runtime.Goexit` called the logger on the goroutine that ended, and on the report lane before the restart; `Server.Shutdown` called its logger synchronously, and called from a server callback with a context other than its own waited for itself until that context ended; the accept loop's retry record called the logger on the accept loop; a panic value made by `errors.Join` was rendered by calling the `Error` method of each error it joins, which may be the application's (MMS-9). Each case is fixed below and pinned by a test that fails at v1.18.0; KNOWN_LIMITATIONS.md on `main` listed them until this release.

The policy pin is not moved in this release: it waits for the independent review of v1.19.0 (ADR-0021, Decision 6).

### Breaking

No exported identifier is removed or changed (gorelease: compatible). `SetInformationReportInterceptor` and `InformationReportInterceptor` are deprecated. These behaviours change, each without an option, value or zero value that restores the behaviour of v1.18.0, since each would restore application code on the reader or a wait without a library bound:

- **The interceptor runs on the report delivery goroutine**, right before the handler, and is no longer ordered against the response read after its report. Reports whose order against a response matters go to a `ReportWatch` (`Client.WatchReports`): the reader matches them by variable name before it reads the next PDU and runs no application code, so a report the server sends before the response to a request is in a watch opened before the request when the request returns. IEC 61850-8-1:2011 gives a negative control response that order: "an AdditionalCause diagnostic ... followed by a MMS Write.response+ that contains an AccessResult indicating failure" (20.8.5 Operate; the same for 20.6.5 SelectWithValue, 20.7.5 Cancel and 20.10.2.4 TimeActivatedOperate; the AdditionalCause is the InformationReport of the VMD variable LastApplError, 20.11). Who notices: applications that used the interceptor for that order. Migration: open a watch on `LastApplError` before the control write and receive from it without waiting after the write returned; receive a CommandTermination (20.9.2), which comes after the response, from a watch on the control's `Oper` variable with a context ([docs/upgrading.md](docs/upgrading.md#to-v1190)).
- **`ReportWait` bounds the wait of a response**: the waits for room before one response add up to at most `WaitTimeout`; the budget is renewed when the reader reads a PDU that is not unconfirmed. Who notices: applications whose handler is a little faster than `WaitTimeout` and that relied on losing no report in a burst.
- **`Close` and `Abort` drain within a library bound.** They wait for the reader and the report and observation delivery goroutines within their context and at most `DialOptions.DrainTimeout` (5 s by default; zero or negative means the default), also with `context.Background()`. The reports queued when they start are taken out at once and counted; `Abort` discards the optional observations at once; past the bound what is queued is discarded at once, its payload released, and application code still running, a reader in `Transport.Receive` and a `Transport.Close` still running are abandoned. `Client.CloseStats` accounts both. Their own records go through the observation queue. Who notices: applications that expected `Close(context.Background())` to wait for a slow `ConnectionClosed` observer, `RawHook` or log handler. Migration: read `CloseStats`; raise `DrainTimeout` where a callback legitimately needs longer.
- **`Close` waits for the Conclude-Response at most `DialOptions.ConcludeTimeout`** (5 s by default), whatever its context; then it closes the transport and returns an error matching `context.DeadlineExceeded`. Who notices: applications whose servers answer the Conclude after more than 5 s (raise `ConcludeTimeout`).
- **`Server.Shutdown` waits at most `ServerOptions.DrainTimeout`** (5 s by default) for requests in progress, the listeners' `Close` and `Serve`, also with `context.Background()`, and then returns `context.DeadlineExceeded`, counting what it abandoned in `Server.Abandoned`. Called from a server callback with a context other than its own, it returns at that bound. Who notices: servers whose requests take longer than 5 s to finish during `Shutdown` (raise `ServerOptions.DrainTimeout`).
- **The server's records of the accept loop, the join of `ListenAndServe` and `Shutdown` reach the `slog.Handler` on a goroutine of the server**, after the event; those it cannot hand over (256 queued; a panic or `runtime.Goexit` of the handler) are counted in `Server.DroppedLogRecords`. Who notices: tests that read the log right after `Shutdown` returned.

### Consumers

Assessed at their `main` on 2026-12-04, each on go-mms v1.18.0:

- **go-iec61850** (`46d4677`): sets the interceptor for the control model (`report.go:1823`, `control_termination.go:151`): the LastApplError before a negative control response and the CommandTermination. With v1.19.0 that interceptor would run on the delivery goroutine, and a control write could return before its LastApplError was seen. It must move to `WatchReports` before it requires v1.19.0: a watch on LastApplError opened before each control write and drained after it, matched on CntrlObj and ctlNum on the caller's goroutine, and a watch on the control's Oper for `OperateWait`. Its `Server.Shutdown` calls go-mms's, which now returns within `DrainTimeout`; its own `Close` already bounds the Conclude at 5 s. Bumped in its own release with that change.
- **iec61850-explorer** (`ec8c352`): uses `FlushObservations` through go-iec61850 (`internal/engine/engine.go:346`), whose meaning is kept (a completion barrier), and calls `Server.Shutdown(context.Background())` in its simulated and demo IEDs, which now returns within 5 s. No change needed beyond the bump, after go-iec61850's.
- **iec61850ctl** (`39b4ddd`) and **go-mms-trace** (`69b830f`): call none of the changed APIs directly. No change needed beyond the bump.

### Added

- `Client.WatchReports`, `ReportWatchOptions`, `ReportWatch` (`Reports`, `Dropped`, `Close`): InformationReports matched by variable name on the reader, without application code.
- `Client.CloseStats` and `CloseStats{DiscardedObservations, DiscardedReports, Abandoned, Running}`.
- `DialOptions.DrainTimeout`, `DialOptions.ConcludeTimeout`, `ServerOptions.DrainTimeout`.
- `Server.DroppedLogRecords`.

### Changed

- `FlushObservations` is a completion barrier on sequence numbers: it takes no place in the observation queue, and a call whose context ends leaves nothing behind (R1).
- The records of `Close`, `Abort`, the release, the abandoned-request timer and the writer go through the observation queue; `Close` and `Abort` hold a place for their own record, which carries `abandoned_callback` (R2).
- `Close` and `Abort` close the transport before they wait, and wait for a reader in `Transport.Receive` and for `Transport.Close` only within their bound (R3); they take queued observations and reports out at once and count them (R4); every exit path ends the observation lane (R5).
- After a callback's `runtime.Goexit`, the observation and report delivery goroutines restart first and queue the record; the goroutine that ends calls no handler (R6).
- The value of a panic made by `errors.Join` is rendered as the renderings of the errors it joins, one per line, each by the rules of v1.18.0 (an application's error by its type); its own `Error` method, which calls theirs, is not called. Of the `errors` and `fmt` packages only the types of `errors.New`, `errors.Join` and `fmt.Errorf` are trusted (MMS-9).
- A callback that does not return normally is logged on the goroutine it ran on (the request's, or a delivery goroutine), as before, never on the reader; the reader, `Close`, `Abort` and the client's timers queue their records.

### Deprecated

- `Client.SetInformationReportInterceptor`, `InformationReportInterceptor`: use `Client.WatchReports` for reports ordered against a response, `Client.OnInformationReport` for the rest.

### Documentation

KNOWN_LIMITATIONS.md (application code on the client's reader; report queue order), TIMEOUT_AND_CLOSE.md (client and server shutdown; tested scenarios), RACE_NOTES.md (concurrency model; application callbacks), TESTING.md (C1–C12 rows), OBSERVABILITY.md (logging of the reader, `Close`, `Abort` and the server's shared goroutines), LIMITS.md, API.md, docs/upgrading.md (To v1.19.0, with the LastApplError example), the documentation of `ObservationQueueOptions` (its contradictions on the ConnectionClosed observation and on Close removed: MMS-11), `ObservationStats`, `ReportQueueOptions`, `ReportWait`, `Close`, `Abort`, `Shutdown`, `ServerOptions.Logger`; docs/api.

### Testing

Deterministic with gates and `testing/synctest`; a hang is detected by a fake-time bound. Each of these fails at v1.18.0 and passes now (run against v1.18.0 with the same tests):

- R1: `TestFlushObservations_BoundedBehindHeldCallback`, `TestReviewR1_FlushMarkersBoundedByCapacity`.
- R2: `TestCloseAbort_LogHandlerHeldAtTheirRecord`, `TestReviewR2_EndLogDoesNotHoldCloseAbortShutdown` (`Close`, `Abort`, `Shutdown`).
- R3: `TestClose_ReaderHeldInTransport_ReturnsAtContext`, `TestReviewR3_CustomTransportBoundedByClose`.
- R4: `TestClose_DiscardsQueuedObservationsAtOnce`, `TestClose_DiscardsQueuedReportsAtOnce`, `TestReviewR4_CloseAccountsAndReclaimsQueuedObservations`.
- R5: `TestClose_HandlerRunning_StillBoundsObservations`, `TestReviewR5_EarlyReturnStillEndsObservationLane`.
- R6: `TestObservationQueue_GoexitRecordQueued`, `TestReportDelivery_GoexitRecordDoesNotStopDelivery`, `TestReviewR6_GoexitRecoveryDoesNotPileUpWorkers`, `TestReviewR6_ReportGoexitLoggerDoesNotHoldClose`.
- Q2: `TestInterceptor_HeldHoldsNoResponse`, `TestReviewQ2_InterceptorHoldsNoUnrelatedResponse`.
- Q3: `TestReviewQ3_CloseBoundedWithoutDeadline`; the Conclude: `TestClose_UnansweredConcludeBoundedWithoutDeadline`.
- MMS-9, joined panic value: `TestGuard_JoinedPanicValueNotCalled`, `internal/panicval` `TestString_WrappedApplicationErrorNotCalled` (an error whose `Error` panics and whose `Unwrap` blocks, joined by `errors.Join`).
- MMS-7: `TestReviewMMS7_ReportWaitBoundsTheResponseNotOnlyEachReport`. MMS-8: `TestReviewMMS8_ShutdownFromCallbackWithoutItsContext`.

The `TestReview*` tests are those of the independent review, applied unchanged. New for the new behaviour: `TestWatchReports_LastApplErrorBeforeNegativeResponse` (IEC 61850-8-1 20.8.5 order kept while the handler and the interceptor are held), `TestWatchReports_ReportAfterResponse`, `TestWatchReports_FullDropsNewest`, `TestWatchReports_ListNameNotMatched`, `TestWatchReports_EndAndInvalid`, `TestClose_GracefulDrain`, `TestClose_DrainTimeoutBoundsBackgroundContext`, `TestClose_TransportCloseHeld`, `TestClose_HandlerStartedLateAbandonedAtBound`, `TestClose_ConcludeTimeout`, `TestAbort_AccountsDiscardedAndAbandoned`, `TestFlushObservations_WaitersReleased`, `TestMetricsPanic_LoggedOnTheRequestGoroutine` (a failed `Metrics.ObserveRequest` is logged on the request's goroutine and queues nothing, so a `Close` right after it drains; a queued record made `TestMetricsNotReturningNormally` lose observations in a CI run of this PR), `TestClose_ExpiredContextClosesTransport` (with its context ended, `Close` and `Abort` start the transport's `Close` and return without waiting for it; `TestCloseBoundedByContextWhileWriteStalled` now waits for the closed transport instead of expecting it before `Close` returns), `TestObsQueue_*`, `TestLogLane_*`, `TestReportInterceptorOnDeliveryGoroutine` (replaces `TestReportInterceptorBeforeQueue` and `TestReportInterceptorBeforeResponse`, whose order is gone); `e2e`: `TestClient_WatchReports`, `TestClient_CloseStats`, `TestServer_Shutdown_DrainTimeout`, `TestServer_DroppedLogRecords`; `interop`: `TestClient_WatchReports` (list-of-variables reports of each peer stack reach the watch, named-list reports the handler). `TestAccountedHandler` is removed with the synchronous log accounting it tested.

---

## v1.18.0

**Date:** 2026-12-04
**Previous release:** v1.17.0

Callback isolation by default (otfabric/engineering policy 1.10, ADR-0021; CONC-R01 and CONC-R02). The report queue, the observation queue and a finite `ServeJoinTimeout`, opt-in in v1.17.0, are now the defaults, and no option, value or zero value turns them off (minor, see Breaking and [docs/upgrading.md](docs/upgrading.md#to-v1180)). A full report queue announces its losses to the handler (`InformationReportIndication.LostBefore`) and in `Client.ReportStats`; `ReportWait` is bounded. New `Client.FlushObservations` and `Server.Abandoned`.

Bounded in every configuration now: the parts of MMS-1, MMS-6 and MMS-9 (the reader's logging) that v1.17.0 bounded with `ObservationQueue`, MMS-7 (the report handler and `ReportWait`), and MMS-2 and MMS-5 for `ListenAndServe`. The `InformationReportInterceptor` stays on the reader by design: it orders reports against responses (IEC 61850-8-1, 20.11); it is documented as such and pinned by `TestReportInterceptorBeforeResponse`.

The policy pin is not moved in this release: it waits for the independent review of ADR-0021 (Decision 6).

### Breaking

No exported identifier is removed or changed (gorelease: compatible, v1.18.0). Four defaults change. None has an option that restores the behaviour of v1.17.0: each would put application code back on the client's reader, which every response of the client needs, or let `ListenAndServe` wait without a bound.

- **The `InformationReportHandler` always runs on the report delivery goroutine.** v1.17.0, with `ReportQueue.Length` zero (the default), called it on the reader: a handler that blocked held every response, the Conclude-Response of `Close` and `Client.Done`. Now `Length` zero or negative means 1024. Who notices: an application that relied on its handler having run before the response read after the report (use `SetInformationReportInterceptor`, which stays on the reader); an application that calls `Close` from the handler, which now completes instead of ending at its context.
- **A full report queue loses reports and announces them.** The next delivered report carries the number lost right before it in `LostBefore`; `ReportStats().Lost` counts them, readable while the handler blocks; a `ReportDropObserver` gets one event per report on the observation goroutine (v1.17.0: on the reader, without a queue); the first loss of an overflow episode is logged at Warn (`mms: report queue full, reports lost`). This local loss is distinct from a server's BufOvfl. Who notices: an application whose handler is slower than its server for longer than the queue holds. Before, the same application held the client's responses instead. What to do: check `LostBefore` and resynchronise (example in [docs/upgrading.md](docs/upgrading.md#to-v1180); IEC 61850-7-2, 17.2 and 17.3); size `Length` from LIMITS.md.
- **`ReportWait` is bounded.** The reader waits at most `ReportQueue.WaitTimeout` (new, 1 s by default; zero or negative means the default) for room, and after a wait that expired does not wait again until the handler has taken a report out; a report that finds no room is then lost as with `ReportDropNewest`, and announced. v1.17.0 waited without a bound, holding every response. Who notices: applications that chose `ReportWait` so that no report is lost.
- **The observation queue is on whenever a `RawHook`, `Metrics` or `Logger` is set.** `ObservationQueue.Length` zero or negative means 1024. The `RawHook` in both directions, the ConnectionClosed observation, the `ReportDropObserver` and the reader's log records are delivered on one goroutine of the client, after the event, in order; a full queue (1024 entries or 4 MiB of payload) drops, counted in `ObservationStats.Dropped`. Who notices: capture tools that read what their `RawHook` recorded right after an operation returned, or attribute a PDU to the operation running when the hook was called (call `Client.FlushObservations` first); applications that expect the ConnectionClosed observation before `Close` returns; applications that logged the reader's Debug records (set `ObservationQueue.LogLevel` to `slog.LevelDebug`).
- **`ServeJoinTimeout` zero or negative means 5 s.** `ListenAndServe` returns at most that long after its accept loop stopped; a `Serve` goroutine still inside a callback is abandoned, logged, counted in the new `Server.Abandoned`, and keeps its `MaxAssociations` slot until the callback returns, so abandoned goroutines stay at most `MaxAssociations` however often `ListenAndServe` starts again. v1.17.0 waited for every one by default. Who notices: servers whose callbacks need longer than 5 s after `Shutdown` (raise `ServeJoinTimeout`; there is no unbounded value).

### Consumers

Assessed at their `main` on 2026-12-04:

- **go-iec61850** (go-mms v1.17.0): sets the interceptor (control model, stays on the reader) and the report handler, which now runs on the delivery goroutine; its `OverflowBlock` then holds that goroutine, not the reader. Its documentation of `DialOptions.MMS` describes the v1.17.0 default and needs updating; it should map `LostBefore` to its subscribers. Bumped in its own release.
- **iec61850-explorer** (go-mms v1.16.0): its wire recorder (`internal/engine/wire.go`) attributes a PDU to the operation active when the `RawHook` is called. With the queue always on, it must call `FlushObservations` (through go-iec61850's `Client.MMS()`) before it commits an operation's units. Bumped in its own PR with that change.
- **go-mms-trace** and **iec61850ctl** (go-mms v1.16.0): set no client option of go-mms directly. iec61850ctl serves with `ListenAndServe`, which now returns within 5 s of its context ending. No change needed beyond the bump.

### Added

- `InformationReportIndication.LostBefore`: the number of reports lost by the report queue right before this one.
- `Client.ReportStats` and `ReportStats{Delivered, Lost, Discarded, Queued}`.
- `ReportQueueOptions.WaitTimeout`: the bound of a `ReportWait` wait.
- `ReportQueueFull.String`.
- `Client.FlushObservations(ctx)`: waits until the observations queued before the call are delivered.
- `Server.Abandoned`: the `Serve` goroutines `ListenAndServe` stopped waiting for.

### Changed

- The report and observation queues also hold at most max(4 MiB, Length × 4 KiB) of PDU octets.
- The `RawHook` observations of the release that `Close` makes after the Conclude are delivered, before the ConnectionClosed observation; v1.17.0 dropped them with `ObservationQueue`.
- A `RawHook` that calls `runtime.Goexit` ends only the observation goroutine, which is restarted, and the association goes on.

### Documentation

KNOWN_LIMITATIONS.md (report loss under saturation and the recovery of IEC 61850 clients; application code on the client's reader), LIMITS.md (sizing of the report queue: libiec61850 65536 octets per buffered RCB, go-iec61850 1000 entries), RACE_NOTES.md, TESTING.md (C1–C12 rows), TIMEOUT_AND_CLOSE.md, OBSERVABILITY.md, API.md, docs/upgrading.md, the documentation of `DialOptions`, `ReportQueueOptions`, `ObservationQueueOptions`, `RawHook`, `OnInformationReport`, `SetInformationReportInterceptor`, `ServerOptions.ServeJoinTimeout`, `ListenAndServe`; docs/api.

### Testing

Deterministic with gates and `testing/synctest`. With the default options, each of these fails at v1.17.0 and passes now (shown by running equivalent tests against v1.17.0):

- C1: `TestDefault_BlockedReportHandlerHoldsNoResponse`, `TestClose_RecvHookHeld_ReturnsAtContext`, `TestRawHookSend_HeldHookHoldsOnlyItsRequest`.
- C1, C6: `TestReportWait_Bounded`.
- C4: `TestReportHandlerEndsAssociation/Close`.
- C8, C11: `TestClose_ObserverHeld_ReturnsAtContext`; logging: `TestClose_LoggerHoldsReader_ReturnsAtContext`.
- C10: `TestGoexit_ClientCallbacks/RawHook_on_the_observation_goroutine`.
- C11: `TestDefault_ListenAndServeJoinBounded`.
- C12: `TestDefault_ObservationQueueOn`.

New for the new behaviour: C5 `TestReportQueue_LossAnnounced`, `TestReportQueue_DropOldestCarriesTheAnnouncement`, `TestReportQueue_ByteBudget`, `TestObservationQueue_ByteBudget`, `TestReportQueue_OverflowLoggedOncePerEpisode`, `TestReportStats_Discarded`, `TestClient_ReportQueueOverflow` (`e2e`, overflow observed while the handler blocks); `TestReportWait_RoomWithinTheWait`; C6 `TestListenAndServe_RepeatedAbandonedBounded`, `TestRepeatedClose_HeldCallbacks_NoPileUp`, `TestRepeatedDialClose_NoGoroutineLeft`; C4 `TestFlushObservations_FromCallback`; `TestFlushObservations`, `TestDefault_NegativeLengthsMeanTheDefault`, `TestReportQueueFull_String`, `TestObservationQueue_ReleaseObservedBeforeClosed`. `TestReportInlineDefault` is removed: the default it pinned is gone.

`TestObservationQueue_LogRecordsKeepClientAttributes` waits until the server has registered the association before it aborts it; it could find none. `TestListenerTLSCallbackNotReturningNormally` (`transport/iso`) waits for the listener's log record, which is written after the connection is closed. The release runs of 2026-12-04 failed on each of them.

---

## v1.17.0

**Date:** 2026-12-04
**Previous release:** v1.16.0

Callback isolation (otfabric/engineering policy 1.8, CONC-R01 and CONC-R02, `audit/reviews/policy-1.8/go-mms.md`). New options let a client run its observational callbacks off the reader goroutine and bound how long `ListenAndServe` waits for callbacks that do not return (minor). `Shutdown` called from a handler with its own context no longer waits for itself. `ListenAndServe` backs off after temporary accept errors. File handles are closed outside the association's lock at its end. Panic values are logged without calling their methods. A race in `Client.Close` without `Metrics` is fixed. No default changes.

Fixed in every configuration: MMS-8 (server), MMS-10, MMS-11, and of MMS-9 the panic values and the accept loop. Bounded by an opt-in option: the remaining parts of MMS-1 and MMS-6 and the reader's logging (MMS-9) with `ObservationQueue`, MMS-7 with `ReportQueue` and `ObservationQueue`, MMS-2 and MMS-5 for `ListenAndServe` with `ServeJoinTimeout`.

The defaults stay as they were, for compatibility on v1: the safe configuration is opt-in (see [KNOWN_LIMITATIONS.md](KNOWN_LIMITATIONS.md)). Because a default configuration still runs application code on the client's reader and `ListenAndServe` still waits for every `Serve` goroutine by default, the repository stays on policy 1.7. Whether the defaults change, which would be a minor release under "### Breaking", is not decided here.

### Added

- `DialOptions.ObservationQueue` (`ObservationQueueOptions{Length, LogLevel}`): with a positive `Length`, the client delivers the `RawHook` in both directions, the ConnectionClosed observation of `Metrics`, the `ReportDropObserver` and the records its reader logs through one bounded queue that one goroutine of the client drains in order. A callback that blocks then holds neither the reader (the responses, the Conclude-Response, `Client.Done`) nor the goroutine that wrote a PDU, nor `Close` or `Abort` past their context. A full queue drops, counted; the ConnectionClosed observation has a place of its own, is delivered after `Done` is closed and is the last one (the send-side `RawHook` observation of a PDU written while the reader ran is delivered before it; the `RawHook` observations of the release that `Close` makes after the Conclude are dropped, counted). The reader decides the level of its records itself (`LogLevel`, Info by default) and never calls the application's `slog.Handler`. A callback that calls `runtime.Goexit` ends only the delivery goroutine, which is restarted. The zero value keeps the synchronous calls.
- `Client.ObservationStats` and `ObservationStats{Delivered, Dropped, Exited, Anomalies}`: the counts of the observation queue, and the PDUs the reader could not use (an unexpected kind, an unknown invoke ID, a malformed PDU, an undeliverable InformationReport), counted with or without a queue.
- `ServerOptions.ServeJoinTimeout`: when positive, `ListenAndServe` waits at most that long, once its accept loop has stopped, for the `Serve` goroutines it started. One still inside a callback is counted as abandoned and logged (`mms: ListenAndServe stopped waiting for connections inside application code`); it keeps its `MaxAssociations` slot until the callback returns, and no further callback is called for it. Zero, the default, waits for every one, as before.

### Fixed

- **`Shutdown` from a server callback with the callback's context.** A handler, `Variable`, provider or `Authorizer` that called `Shutdown` waited for its own request until the context ended, which for the callback's own context was never. `Shutdown` now recognises the association of a context it was given by a callback: it waits for the other associations as before, then aborts the caller's association (its request gets no response) and returns. With another context it still waits for its own request until that context ends (documented).
- **`ListenAndServe` and temporary accept errors.** A `TransportListener` that returned temporary errors made `ListenAndServe` retry at once and log every error. It now waits 5 ms, doubling up to 1 s, after each temporary error, starts again after a successful `Accept`, and logs at most one line per second with the number of errors not logged (`suppressed`). An error matching `net.ErrClosed` ends `ListenAndServe` also when it reports itself as temporary.
- **`iso.Listener.Accept` after `Close` during a backoff.** Closed while its accept loop waited after a temporary error of the `net.Listener`, the listener reported that temporary error from `Accept` for good; it now reports a closed listener (`net.ErrClosed`), so `ListenAndServe` returns.
- **File handles at the end of an association (MMS-10).** The `FileProvider.Close` calls for the handles still open ran with the association's file table locked. The handles are now taken out first and closed with no lock held. A `Close` that called `runtime.Goexit` left the remaining handles open and the association listed in `Server.Connections`; the others are now closed and the association is unregistered.
- **Panic values (MMS-9).** The value of a callback that panicked was formatted with its `String`, `Error` or `LogValue` method when logged and in the error that reports it, which is application code (it could block or panic again). Strings, numbers, booleans and errors of the Go runtime and the standard `errors` and `fmt` packages are rendered as before; any other value is rendered by its type (`panic value of type *app.T`). The same holds in `transport/iso` for the connection authorizer, `WithSecurityEvents` and the handshake callbacks.
- **`Client.Close` without `Metrics`.** When `Close`'s context ended while the reader was ending, `Close` could take the reader's ConnectionClosed observation, a no-op without `Metrics`, for application code, stop waiting for it and return before `Done` was closed (`TestCloseWithTimeout` failed now and then under `-race`). The reader's exit now runs application code only when a `Metrics` is set, and is otherwise always joined.

### Documentation

- RACE_NOTES.md: a table of every callback, its goroutine, what it may call, its context, what happens when capacity is exhausted and what `Close`, `Abort` and `Shutdown` wait for and abandon. KNOWN_LIMITATIONS.md: which application code runs on shared goroutines by default and the options that bound it. TESTING.md: the C1–C12 rows and their tests. TIMEOUT_AND_CLOSE.md, OBSERVABILITY.md (the reader's logging, the raw hook, the new log lines and fields), API.md, docs/upgrading.md, the documentation of `RawHook`, `DialOptions`, `ServerOptions`, `Shutdown`, `ListenAndServe`, `iso.Listener.Accept`; docs/api.

### Testing

Regression tests for the rows of otfabric/engineering `standards/concurrency.md`, deterministic with gates and `testing/synctest`. Each fails without the change it covers (shown by reverting it):

- C11: `TestClose_NoMetrics_ReaderExitIsLibraryWork`.
- C1, C10: `TestFileCloseAtEnd_NotUnderTableLock`, `TestFileCloseAtEnd_GoexitClosesTheRest`.
- C10: `TestCallbackPanicValue_NotFormatted`; `internal/panicval`.
- C4: `TestShutdown_FromHandlerWithItsContext`.
- C11, C7: `TestListenAndServe_ServeJoinTimeout`; `TestListenAndServe_ServeJoinTimeout_ConnectionsEnded` (nothing abandoned when the connections have ended).
- `TestListenAndServe_TemporaryErrorsBackOff`, `TestListenAndServe_ClosedDuringBackoff`, `TestListenAndServe_ClosedTemporaryIsTerminal`, `TestListenAndServe_ListenerClosedDuringBackoff` (`transport/iso`).
- With `ObservationQueue`, each fails when the queue delivers synchronously: C1 `TestObservationQueue_HeldRawHookHoldsNoResponse` (both directions), C8 `TestObservationQueue_HeldDropObserver`, `TestObservationQueue_HeldClosedObserver`, logging `TestObservationQueue_HeldLogHandler` (`Enabled` and `Handle`), C5 `TestObservationQueue_FullDropsCounted`. Also C2/C3 `TestObservationQueue_RawHookCallsClient`, C4 `TestObservationQueue_CloseFromRawHook`, C10 `TestObservationQueue_GoexitAndPanic`, `TestObservationQueue_PanickingLogHandler`, `TestObservationQueue_ClosedObservationHasItsPlace`, `TestObservationQueue_LogLevel`, `TestObservationQueue_LogRecordsKeepClientAttributes`, `TestObservationQueue_ReleaseAfterReaderDropped`, `TestObservationQueue_SendObservedWhenReaderEndsFirst`, `TestObservationQueue_ReleaseWriteDroppedWhileQueueRuns`, `TestObservationQueue_SendGoexitGivesUpItsPlace`, `TestSendReject_FailureLoggedOnReaderLogger`; `TestClient_ObservationQueue` (`e2e`).
- `TestRobustness_HalfCloseMidPDU` (`e2e`) failed now and then with `proxy cut 0 responses`: its proxy counted the cut after half-closing the connection, and the test could read the count once the requests had ended, before the proxy counted. The proxy now counts first.

---

## v1.16.0

**Date:** 2026-12-04
**Previous release:** v1.15.0

`iso.Listener` admission: IPv6 peers share the handshake places of their /64, and a connection holds its handshake place for at most the handshake deadline, application code included; `iso.Listener.Close` no longer waits for application code on a handshake goroutine. New `ListenerStats.TimedOut` and `ListenerStats.Lingering` (minor). Three behaviours change (see Breaking and [docs/upgrading.md](docs/upgrading.md#to-v1160)).

Closed: MMS-3 (GHSA-ch8g-43r6-prr8), completed by this release; MMS-2 for `iso.Listener.Close`.

Open: MMS-2 for `ListenAndServe`, which still waits for `Serve` goroutines inside a handler; the parts of MMS-1 and MMS-6 assigned to a later minor release; MMS-5 and MMS-7 to MMS-11. The repository stays on policy 1.7.

### Breaking

No exported identifier is removed or changed (gorelease: compatible, v1.16.0). Three behaviours of `iso.Listener` change. None has an option that restores the old behaviour: each would let one peer, or one blocked callback, take the listener's handshake places again.

- **IPv6 peers share the handshake places of their /64.** One peer holds at most 8 of the 64 handshake places; v1.15.0 counted each IPv6 address as a peer of its own, so one host, which can take any address of its /64, could hold every place. Now an IPv6 address counts under its /64 (RFC 4291 section 2.5.1: interface identifiers are 64 bits long), an IPv4 address (IPv4-mapped IPv6 included) on its own. Clients behind one IPv6 /64 share 8 places; link-local clients of one link share fe80::/64.
- **A connection holds its handshake place for at most the handshake deadline, application code included.** At the deadline (`WithHandshakeTimeout`, 10 s by default) the listener closes a connection whose opening has not ended and gives its handshake place back, even while a connection authorizer, a `tls.Config` callback or `WithSecurityEvents` still runs on its goroutine; v1.15.0 kept the place until the callback returned. What the callback returns later is discarded: a late accept of the authorizer is refused as before (`ErrDecisionEnded`), and a handshake that completes is closed. The goroutine lingers until the callback returns, counted in `ListenerStats.Lingering`, and keeps its peer's share. At most 64 goroutines linger: while all do, a further connection at its deadline keeps its place until its goroutine returns, so goroutines stay bounded. The report of a failed opening to `WithSecurityEvents` is now part of the opening.
- **`iso.Listener.Close` does not wait for application code on a handshake goroutine.** It ends every opening as the deadline does (the connection is closed, the place given back) and returns without waiting for a goroutine whose opening had not ended. Such a goroutine may still run a callback, and then report to `WithSecurityEvents` and log, after `Close` returned; `Lingering` counts it until it returns. `Server.Shutdown` and `ListenAndServe` therefore no longer wait for a blocked connection authorizer or `tls.Config` callback either.

### Added

- `ListenerStats.TimedOut`: connections whose opening had not ended at the handshake deadline. `ListenerStats.Lingering`: handshake goroutines still running after their opening ended at its deadline or at `Close`.

### Documentation

- KNOWN_LIMITATIONS.md: the handshake places of a listener (what a peer is, what remains for sources with many peers, the bound on lingering goroutines); the waits for application code that remain. LIMITS.md: the peer, the time a place is held, the lingering bound. TIMEOUT_AND_CLOSE.md, TESTING.md (rows L12, L15), ARCHITECTURE.md, SECURITY.md, API.md, the documentation of `Listener`, `Listener.Close`, `WithConnectionAuthorizer`, `WithSecurityEvents`, `WithHandshakeTimeout`; docs/api. New docs/upgrading.md.

### Testing

Policy 1.8 regression tests (otfabric/engineering `standards/concurrency.md` rows), deterministic with `testing/synctest`, no sleeps outside the bubble's clock; each fails at v1.15.0:

- C5: `TestListener_IPv6PeersShareTheir64`: with 8 addresses of one /64 handshaking, a ninth address of it is refused at once while another /64 and IPv4 peers handshake. `TestPeerPrefix`: the peer of IPv4, IPv4-mapped, global and link-local IPv6 addresses.
- C5, C11: `TestListener_BlockedAuthorizerGivesBackItsPlaceAtTheDeadline`, `TestListener_BlockedTLSCallbackGivesBackItsPlaceAtTheDeadline` (`GetConfigForClient`), `TestListener_BlockedSecurityEventsGivesBackItsPlaceAtTheDeadline`: with the places held by callbacks that ignore their context, the deadline closes the connections and gives every place back, a new connection opens and reaches `Accept` meanwhile, and the late result is discarded.
- C5: `TestListener_LingeringIsBounded` (64 lingering; a further connection at its deadline keeps its place until its goroutine returns or `Close`; new connections are refused at the bound), `TestListener_LingeringKeepsThePeerShare`.
- C5: `TestListener_AdmittedGivesBackThePeerShare`: a handshaken connection waiting for `Accept` gives its peer's share back with its handshake place, as in v1.15.0.
- C11: `TestListener_CloseDoesNotWaitForABlockedAuthorizer`; `TestServerShutdown_ConnectionAuthorizerHeld` now expects `Shutdown` to return nil and `ListenAndServe` to return while the authorizer is held.
- `TestListener_DeadlineAfterHandshake` is unchanged: a handshake that completes after its deadline is closed and reported.

---

## v1.15.0

**Date:** 2026-12-04
**Previous release:** v1.14.0

Policy 1.8 P0 fixes (otfabric/engineering `audit/reviews/policy-1.8/go-mms.md`), including one security fix. `iso.Listener` refuses connections beyond its handshake capacity at once instead of waiting, limits the handshakes of one IP address, and counts handshaken connections waiting for `Accept` apart. `Client.Close`, `Client.Abort` and `Server.Shutdown` are bounded by their context whatever application code does, no `Variable` or provider is called after `Shutdown` returned or `ServerConn.Abort` was called, and `Abort` or `Close` from the send-side `RawHook` no longer deadlocks. New `Listener.Stats` and `ListenerStats` (minor). This release also contains the changes prepared as v1.14.1, which was not published.

Closed: MMS-3 (GHSA-ch8g-43r6-prr8), MMS-1 (the bounded join), MMS-2 (for `Server.Shutdown`), MMS-4 and MMS-6 (the deadlock).

Open: the parts the review assigns to a later minor release, namely reporting `ConnectionClosed` only after the reader ended (MMS-1), an `iso.Listener.Close` that no longer waits for a handshake goroutine inside application code (MMS-2), and a bounded delivery lane for `RawHook` (MMS-6); MMS-5 and MMS-7 to MMS-11. The repository stays on policy 1.7.

### Security

- **Silent connections no longer stop the listener from accepting (MMS-3, GHSA-ch8g-43r6-prr8).** The 64 handshake places were taken when TCP accepted a connection, before TLS, COTP and the connection authorizer, and the accept loop waited for a free place: 64 connections that sent nothing kept every other peer from associating until their handshake deadline, and a handshaken connection that waited for `Accept` kept its place too. Now:
  - a connection beyond the 64 handshake places is closed as soon as it is accepted and counted, and the accept loop goes on;
  - one IP address holds at most 8 handshake places, and its further connections are closed at once and counted, so one peer cannot take up the listener;
  - a handshaken connection gives its handshake place back and waits for `Accept` in one of 64 admitted places, counted apart; one beyond them is closed and counted;
  - each handshake place is still held for at most the handshake deadline (`WithHandshakeTimeout`, 10 s by default), which starts when the connection is accepted.

### Fixed

- **`Client.Close` and `Client.Abort` wait for the reader only within their context (MMS-1).** They waited for the reader goroutine without a bound: a `Metrics.ObserveConnection`, a receive-side `RawHook`, a `ReportDropObserver` or the `slog.Handler` of `DialOptions.Logger` that blocked on the reader made `Close` never return, although its documentation said that a done context ends the wait. The client now accounts the application code that the reader and the report delivery goroutine run. `Close` and `Abort` never wait for application code that was already running when they were called (it may be the caller, directly or through a goroutine it waits for; no goroutine identity is used), wait for callbacks that start afterwards (the `ConnectionClosed` observation) within their context, and past it close the transport and still join the reader unless it runs application code. An abandoned callback stays accounted until it returns, and the `mms: closed` and `mms: aborted` log lines then carry `abandoned_callback`. This replaces the single counter of running report callbacks: a `Close` from another goroutine while a queued report handler runs now joins the reader and abandons only the handler.
- **`Server.Shutdown` closes the listeners without waiting past its context (MMS-2).** It closed each listener synchronously before looking at its context, and `iso.Listener.Close` waits for its handshake goroutines, including one inside a connection authorizer, a `tls.Config` callback or `WithSecurityEvents`: `Shutdown` never returned while such a callback blocked. Each listener is now closed on its own goroutine, which `Shutdown` waits for only within its context; a wait it gives up is counted and logged (`mms: shutdown stopped waiting for a listener to close`). The handshake goroutine keeps its place in the listener until the callback returns, and its late accept is still refused.
- **No server callback is called after `Shutdown` returned or `ServerConn.Abort` was called (MMS-4).** When `Shutdown`'s context ended while a request was handled, `Shutdown` aborted the association and returned, but the request's context was never cancelled and a multi-variable Write or Read called the next variables' callbacks once the first returned. The handlers' context is now cancelled with cause `ErrServerClosed` when `Shutdown` stops waiting for the request, and with cause `ErrServerConnClosed` when `ServerConn.Abort` has closed the association; before each further call into application code (each variable of a Read or Write, the FileOpen provider and its position reads, the dispatch of a request) the server checks both and ends the request. The `Authorizer` context now ends as its documentation says. The association keeps its `MaxAssociations` slot until the running callback returns.
- **`Abort` or `Close` from the send-side `RawHook` no longer deadlocks (MMS-6).** The hook ran with the client's write lock held, and `Abort` and the Conclude took that lock with a wait no context ended: a hook that called them never returned, and a hook that blocked held every write, `Abort` and `Close`. The hook now runs right after the write, once the write slot is released, with a copy of the payload that it owns, and the slot is a one-slot channel whose wait observes the context of `Abort`, `Close` and the request. A blocked hook holds only its own request (which fails at its context). `RawHook` documents its goroutines, ordering and reentrancy.

### Added

- `iso.Listener.Stats` and `iso.ListenerStats`: the connections handshaking and admitted now, and the connections refused for capacity, per peer and as admitted.

### Changed

- A connection the listener cannot take is closed at once (the peer sees the TCP connection close) instead of waiting in the kernel backlog. Connections whose remote address is not a TCP address (for example `net.Pipe` in tests) are not grouped per peer.
- The send-side `RawHook` is called after the write instead of before it, still only for PDUs whose write was attempted, and receives a copy of the payload. Concurrent requests may reach the hook in another order than the wire, and the response to a request may reach the receive-side hook before the request reaches the send-side hook; a capture tool that needs wire order pairs them by invoke ID. A `runtime.Goexit` in the send-side hook still ends the association, but the request is then on the wire.

### Documentation

- TIMEOUT_AND_CLOSE.md: what `Close`, `Abort` and `Shutdown` wait for and abandon; the new tests. RACE_NOTES.md: the write slot, the accounts of application code, the handlers' context. KNOWN_LIMITATIONS.md: the waits for application code that remain until the next minor. OBSERVABILITY.md: `abandoned_callback` and the new Warn line. The `Authorizer` and `ReportQueueOptions` documentation; docs/api. For MMS-3: TIMEOUT_AND_CLOSE.md, LIMITS.md, TESTING.md (rows L12, L15).

### Testing

Policy 1.8 regression tests (otfabric/engineering `standards/concurrency.md` rows), deterministic with `testing/synctest` and gates, no sleeps:

- C5: `TestListener_HandshakeCapacityRefusesAtOnce` replaces `TestListenerPendingHandshakeBound`, which pinned the wait: with 64 silent peers the next connections are closed at once and counted, and a connection after a freed place handshakes. It fails without this change, where the connection stays queued.
- C5: `TestListener_HandshakePerPeerLimit`: the ninth connection of one address is refused while another address handshakes.
- C5: `TestListener_AdmittedCountedApart`: 64 handshaken connections waiting for `Accept` hold no handshake place; the 65th is refused, and new connections still handshake.
- C11: `TestClose_ObserverHeld_ReturnsAtContext` (the held observer is accounted as abandoned, released when it returns, and then the reader exits), `TestClose_RecvHookHeld_ReturnsAtContext`, `TestClose_LoggerHoldsReader_ReturnsAtContext`, `TestClose_QueuedHandlerHeld_JoinsReader` (the reader is joined, only the handler abandoned), `TestShutdown_HeldWrite_NoWriteAfterShutdown`, `TestShutdown_ListenerCloseHeld_ReturnsAtContext` and, over TCP with a held connection authorizer, `TestServerShutdown_ConnectionAuthorizerHeld` (`transport/iso`).
- C4: `TestClose_FromClosedObserver`, `TestAbort_FromGoroutineOfInlineHandler`, `TestRawHookSend_AbortOrCloseFromHook`.
- C7: `TestShutdown_HeldWrite_NoWriteAfterShutdown`, `TestAbort_HeldWrite_NoWriteAfterAbort`, `TestShutdown_HeldRead_NoReadAfterShutdown`, `TestShutdown_CancelsAuthorizerContext`.
- C1: `TestRawHookSend_HeldHookHoldsOnlyItsRequest`. `TestRawHookSend_OwnedCopy`. `TestChaos_OutstandingLimit`, which counts the outstanding requests through the hook, still sees at most the negotiated number.
- Every test ends with the goroutine check of `TestMain` (goleak) or of its synctest bubble after the held callback was released; C12 `TestAllocs_RequestPathUnset` is unchanged.

---

## v1.14.0

**Date:** 2026-11-30
**Previous release:** v1.13.0

An option that restores the `Unknown` metrics label of InitializeJournal and GetDomainAttributes.

v1.13.0 gave InitializeJournal and GetDomainAttributes `Service` values of their own, listed under "Breaking" there without an option that restores the old behaviour. On a v1 module a behaviour change in a minor comes with such an option where it is safe (otfabric/engineering `standards/api-design.md`, compatibility). This release adds it; the default stays the behaviour of v1.13.0.

### Added

- `ServerOptions.LegacyServiceUnknown`: when true, the server reports InitializeJournal and GetDomainAttributes requests as `ServiceUnknown`, as before v1.13.0, in the `RequestEvent` passed to `Metrics.ObserveRequest` (on every path that reports a request: after its answer was written, and at the end of an association whose callback called `runtime.Goexit` during it) and in the `mms: request` and `mms: request failed` log lines, so a metrics label built from `Service.String()` stays `Unknown`. The `AuthorizationRequest` and the `SecurityEvent` of a request, both new in v1.13.0, always name the service itself, which a security decision needs. The client does not send these two services, so its request events are the same with or without it. False, the default, keeps the v1.13.0 behaviour.

### Changed

- The Release workflow calls the shared `go-package-release.yml` at v3.9.0 (was v3.8.0).

### Documentation

- OBSERVABILITY.md: the labels of the two services since v1.13.0 and how to keep `Unknown`. API.md, the `ServiceInitializeJournal` and `ServiceGetDomainAttributes` documentation, docs/api.

### Testing

- `TestLegacyServiceUnknown_Serve`: over a served association, with and without the option, InitializeJournal and GetDomainAttributes requests that succeed and fail: their request events and request log lines, the Authorizer's requests and the decision events; Identify unchanged. `TestLegacyServiceUnknown_CallbackExited`: the request event at the end of an association whose Authorizer called `runtime.Goexit`. `TestLegacyServiceUnknown_ReportedService`: only the two services change, and only with the option.

---

## v1.13.0

**Date:** 2026-11-30
**Previous release:** v1.12.0

Decision points for connections and requests, typed security events keyed by the association, and policy 1.7 (SEC-R02, OBS-R02). Application callbacks that call `runtime.Goexit` now end their association or connection cleanly.

### Breaking

No exported identifier is removed or changed (gorelease: compatible, v1.13.0). Five behaviours change, each to what the documentation already said or to a refusal where nothing should be granted; none has an option that restores the old behaviour, because the old behaviour reported something that did not happen or left a connection open after its goroutine had ended.

- **`Metrics.ObserveRequest` on the server is called after the answer was written.** The documentation said "when the response or error PDU has been sent"; the server reported before the write, so an answer whose write failed was reported with `Err` nil. The event now follows the write, its `Duration` includes it, and `Err` is joined with the write error when the write failed. A Reject the server answers a request with (a `*RejectError` from the dispatcher) is reported the same way.
- **`runtime.Goexit` in a server callback** (a `Variable` callback, a handler, a provider, the `Authenticator`, the `Authorizer`, `SecurityEvents` or a `Metrics` method on Serve's goroutine): the transport is closed, the request in flight and the end of the association are reported (`Metrics.ObserveConnection`, `SecurityCallbackExited`) with an error matching the new `ErrCallbackExited` and `ErrCallbackFailed`. Before, only the caller of `Serve` closed the transport (`ListenAndServe` does) and no event reported the end; an `Authenticator` that called it neither refused with an AARE nor reported the refusal, contrary to its documentation. That `Serve` call still does not return, since its goroutine has ended.
- **`runtime.Goexit` in a client callback:** on the reader goroutine (an `InformationReportHandler` without a queue, an interceptor, `RawHook` on receive) the association ends with `Client.Err` matching `ErrCallbackExited` and `ErrClosed`, the transport is closed and `ObserveConnection` reports it with that error; before, it reported an orderly close (`Err` nil) and left the transport open. On the writer (`RawHook` on send) the request fails and the association ends; before, the request waited until its context ended. On the report delivery goroutine of `DialOptions.ReportQueue` the report in hand is lost and delivery goes on; before, delivery stopped for the rest of the association.
- **An `Authenticator` that accepts after `ServerOptions.AssociationTimeout`, after Serve's context ended or after `Server.Shutdown` started refuses**, with an AARE reject where it can still be written; the error matches the new `ErrDecisionEnded` and `ErrAuthenticationFailed`. Before, such an accept failed later on the closed transport or at registration, with another error.
- **InitializeJournal and GetDomainAttributes have `Service` values of their own,** `ServiceInitializeJournal` and `ServiceGetDomainAttributes`, in `RequestEvent` and `SecurityEvent`; before, they were reported as `ServiceUnknown`. A metrics label for them changes from `Unknown` to `InitializeJournal` and `GetDomainAttributes`. The values of the existing constants are unchanged.

### Added

- `ServerOptions.Authorize` (`Authorizer`, `AuthorizationRequest`): a supplemental decision point asked once per confirmed request of every service the server serves, after its own checks and limits and before any effect: `Variable` callbacks, providers, the Identify and Status handlers, and the server's own reads and changes of the object model (GetNameList, GetVariableAccessAttributes, GetDomainAttributes, the named variable list services). The request names the service, the invoke ID, the association and the objects: variables (the members, for a named variable list), list, lists, object class and scope, domain, files (the file of an FRSM for FileRead and FileClose), journal. A nil error allows; any error refuses with ServiceError access object-access-denied; a `*ServiceError` selects its class and code; a `*DataAccessError` fails every variable of a Read or Write with its code; a panic answers vmd-state vmd-operational-problem; a nil returned after `Shutdown`, `ServerConn.Abort` or the end of Serve's context refuses (`ErrDecisionEnded`). Unset, nothing is asked and nothing changes.
- `ServerOptions.SecurityEvents` (`SecurityEvent`, `SecurityEventKind`): associations accepted, refused and closed, the decisions of the Authenticator and the Authorizer, the Rejects the server sends and callbacks that called `runtime.Goexit`, each with `AssociationID` and `RemoteAddr`, and with `Service` and `InvokeID` for a request. Synchronous on the association's Serve goroutine; a panic in it changes nothing.
- `ServerConn.ID` and `AssociationID` on `RequestEvent` and `ConnectionEvent`: one key per `Serve` call, unique in the process, to join a decision, its answer and the close of its association.
- `ServerConn.AuthContext`: what the Authenticator saw, without the password. `AuthContext.CalledApplication`: the called AP-title and AE-qualifier of the AARQ, claimed by the peer.
- `InvokeIDFromContext`: the invoke ID of the request a handler, callback or Authorizer serves.
- `transport/iso`: `WithConnectionAuthorizer` (`ConnectionRequest`) decides an accepted connection after the TLS handshake and the class 0 and `WithCalledTSelector` checks, before the Connection Confirm; a refusal is a DR reason 0. `WithSecurityEvents` reports handshakes that failed or completed after their deadline, refused connections and callbacks that called `runtime.Goexit`. `ErrDecisionEnded` is the reason of a late allow. `Dial` and `DialTCP` fail with `mms.ErrInvalidArgument` when `WithConnectionAuthorizer` is set.
- `ErrCallbackExited`, `ErrDecisionEnded`.

### Changed

- Policy 1.7 (`.otfabric/policy.yaml`, the otfabric-policy check of docs.yml v1.7.0).
- The decisions of the Authorizer are logged at Info level (`mms: request refused by the authorizer`, fields `service`, `invoke_id`, `error`); a late Authenticator accept at Warn level (`mms: authenticator accepted after the association ended`).
- A Write whose number of values differs from its variables, or whose values nest deeper than negotiated, is answered before the Authorizer is asked, with the same answer as before.

### Fixed

- `transport/iso`: a `tls.Config` callback of a `Listener` that called `runtime.Goexit` left the accepted connection open until the peer gave up; the connection is now closed and reported (`CallbackExited`).

### Documentation

- SECURITY.md: the decision points, where each runs and what it holds, its context, refusal and grant, and the identity kind of every field. KNOWN_LIMITATIONS.md: what has no decision point, the exemptions and the lower-layer capabilities not offered. OBSERVABILITY.md: security events, their stages and keys, and that a `Metrics` wrapper must forward `ReportDropObserver`. API.md, ERRORS.md, the `Authenticator` documentation (delegated: what an implementation must check), `Server.Serve` (a fifth case in which it closes its transport), docs/api.

### Testing

- `TestAuthorizer_RefuseAllSweep`: a refuse-all Authorizer over every confirmed service the server serves, including those it carries out itself, with no effect; `TestAuthorizer_EveryServiceTag` over every ConfirmedServiceRequest tag; the refusal forms; a late allow after Shutdown, Abort and the end of Serve's context; a blocking decision that holds the association and nothing else; the description of each decision (the file of an FRSM, the association scope of a delete).
- `TestGoexit_ServerCallbacks` and `TestGoexit_ClientCallbacks`: `runtime.Goexit` in every server and client callback: no effect, the transport closed, the end reported.
- `TestAllocs_RequestPathUnset`: the server's Read path with nothing configured, pinned at 16 allocations (measured with Go 1.26 and 1.27; v1.12.0 made 15 to 16).
- `TestRequestEvent_AfterTheWrite`, security events of accepted, refused and closed associations, `MMSOptions.Responded` and `Rejected` of the internal connection, the called AP-title.
- `transport/iso`: the connection authorizer (refusal, library checks first, panic, Goexit, late allow, TLS state, not for Dial), a TLS callback that calls Goexit, the handshake-failed event and a handshake that completes after its deadline.
- `e2e`: `TestSecurity_AuthorizerAndEvents` on loopback TCP: the connection authorizer, the Authenticator, the Authorizer refusing a write that never reaches the variable, and the events keyed by the association.

---

## v1.12.0

**Date:** 2026-11-29
**Previous release:** v1.11.1

An InformationReport interceptor that runs before the report queue, and an opt-in bound on requests whose caller gave up.

### Added

- `Client.SetInformationReportInterceptor` (`InformationReportInterceptor`): sees every InformationReport first, on the reader goroutine, before `DialOptions.ReportQueue` and the `InformationReportHandler`. A report it consumes is neither queued nor passed to the handler, so a full queue never drops it, and a response read after it reaches its caller only after the interceptor returned. go-iec61850 uses it for LastApplError and CommandTermination, whose order against the control write's response matters (IEC 61850-8-1 20.11).
- `MMSOptions.AbandonedRequestTimeout`: when positive, a confirmed request that was sent and whose caller gave up ends the association when it is still unanswered after that time, logged at Warn level (`mms: ending association: abandoned request unanswered`, fields `invoke_id`, `timeout`). `Client.Err` then matches `ErrClosed` and `ErrInvokeTimeout`, and the requests waiting for its slot fail with `ErrClosed` instead of waiting until their context ends. Zero, the default, keeps such a request outstanding until it is answered, as before.

### Changed

- When the reader stops, the first reason recorded is the one `Client.Err` reports.

### Fixed

- A FileOpen or FileDirectory response whose lastModified falls within the first second of year 1 no longer re-encodes as the zero time on the next round trip: the time is truncated to whole seconds, which is what the encoding carries, before the "unknown" check. Found by the nightly fuzz run.

### Documentation

- API.md, LIMITS.md, KNOWN_LIMITATIONS.md, TIMEOUT_AND_CLOSE.md, OBSERVABILITY.md.

### Testing

- The interceptor before a full queue, before a response with a busy handler, and an interceptor that does not return normally; an abandoned request unanswered past the timeout, and one answered in time.
- `TestShutdownWaitsForAssociatingServe` checks the server's record of running Serve calls when Shutdown returns, instead of the channel the test goroutine fills after Serve returns, which raced (failed the first v1.12.0 release run).
- `TestStress_Concurrent` bounds each Broadcast with its own context; one 10-second context for the whole run cut a report write when it expired, which ends the association, so every nightly run longer than 10 seconds could fail.

---

## v1.11.1

**Date:** 2026-11-16
**Previous release:** v1.11.0

No library code changes.

### Changed

- Built on go-cotp v1.4.2 (was v1.4.1) and go-tpkt v1.2.2 (was v1.2.1) (go-cotp RELEASE.md, v1.4.2; go-tpkt RELEASE.md, v1.2.2). With them fewer allocations per COTP data segment and TPKT packet (a segment of at most 8192 octets and a packet of at most 8196 octets reuse the buffer of the previous one, and a TSDU of one segment is returned without a copy); nothing changes on the wire or in the API.
- CI: the documentation check runs docsync v0.4.0 (was v0.3.x).

---

## v1.11.0

**Date:** 2026-11-14
**Previous release:** v1.10.0

A limit on the associations a server holds, recovery of application callbacks that do not return normally, a bound on the TSDUs of `transport/iso`, an opt-in queue for InformationReport delivery, and options for the ceilings of the client's `*All` helpers.

### Breaking

Three behaviours change; no exported identifier is removed or changed.

- **Associations a server holds.** The new `ServerOptions.MaxAssociations` bounds the associations a `Server` holds at a time, counted from the AARQ until `Serve` returns; zero means 100 (libiec61850's MMS server accepts 100 connections by default), and a negative value refuses every association, as a negative value of the other limits of `ServerOptions` refuses its operation. The AARQ beyond the limit is answered with AARE rejected-transient and an Initiate-ErrorPDU resource capability-unavailable (ISO 9506-2 clause 7.4.1) before the `Authenticator` runs, logged at Warn level (`mms: limit reached`, fields `limit`, `max`), and its `Serve` returns an error matching the new `ErrLimitReached` and `ErrAssociationFailed`. A connection that has not sent its AARQ is not counted. To keep v1.10.0's behaviour, set `MaxAssociations` to `math.MaxInt`.
- **Callbacks that do not return normally.** The library recovers the application code it calls on its own goroutines, logs it at Error level with its stack (`mms: callback did not return normally`, fields `callback`, `value`, `stack`), and goes on; the error it reports matches the new `ErrCallbackFailed`. A server handler, `Variable` callback, `FileProvider` or `JournalProvider` method serving a request is answered with ServiceError vmd-state vmd-operational-problem and the association goes on. An `Authenticator` refuses the association as an error does (`Serve`'s error matches `ErrAuthenticationFailed` and `ErrCallbackFailed`). A `Metrics` method, the `RawHook` and a `FileProvider.Close` at the end of an association are logged and the operation goes on. A callback of the `tls.Config` of an `iso.Listener` closes that connection and is logged on the listener's logger (`iso: handshake callback did not return normally, closing connection`). Before, each of these ended the process. The `InformationReportHandler` was already recovered; its log record is now the one above, and the earlier message (`mms: InformationReport handler panic`) and its field are gone. A FileOpen with an `initialPosition` closes the handle `FileProvider.Open` returned when a `FileProvider.Read` of the skip to that position does not return normally, as it does when the skip fails. To get the old behaviour back, end the process in the callback itself, for example in a deferred function that calls `recover` and then `os.Exit`.
- **TSDU and PDU sizes over `transport/iso`.** A connection of `transport/iso` receives and sends TSDUs of up to the larger of 65,539 octets (the largest session SPDU other than DATA) and the MMS PDU size plus 64 octets of session and presentation framing. go-cotp refuses a longer received TSDU before it holds it and ends the connection; the error matches `ErrClosed` and `cotp.ErrTSDUTooLarge`. Before, go-cotp's default of 4 MiB applied. The MMS PDU size is `MMS.MaxPDUSize` of `WithClientDialOptions` for `Dial` and `DialTCP` (65,000 when zero or without the option), and 65,000 for a `Listener`, which does not know the server's. A client and a server now propose and support no PDU size larger than their transport carries, and a client sends no request larger than its transport carries, whatever the server's localDetailCalled. Over a `Listener` or a plain `DialTCP` the transport carries 65,475 octets, so a server or client configured with a larger `MaxPDUSize` negotiates 65,475 there. A peer that keeps to the negotiated size is not affected, and a PDU above it but within the bound is still answered with a Reject while the association goes on. A Confirmed-Request larger than the negotiated size is answered from its invokeID alone, without decoding the rest: one that is malformed after its invokeID is now answered with Reject confirmed-requestPDU value-out-of-range for that invokeID, as a well-formed one is, where it used to get Reject pdu-error invalid-pdu. To get larger PDUs back, a client passes a larger `MMS.MaxPDUSize` with `WithClientDialOptions` to `Dial` or `DialTCP`; a `Listener` has no setting for it, and a server that needs PDUs above 65,475 octets serves a `Transport` of its own over go-cotp.

### Added

- `DialOptions.ReportQueue` (`ReportQueueOptions`): with a positive `Length`, InformationReports are delivered to the handler from a queue by one delivery goroutine, in the order they arrived, so a handler that takes its time does not hold up the responses. `Full` says what a full queue does: `ReportDropNewest` (the default), `ReportDropOldest`, or `ReportWait`, which makes the reader wait for room. A dropped report is logged at Debug level and reported to a `Metrics` that implements the new optional `ReportDropObserver` (`ObserveReportDropped(ReportDroppedEvent)`; `NopMetrics` implements it). The zero value delivers on the reader goroutine, as before.
- `DialOptions.MaxFileReadAll`, `MaxNameListAll` and `MaxFileDirectoryAll` set the ceilings of `FileReadAll` and `DownloadFile`, `GetNameListAll` and `FileDirectoryAll`. Zero keeps the earlier ceilings (2^32−1 octets, 1,000,000 names, 1,000,000 entries); a negative value sets no limit.
- `ErrLimitReached` and `ErrCallbackFailed`.

### Documentation

- LIMITS.md: `MaxAssociations`, the options of the `*All` helpers and the report queue; the TSDU bound of `transport/iso` and how it is derived; the answer to an oversized request.
- API.md, ERRORS.md, OBSERVABILITY.md (the new log records and fields, `ReportDropObserver`), KNOWN_LIMITATIONS.md (the callbacks the library does not recover, report order with a queue, the TSDU size of a `Listener`), TIMEOUT_AND_CLOSE.md and RACE_NOTES.md (`Close` and `Abort` with a queue), SECURITY.md, TESTING.md (L11 is covered), and the `Authenticator` and `InformationReportHandler` doc comments.

### Testing

- `MaxAssociations` at max−1, max and max+1, a negative value and `math.MaxInt`; one case per call site of an application callback that does not return normally; the report queue under each `Full` policy, with `Close`, `Abort`, a handler that calls `Abort`, and the end of the association by the peer; the `*All` options.
- An allocation budget for a request larger than the negotiated PDU size (`internal/serverconn`); the TSDU bound of a `Listener` and of `DialTCP` at max−1, max and max+1; the PDU size negotiated over a transport that carries less than the configured size; a FileOpen with an `initialPosition` whose skip fails or does not return normally.
- `TestListener_CloseDuringTemporaryBackoff` waits for the accept loop with `testing/synctest` instead of a sleep.
- The new tests also pass on linux/386.

---

## v1.10.0

**Date:** 2026-11-14
**Previous release:** v1.9.4

Additive API: new `ServerOptions` fields and `AuthContext.PeerCertificateVerified`. The server bounds what peers define and how long its writes take; the client answers each request only with what the peer sent for it.

### Added

- `ServerOptions.WriteTimeout` (default 10 s; negative disables) bounds every server write: confirmed responses, Rejects, ServiceErrors, association refusals, aborts and the release response. A peer that stops reading ends its association after this time instead of holding it.
- `ServerOptions.MaxPeerNVLs` (default 4,096 per server), `MaxAssociationNVLs` (default 256 per association) and `MaxNVLMembers` (default 1,000) bound the named variable lists peers define with DefineNamedVariableList. Beyond them the server answers ServiceError resource capability-unavailable. A negative value refuses that kind of definition.
- `ServerOptions.MaxOpenFiles` (default 32) bounds the files one association holds open; FileOpen beyond it is answered with ServiceError resource capability-unavailable before the `FileProvider` is called.
- `AuthContext.PeerCertificateVerified` reports whether crypto/tls verified the client certificate.

### Changed

- DefineNamedVariableList: list, domain and member names must be 1 to 64 characters (ISO 9506-2 clause 7.5.2, IEC 61850-8-1 Annex F.3.2), and a list needs at least one member. A list name out of range or an empty list is answered with Reject confirmed-requestPDU invalid-argument, a member name out of range with ServiceError definition object-undefined.
- An unsolicited server send (`SendInformationReport`, `SendUnsolicitedStatus`, `Broadcast`) without a deadline on its context is now bounded by `WriteTimeout`. A send that cannot start before its context ends is skipped without a goroutine left behind, and the association stays up.
- Data values decode to exactly 64 structure and array levels, an empty innermost structure included; 65 empty levels used to decode.
- A Write request's listOfData is limited to 65,536 elements, the cap of a list of access results.
- An object identifier subidentifier with a leading 0x80 octet is refused when decoding Data (X.690 clause 8.19.2).
- Presentation context negotiation accepts only the first ACSE and the first MMS context, also when a peer uses context identifier 0.
- An invalid GeneralizedTime is quoted in errors only up to its first 32 octets.

### Fixed

- The client no longer completes a confirmed request from a peer PDU (a Reject without invoke ID, an unreadable response, or a response with its invoke ID) while the request still waits to be written, and then sends it anyway. Such a request is written and answered by its own response; one that `Close`, `Abort` or a lost association ends before its write is not sent.
- Peer-defined VMD- and domain-scope named variable lists no longer grow the server without bound across associations.

### Documentation

- LIMITS.md lists the new server limits and the write timeout; TIMEOUT_AND_CLOSE.md, RACE_NOTES.md and COMPLIANCE.md describe the new write and completion rules. SECURITY.md and the `Authenticator` examples say which `ClientAuth` modes verify client certificates; the password example compares in constant time.

### Dependencies

- go-cotp v1.4.1, go-tpkt v1.2.1.

---

## v1.9.4

**Date:** 2026-11-14
**Previous release:** v1.9.3

No API change. Bounds on what a peer sends, writes that keep their deadline, and server and client shutdown that wait for what they started.

### Fixed

- A presentation connect request may propose at most 16 presentation contexts; the server refuses one that proposes more.
- An AlternateAccess chain has at most 64 levels; a deeper one is rejected. The decoder walks it iteratively, so its cost is linear in the chain.
- The server accepts an Initiate only with a `localDetailCalling` of at least 64 octets, the room its fixed-size answers need. A FileOpen answer that does not fit the negotiated PDU size closes the file and is answered with ServiceError service pdu-size, and so is a FileRead when the PDU size leaves no room for one octet of data.
- The counts of a DeleteNamedVariableList response and the arcs of an object identifier are decoded only when they fit an `int`. A multi-octet tag number above 2^28−1 is rejected on 32-bit platforms as on 64-bit ones. The server's range selection compares the count with what remains of the array.
- The association-scoped lists the server returns to a caller are copies; a GetNameList page is not changed by a later change to the server's objects.
- The write of a confirmed request keeps the caller's deadline, or `RequestTimeout`, and does not stop when the request's context is cancelled. A write that fails or is cut by the deadline ends the association; a write whose deadline passes while it waits for an earlier one is not started. `SendInformationReport` and `SendUnsolicitedStatus` bound their write by the context's deadline in the same way, and a failed write ends the association.
- `GetNameListAll` and `FileDirectoryAll` return a `ProtocolError` when the server repeats a continuation point, and after 1,000,000 entries. `FileReadAll` and `DownloadFile` return a `ProtocolError` after 2^32−1 octets, and on an empty chunk that says more follows.
- A REAL with a zero mantissa decodes as zero, and a REAL whose value is subnormal decodes to that value (X.690 clause 8.5).
- The server's handlers, callbacks and providers run without the server's lock: `HandleIdentify` and `HandleStatus` may be called from a handler, and a callback that blocks does not hold up the other associations.
- `SetVariableRead` may be called while the server serves.
- `Server.Shutdown` ends the connections that are still associating and returns when every `Serve` has returned, or when its context is done. `ListenAndServe` returns after the goroutines it started for its connections. `iso.Listener.Close` returns after the handshakes it started.
- A Conclude-Response or Conclude-Error that answers no Conclude-Request ends the association with a `ProtocolError`. No request is written once `Close` or `Abort` has started or the association has ended (ISO 9506-2 clause 8.4).
- `Close` and `Abort` may be called from an `InformationReportHandler`: `Abort` returns at once, `Close` when its context is done. When their context ends while they wait for the reader, they close the transport.
- The `Raw` octets of a decoded PDU and of a ServiceError's service-specific information are copies of the input.
- `RetryPolicy`: a `Multiplier` that is NaN, below 1 or +Inf is treated as 2, and `Backoff` caps the product at `MaxBackoff` before it converts it to a `time.Duration`. A `Jitter` that is NaN or ±Inf applies no jitter.

### Documentation

- LIMITS.md lists the new limits: presentation contexts, AlternateAccess depth, minimum `localDetailCalling`, the `*All` helpers' ceilings, DeleteNamedVariableList counts, object identifier arcs, the multi-octet tag number and REAL values.
- KNOWN_LIMITATIONS.md: a request larger than the negotiated PDU size is answered with a Reject; the write-cancellation row says what the write now keeps.
- TIMEOUT_AND_CLOSE.md, API.md and ARCHITECTURE.md: write deadlines, `Shutdown` and `ListenAndServe` joining their goroutines, handlers that run without a lock, and closing from a report handler.
- TESTING.md: the lifecycle contract matrix L1–L16 with the test of each row, and the nightly 32-bit run.

### Testing

- Lifecycle tests are synchronised by events and `testing/synctest` instead of sleeps, and check for leaked goroutines with goleak.
- `internal/pdu`: an allocation budget per top-level decoder, measured with the largest input that fits the default PDU size; the fuzz targets re-encode what decodes and compare, or check that the decoded value is consistent.
- The e2e chaos workloads stop between requests at the end of a run, and `TestChaos_OutstandingLimit` abandons requests by cancellation, since a deadline that ends during a write ends the association.
- Benchmarks report allocations, use `b.Loop` and check their input decodes.
- The new tests also pass on linux/386.

### Changed

- CI: the nightly workflow runs the tests with `GOARCH=386`.

### Dependencies

- go-cotp v1.4.0 (was v1.3.0) and go-tpkt v1.2.0 (was v1.1.0); the behaviour of go-mms does not change.

---

## v1.9.3

**Date:** 2026-11-14
**Previous release:** v1.9.2

No API change. Bounds on counts, indexes and one exponent that come from a peer or from a caller.

### Fixed

- An array type description's `numberOfElements` is decoded as the Unsigned32 it is (ISO 9506-2). A negative encoding is rejected, and so is a value that does not fit an `int` (32-bit platforms). Before, it was read as a signed number.
- `TypeSpec.DefaultValue` returns nil for a negative `Count`, and when the description holds more than 1,048,576 values and bit-string octets in total. A type description can come from a server, and nested arrays multiply. Before, it built whatever the description said.
- `Value.Get` with `SelectRange`: a negative count, and a range that ends past the array, return `ErrInvalidArgument`. The check no longer adds the two numbers.
- Alternate access from a peer: an index, low index or number of elements that does not fit an `int` is rejected when it is decoded, and the server's range selection refuses a negative count.
- A REAL value whose exponent is beyond what a float64 holds decodes as ±Inf or 0. Before, an 8-octet exponent could wrap and decode as a finite number.

### Documentation

- LIMITS.md lists the three limits.

### Testing

- `internal/pdu` `numeric_bounds_test.go`: the `numberOfElements` and index boundaries (0, 2^31−1, 2^31, 2^32−1, negative encodings) on 64-bit and 32-bit platforms, and REAL exponents whose product with the base overflows.
- `numeric_bounds_test.go`: `DefaultValue` on hostile descriptions (negative and maximal counts, nested arrays, a bit string of maximal size) returns nil without allocating what they describe, and still builds a description that exactly spends the budget; `Value.Get` and the server's range selection at their boundaries.
- `FuzzDecodeTypeSpec` checks that no decoded array count is negative; it and `FuzzDecodeReal` get the boundary inputs as seeds.
- The new tests also pass on linux/386.

### Changed

- CI: otfabric/engineering policy 1.6 and the shared workflows v3.8.0. This is the first go-mms release through the API compatibility gate.

---

## v1.9.2

**Date:** 2026-11-12
**Previous release:** v1.9.1

No API change. The dialer set with `iso.WithDialer` now follows the `net.Dialer` contract (policy 1.5, API-R03).

### Fixed

- A dialer that returns neither a connection nor an error fails the dial with an error. Before, `DialTCP` and `Dial` panicked on the nil connection.
- A connection a dialer returns together with an error is closed. Before, it leaked.

### Documentation

- `iso.WithDialer`: the uses (allowlist against the resolved IP, proxy, jump host, source address, in-memory connection), one call per retry attempt with network `tcp` and the given address, the context carrying the caller's deadline and cancellation that a custom dialer must honour, the connection/error contract and error wrapping.
- SECURITY.md: an address allowlist belongs in the dialer (`net.Dialer.Control`), not in a host-name check before dialling.
- AGENTS.md names policy 1.5, the version `.otfabric/policy.yaml` pins.

### Testing

- `transport/iso/dialer_test.go`: the network, address and deadline the dialer receives, cancellation reaching the dialer, error wrapping (`errors.Is`), the nil-connection case, a connection returned with an error being closed, and a fault injected through the dialer (the peer cuts the connection after the CR).

---

## v1.9.1

**Date:** 2026-11-11
**Previous release:** v1.9.0

No API change. One internal fix; otherwise tests and CI.

### Fixed

- Integer conversions in the PDU unwrapper, the 6-octet TimeOfDay encoder and the association-refusal classification check the converted value itself. A session refusal reason above one octet (never produced by the decoder, which reads one octet) is no longer read modulo 256 when deciding whether a refusal is transient.

### Testing

- `TestRobustness_HalfCloseMidPDU`: a peer that cuts a response TPKT in half and half-closes the connection ends the request in flight and every request waiting at the negotiated max-services-outstanding-calling (1 and 3) with `ErrClosed`; `Done` closes and `Err` is set.
- `TestLifecycle_CloseWithRequestsWaitingAtLimit`: `Close` while a request is outstanding at a limit of 1 and four wait: the waiters end with `ErrClosed` and `Close` returns once the server has answered in order.
- `TestRobustness_NoFDLeak`: 40 associations ended by Close, Abort, a mid-PDU cut and a failed dial leave no socket open (counted through `/dev/fd`).
- `TestSpec_9506_2_8_6_InformationReportNestedTooDeep` no longer fails when the server has not yet registered the connection at the first Broadcast.

### CI

- The nightly chaos job failed every night since 2026-11-04: six timed tests at 10 minutes each exceeded its 40-minute test timeout. It now runs them for 5 minutes each (`CHAOS_TIMEOUT=45m`).
- The nightly fuzz job splits the 70 targets over three jobs (`FUZZ_SHARD=i/3`, new in `scripts/fuzz.sh`); one job at 2 minutes per target no longer fit its 150-minute limit.
- Shared workflows `otfabric/.github` v3.6.0 (from v3.3.1 and v3.5.0), `otfabric-policy` v1.5.0, and golangci-lint v2.15.0 in CI instead of the shared default v2.1.6.
- The interop matrix uses the iec61850-interop v1.5.0 images (contract 1.4; the MMS behaviour of the adapters is unchanged).

---

## v1.9.0

**Date:** 2026-11-11
**Previous release:** v1.8.0

The client enforces what Initiate negotiated (ISO 9506-2 clause 8.2): the number of confirmed requests outstanding and the data structure nesting level. Both were listed as not enforced in KNOWN_LIMITATIONS.md. New exported API: `ErrMaxOutstanding` and `MMSOptions.FailFastOutstanding`; no signature changes, nothing removed.

### Changed

**Outstanding requests (negotiatedMaxServOutstandingCalling)**

- The client never has more confirmed requests outstanding than `Client.Negotiated().MaxOutCalling`. A request made at the limit waits for a response to free a slot, first come first served, bounded by its context and `DialOptions.RequestTimeout`; a request whose context ends while it waits is not sent. Before this release every concurrent caller's request was sent at once.
- `MMSOptions.FailFastOutstanding` makes such a request fail at once with the new `ErrMaxOutstanding` instead of waiting.
- A request whose caller gave up after it was sent keeps its invoke ID and slot until the server answers it (the late response is discarded at Debug instead of logged as an unknown invoke ID). `Close`, `Abort` and a lost association end waiting requests with `ErrClosed`.
- The server is unchanged: it serves confirmed requests one at a time, so it never has more than one outstanding and never sends Reject max-serv-outstanding-exceeded; requests pipelined beyond the negotiated value are answered in order.

**Nesting level (negotiatedDataStructureNestingLevel)**

- The client refuses a Write, WriteObject, WriteVariables or WriteNamedVariableList whose data, and a ReadVariables, WriteVariables or DefineNamedVariableList whose AlternateAccess chain, nests deeper than `Client.Negotiated().NestingLevel`, with `ErrInvalidArgument`; nothing is sent. The server would answer such a Write with Reject max-recursion-exceeded.
- A Read, GetVariableAccessAttributes or ReadJournal response whose Data or TypeSpecification nests deeper fails with `ErrDecodeFailed` (it was accepted), and the client answers it with Reject confirmed-responsePDU max-recursion-exceeded (5) (clauses 6.4 and 8.6). An InformationReport nested deeper is not delivered and is answered with Reject unconfirmedPDU max-recursion-exceeded (3). The association continues.
- The nesting count is the one the server already applied to Write: a simple value is 0, a structure or array of simple values 1, one level per AlternateAccess selection. A negotiated level of 0 is not enforced.

### On the wire

- New client PDUs: RejectPDU `a4 06 80 01 <invokeID> 82 01 05` for a too-deep response (invoke ID below 128; longer IDs lengthen the `80` element), and `a4 03 84 01 03` for a too-deep InformationReport.
- Requests over the negotiated outstanding limit or nesting level are held back or not sent; no other encoding changes.

### Testing

- `TestSpec_9506_2_8_2_*` and `TestSpec_9506_2_8_6_*` for the limit, waiting, fail-fast, abandoned requests, Close, nesting on send and on receive, and the server's serial handling; `TestChaos_OutstandingLimit` drives 32 goroutines against a limit of 2 through chaos connections and checks the peak on the client's wire, under goleak.

---

## v1.8.0

**Date:** 2026-11-11
**Previous release:** v1.7.2

Spec review against ISO 9506-2:2003 and the IEC 61850-8-1:2011 MMS profile (A-profile, Initiate, services, data). No exported signature changes; several wire behaviours change to what the standards require, each listed under **Changed**. `make interop-all` passes against the four pinned peers (libiec61850, dscsystems, iec61850-rust, iec61850bean).

### Changed

**Association and release (ISO 8327-1, 8823-1, 8650-1; 9506-2 §8.2, Annex A.1.2; 8-1 Tables 3, 13, 109–113)**

- The server advertises its own servicesSupportedCalled (file services and obtainFile only with a `FileProvider`, readJournal only with a `JournalProvider`) and the parameter CBB proposed AND str1/str2/vnam/valt/vlis, instead of echoing the client's bit strings.
- Initiate negotiation never exceeds the proposal: an absent localDetailCalling or nesting level takes the server's own value (was 128 octets / 1). Version < 1, max-services-outstanding 0 or localDetailCalling < 1 get an Initiate-ErrorPDU; the version is min(proposed, 1). The client fails with `ErrNegotiationFailed` when the response exceeds its proposal.
- Orderly release: `Client.Close` sends FINISH + RLRQ after the Conclude-Response and waits for DISCONNECT + RLRE (`DialOptions.ReleaseTimeout`, default 2s, negative skips); the server waits for that FINISH and answers it (`ServerOptions.ReleaseTimeout`). A Conclude-ErrorPDU (now tag 0xad, §8.4.3) makes the client abort and `Close` return the `*ServiceError`; the server aborts a FINISH without a prior Conclude.
- Refusals are Session REFUSE + presentation CPR + AARE rejected with result-source-diagnostic (13/14/11 for authentication) + Initiate-ErrorPDU, instead of ACCEPT + CPA + AARE with diagnostic null. The client reports them as `*RejectionError` (still `ErrConnectionRejected`; `ErrAuthenticationFailed` for diagnostics 11–14; `IsRetryable` only for transient refusals) and still accepts the old form.
- User abort is an ARU-PPDU carrying ABRT (was TD user data). The server uses the presentation context ids the client proposes.
- PDU size per direction: the client's receive limit is its own localDetailCalling, and a request above the server's localDetailCalled fails locally with `ErrInvalidArgument`.

**PDUs and services (ISO 9506-2, 8-1 §8.1.3)**

- An unsupported service gets Reject unrecognized-service (was a ConfirmedError with an invalid vmd-state code). A malformed body gets Reject invalid-argument, an oversized request Reject value-out-of-range, a malformed PDU Reject pdu-error; a response that does not fit gets ServiceError service/pdu-size. The service error class constant is 4. One malformed PDU no longer ends the association.
- Receive accepts BER as X.690 allows (non-minimal lengths and INTEGERs, indefinite length, multi-octet tags); go-mms still sends canonical DER-style encodings.
- Nested AlternateAccess is sent as an untagged SEQUENCE OF (0x30, as libiec61850); 0xa5 is still accepted; sibling selections are refused instead of misread.
- **`NewFloat` is single precision**; use the new `NewFloat64` for a double. A server Read result uses the width of the variable's TypeSpec (IEC 61850 FLOAT32).
- Invoke IDs are 0..2^31−1 (Unsigned32); the client counter wraps there.
- Journal times are always a 6-octet TimeOfDay; times before 1984 are clamped to the epoch.
- FileName is a SEQUENCE OF GraphicString, at most 255 octets (8-1 §23.1).
- Names sent and registered are limited to 64 characters (8-1 Annex F.3.2). The Identifier character set is not enforced, because peers serve names outside it; `ValidateIdentifier` is the strict check.
- A Write whose data count differs from the named variable list is rejected; a negative BCD is refused.
- GetNameList Table 15 conflicts get object-constraint-conflict; DeleteNamedVariableList accepts every OPTIONAL component.

### Fixed

- A Reject without originalInvokeID fails the outstanding request(s) instead of leaving them hanging.
- ServiceError is decoded in full: class 0..12, additionalCode, additionalDescription, serviceSpecificInfo, modifierPosition.
- ReadJournal serves every 8-1 Table 124 option (start/stop only, numberOfEntries, listOfVariables, start + entryToStartAfter); the client accepts annotation entries (Table 125).
- GetVariableAccessAttributes never answers with a top-level typeName; TypeSpecification decoding checks class and form and skips accessControlList/meaning.
- BIT STRING length must match the declared bit count; padding bits are zeroed. GeneralizedTime accepts every X.680 §46 form.
- Session: REFUSE, version and user-requirements negotiation, Extended User Data (PGI 194), ABORT ACCEPT; selectors above 16 octets fail with `ErrInvalidArgument`. ACSE: RLRQ/ABRT parsed as extensible SEQUENCEs; EXTERNAL octet-aligned accepted. Presentation: octet-aligned PDVs accepted.
- The documentation now matches the code on Cancel, tags, lengths, Reject behaviour and limits.

### Added

- Server services InitializeJournal (`JournalInitializer`, `JournalLimit`) and GetDomainAttributes (8-1 Table 111).
- `RejectionError`; `DialOptions.ReleaseTimeout`; `ServerOptions.ReleaseTimeout`, `RespondingAPTitle`, `RespondingAEQualifier`; `NegotiatedParameters.ServicesSupportedCalled`, `ParameterCBB`.
- `NewFloat32`, `NewFloat64`, `Value.FloatWidth`; `JournalQuery`, `JournalQueryProvider`; `JournalEntry.HasAnnotation`, `Annotation`; `ServiceError.AdditionalCode`, `AdditionalDescription`, `ServiceSpecific`, `ModifierPosition`, `ServiceSpecificInfo`; `VMDLogicalStatusSupportServices`; `MaxIdentifierLength`, `ValidateIdentifier`.

### Documented

- Data `[8]` REAL is a non-standard extension (reserved in ISO 9506-2:2003) and is still sent for `NewReal`. The client does not enforce the negotiated nesting level on receive. The client still proposes libiec61850's servicesSupportedCalling bit string. MMS version 1 against the Ed2 "2.1" text (INTEROP.md).

### Tests

- `TestSpec_*` tests named after their clause (ISO 8327, 8823, 8650, 9506-2 and 8-1 tables) across the session, presentation, ACSE, isostack, serverconn, pdu, berutil, codec and root packages, with byte vectors.
- Chaos with goroutine-leak checks: `TestChaos_ReleaseRaces`, `TestChaos_ReleaseAbortRaces`, `TestChaos_RejectsKeepAssociation`.
- New fuzz targets (69 in total): `FuzzDecodeElement`, `FuzzCanonicalize`, `FuzzDecodeServiceError`, `FuzzRecoverInvokeID`, `FuzzUnmarshalInitializeJournalRequest`, `FuzzInitiatePresence`, `FuzzPresentationParseAbort`, `FuzzDecodeReleaseResponse`; fuzz-found inputs kept as corpus.
- Interop: the coverage gate gains written exemptions for services no peer adapter sends.
- Assertions that contradicted the standard were rewritten, each citing the clause in its commit.

---

## v1.7.2

**Date:** 2026-11-10
**Previous release:** v1.7.1

TimeOfDay follows the 28-bit millisecond field of ISO 9506-2:2003 §7.5.1: a field of one day or more is accepted in both forms and can be sent, and bits 28 through 31 must be zero (otfabric/go-mms#30, @pascaldekloe).

### Changed

- **A TimeOfDay (BinaryTime) millisecond field of one day or more is accepted** instead of failing the whole PDU. §7.5.1 only requires bits 28–31 to be zero. In the 4-octet form the value is the field itself (up to 2^28−1 ms, about 3.1 days), so a deadline past midnight survives; in the 6-octet form the field carries into the following days. Applies to Data values and to journal times.
- **`NewBinaryTime` encodes more values.** 0 to 2^28−1 go out in the 4-octet form (previously only below one day). Instants after 2163-06-05, up to 2^28−1 ms after its start, go out on that last day with the remainder in the millisecond field (previously an error). Every value go-mms decodes can be sent back in the form it came in.
- A received millisecond field with bits 28–31 set is rejected, as §7.5.1 requires. Such values were already rejected before, since they exceed one day.

### Tests

- Unit table of accepted and rejected encodings in both forms, each accepted one checked to re-encode to the same value and length; FuzzValueCodec regression inputs for both forms, the last instant of the 6-octet form and a set leading bit.
- e2e over TCP: a TimeOfDay rewritten in transit to the carried form reads as the same instant and writes back; one with bit 28 set fails with `ErrDecodeFailed` and the association stays usable; a 4-octet deadline past midnight and 6-octet instants after 2163-06-05 write and read back unchanged.

---

## v1.7.1

**Date:** 2026-11-09
**Previous release:** v1.7.0

### Fixed

- **`Client.Close` is bounded by its context while a request write is stalled.** A request write to a peer that stopped reading holds the write lock, and the ConcludeRequest of `Close` waited for that lock without regard to `ctx`, so `Close` could block until the connection failed. As `Abort` already did, `Close` now closes the transport when `ctx` is done, which fails the stalled write; it returns an error matching the context error. Found by the byte-fault chaos test of go-iec61850 (`DialOptions.Dialer`, otfabric/go-iec61850#59).
- **The client closes its transport when the reader loop stops on its own** (connection lost, undecodable or oversized PDU, peer release). The association could not complete another request, but the connection stayed open, so a stalled write kept the write lock; now it fails at once, and `Close` returns without waiting for its context.

### Tests

- `TestCloseBoundedByContextWhileWriteStalled` and `TestReaderExitClosesTransport` use a transport whose writes block until it is closed; both failed before the fix. The in-memory loopback transport of the tests no longer closes its send channel, so `Close` may run concurrently with `Send` as on a real connection.

---

## v1.7.0

**Date:** 2026-11-09
**Previous release:** v1.6.0

### Changed

- **Passive decoding names every MMS service.** `CapturedPDU.Service` gives the ISO 9506-2 name of every confirmed service ("Kill", "TakeControl", "GetDomainAttributes", ...), and `Service<n>` for a tag the standard does not define; before, services go-mms does not implement were named `Unknown`.
- **A confirmed PDU whose envelope does not decode but whose invoke ID does** (such as a confirmed response without a service, which some stacks send in reply to a conclude) is returned by `DecodePDU` with its invoke ID, `Raw` and `DecodeError`, so that a trace can still pair it; before, it was an error.

### Fixed

- A GetVariableAccessAttributes response with the optional `address` [1] encoded primitive (`0x81`, as some servers send it) failed with "expected typeSpecification [2] (0xa2), got 0x81". The client and the passive decoder now skip it in either form.

### Tests

- Found by comparing go-mms-trace with Wireshark over public captures (ADSC Zeek MMS traces, ITI ICS-Security-Tools): the service names, the response without a service, and the primitive address.

---

## v1.6.0

**Date:** 2026-11-09
**Previous release:** v1.5.0

### Added

- **Passive decoding of captured MMS traffic: `DecodeTSDU` and `DecodePDU`.** `DecodeTSDU` decodes one transport service data unit (the user data of the COTP data TPDUs of a TSDU, as `DialOptions.RawHook` sees it) through the session, presentation and ACSE layers to the MMS PDU; `DecodePDU` decodes an MMS PDU alone. The result names the session SPDU, the presentation PPDU, an ACSE APDU (an AARE's result; an AARQ's authentication mechanism, never its credentials) and the MMS PDU: kind, invoke ID, service, and for Read, Write, GetNameList, Identify, GetVariableAccessAttributes, GetNamedVariableListAttributes, InformationReport, Initiate, errors and Reject the decoded content with the public types (`ObjectName`, `AccessSelector`, `Value`, `TypeSpec`, `DataAccessError`). Other services keep their content in `Raw`. Nothing is sent and no state is kept. `ErrNotMMS` marks a unit that is not a session SPDU. Requested by the trace analysis of otfabric/iec61850-explorer (milestone M4).

### Tests

- Every unit of a real association, client and server in both directions, decodes: association, Identify, Read with and without alternate access, Write, GetNameList, GetVariableAccessAttributes, a named variable list defined and inspected, a refused file service, an InformationReport and the conclude (unit and e2e over TCP). Release and abort, an AARQ with a password (reported as `password`, not decoded), a rejecting AARE, list-name reads, index and range selectors, write failures, reject, cancel, unmodelled services, and malformed bodies of every modelled service. `FuzzDecodeTSDU` (8 million inputs locally, no failure). `decode.go` is fully covered.

---

## v1.5.0

**Date:** 2026-11-08
**Previous release:** v1.4.0

### Added

- **`DialOptions.AllowedServices`: an allow-list of confirmed services for a client.** A request for a service that is not listed is refused before it reaches the transport: nothing is sent, the association stays usable, and the call returns an error matching the new sentinel `ErrServiceNotAllowed` (the `Metrics` request event carries the same error). Nil (the default) allows every service, as before; an empty non-nil slice refuses every confirmed request. Initiate, Conclude and Abort are association control and are never refused. It makes a client read-only in the library rather than by convention in the caller; go-iec61850 passes it through `DialOptions.MMS`. Requested by otfabric/iec61850-explorer, which must not send a state-changing service in its default mode.

### Tests

- A client allowed only Read reads a variable, is refused Write and Identify without a byte reaching the transport or a write reaching the server, keeps the association, and reports both refusals as request events; an empty list refuses Read and still concludes; a nil list writes as before.

---

## v1.4.0

**Date:** 2026-11-04
**Previous release:** v1.3.2

### Changed

- **A client now sends the ISO addressing IEC 61850 IEDs expect.** It used to omit every selector and the TPDU size unless configured, and an IED that requires them (an ABB REB500, otfabric/go-iec61850#28) refused the COTP CR with a Disconnect Request, reason 3 (address unknown). Defaults, the values libiec61850 sends:
  - COTP CR: calling and called T-selector `00 01`, TPDU size 1024 (0xC0 = 0x0A).
  - Session: calling and called S-selector `00 01`. Presentation: calling and called P-selector `00 00 00 01`.
  - ACSE: calling AP-title `1.1.1.999`, called AP-title `1.1.1.999.1`, AE-qualifier 12 each.

  A nil option takes the default; a non-nil empty selector or AP-title omits the parameter, as before (`iso.WithCalledTSelector([]byte{})`, `ISOOptions{LocalAPTitle: mms.APTitle{}}`, ...). `iso.WithMaxTPDULength(65531)` omits 0xC0 again. IEC 61850-8-1 mandates none of these values (§6.2.3.2.2 limits a T-selector to 4 octets; Table 132 lists them as SCL address parameters).
- A client refuses a T-selector longer than 4 octets (IEC 61850-8-1 §6.2.3.2.2) before dialing.
- A client accepts a CC whose responding T-selector differs from the called one (X.224 §13.3.4), for example an IED answering `0001` with `00000001` (go-cotp v1.3.0).
- An `iso.Listener` returns the CR's T-selectors in the CC, as libiec61850 servers do. It still accepts any called selector unless `WithCalledTSelector` is set; the strict comparison is byte for byte, so `0001` and `00000001` differ.

### Added

- `iso.WithMaxTPDULength`, `iso.DefaultMaxTPDULength` (1024), `iso.MaxTSelectorLength` (4).

### Tests

- The CR a default client sends, byte for byte; selectors of 1, 2 and 4 octets, omitted selectors, TPDU sizes 1024, 2048 and omitted; a 5-octet selector refused before dialing; a differing responding selector accepted; a Listener echoing absent, 1-, 2- and 4-octet selectors; a strict Listener accepting a default client and refusing an omitted, 4-octet or different called selector with reason 3; `DialOptions.Transport` selectors used by `Dial`.
- Upper-layer defaults, configured and omitted values, and the default calling AP-title and AE-qualifier decoded by a go-mms server.

### Dependencies

- go-cotp v1.3.0.

---

## v1.3.2

**Date:** 2026-11-04
**Previous release:** v1.3.1

### Fixed

- Registering a named variable, named variable list or domain re-sorted the whole name list each time, so building a server model of n variables cost O(n² log n): a 30 000-variable domain took 1.9 s, and a large IEC 61850 IED model several seconds (tens of seconds under the race detector). Names are now inserted at their sorted position (30 000 variables: 0.08 s). GetNameList order is unchanged.

---

## v1.3.1

**Date:** 2026-11-04
**Previous release:** v1.3.0

### Fixed

- v1.3.0 refused to encode the zero `time.Time` as a UtcTime, but `TypeSpec.DefaultValue` used it for every UtcTime, also inside structures and arrays. A server reading an unwritten variable that held a UtcTime (for example an IEC 61850 `Mod` with its `t`) answered with object-access-unsupported. The zero `time.Time` now encodes as the epoch, the all-zero UtcTime of an unset timestamp, and `DefaultValue` returns the epoch. Instants before 1970 or after 2106-02-07 are still rejected.
- `DefaultValue` of an ObjectIdentifier was an empty OID, which cannot be encoded; it is now `0.0`, the shortest valid one.

---

## v1.3.0

**Date:** 2026-11-04
**Previous release:** v1.2.4

### Breaking

- Requires Go 1.26 (was 1.23). Built on go-cotp v1.2.0 and go-tpkt v1.1.0. CI tests Go 1.26 and 1.27.

### Fixed

- An association whose session CONNECT or ACCEPT carried more than about 230 bytes of user data (for example an AARQ with a long ACSE password) was sent with a one-octet length indicator and could not be parsed by any peer, go-mms included. SPDUs now use the extended length form of ISO 8327-1 up to 65535 bytes, and the parser reads it.
- Invoke IDs are Unsigned32: a negative or wider invoke ID from a peer was wrapped and could match another outstanding request; it is now rejected (the server answers with a Reject). Invoke IDs from 2^31 upwards, which carry a 0x00 pad octet, were refused and are now accepted.
- A `UtcTime` value outside 1970-01-01..2106-02-07, including the zero `time.Time`, was written with wrapped seconds; encoding now fails with an error.
- BER lengths of 16 MiB or more were truncated to three octets; integers outside the int32 range were truncated; context tags above 30 lost their tag number. All now encode correctly.
- Negative alternate-access indices, DataAccessError codes and object classes, and file sizes outside Unsigned32, are rejected instead of wrapped.

### Changed

- Interop CI pins the iec61850-interop v1.1.1 images (same peer stack commits and `mms-v2` fixture as v1.0.1); shared workflows at v3.3.1.
- Retry jitter is drawn from crypto/rand. Request writes that outlive the caller's context keep its values (`context.WithoutCancel`).
- Tests: end-to-end long-password associations, a chaos test of large associations under fragmentation, invoke-ID range tests, and three new fuzz targets (BER integer and length round trips, session SPDU round trip); 60 fuzz targets in all.

---

## v1.2.4

**Date:** 2026-10-31
**Previous release:** v1.2.3

### Changed

- Tests, CI and documents only. The coverage variable `COVERAGE_MIN` is now `COVER_PKG_MIN`. Compiled binaries are gone from git history, and tags were rewritten.

---

## v1.2.3

**Date:** 2026-10-31
**Previous release:** v1.2.2

### Changed

- Tests, CI and documents only. The coverage variable `COVERAGE_MIN` is now `COVER_PKG_MIN`. Compiled binaries are gone from git history, and tags were rewritten.
- Built on go-cotp v1.1.1, go-tpkt v1.0.2.

---

## v1.2.2

**Date:** 2026-10-28
**Previous release:** v1.2.1

## Summary

Interop and documentation release; the library code is unchanged. The
interop peers' repository, otfabric/mms-interop, is now
[otfabric/iec61850-interop](https://github.com/otfabric/iec61850-interop),
and iec61850bean joins the CI matrix as a fourth stack.

## Changes

### Tests

- **iec61850bean** — iec61850-interop packages iec61850bean with IEC 61850 IED adapters only. The new `TestIEDServer_*` suite drives the go-mms client against `iec61850bean-ied-server` over plain MMS (association, name lists, data set attributes, variable access attributes, fixture reads, writes, Abort and Close). Its quirks are asserted, not skipped: no Identify and no Conclude response, and a read of an unknown name disconnects. The MMS contract suite skips for this stack.
- **iec61850-interop v1.0.1** — CI pins the v1.0.1 images (`ghcr.io/otfabric/iec61850-interop-<stack>`) for libiec61850, dscsystems, iec61850-rust and iec61850bean.

### Docs

- INTEROP.md, COMPATIBILITY.md and interop/README.md use the new repository and image names and list iec61850bean. Earlier entries in this file keep the image names they were published with.

---

## v1.2.1

**Date:** 2026-10-28
**Previous release:** v1.2.0

## Summary

Moves to go-cotp [v1.1.0](https://github.com/otfabric/go-cotp/releases/tag/v1.1.0),
which arms read and write deadlines per direction, and removes the go-mms
workaround for the shared deadline of go-cotp v1.0.4. No API changes.

## Changes

### Changed

- **go-cotp v1.1.0** (go-tpkt stays at v1.0.1). `transport/iso` no longer wraps the connection given to go-cotp (`splitDeadlineConn` and its per-direction deadline handling are removed); `Receive` passes its context to go-cotp, `Send` passes the deadline but not the cancellation of its context, so a cancelled request still never abandons a TSDU half-written.
- **Receive with an expired context** — a context that ends before any octet of the next TSDU arrived returns the context error and leaves the connection usable (it used to abort it); one that ends mid-TSDU aborts the connection. Errors caused by a context match `context.Canceled` / `context.DeadlineExceeded` without being wrapped twice. The MMS client reader and the server association timeout behave as before (`ErrClosed`, `ErrAssociationFailed` + `context.DeadlineExceeded`).

### Docs

- TIMEOUT_AND_CLOSE.md and RACE_NOTES.md describe go-cotp's per-direction deadlines; the go-cotp entry is removed from KNOWN_LIMITATIONS.md.

---

## v1.2.0

**Date:** 2026-10-28
**Previous release:** v1.1.0

## Summary

Operability and quality release. Errors are classified so `errors.Is` /
`errors.As` work across every failure path; a pluggable `Metrics` interface,
configurable retry with backoff and jitter, `Server.Shutdown`, association and
handshake timeouts and `Client.Done` / `Client.Err` are added. A cancelled
request no longer tears down its association, and a silent peer can no longer
block `iso.Listener.Accept`. Fuzzing found and this release fixes several
codec bugs (Cancel PDU tags, BinaryTime, UTCTime fractions, long-form tags).
Every package now has ≥90% test coverage, enforced in CI. All API changes are
additive.

Interop runs against three MMS peers from the mms-interop
[v0.3.0](https://github.com/otfabric/iec61850-interop/releases/tag/v0.3.0) images,
pinned by digest: libiec61850 (120 pass), dscsystems/go-iec61850 (112 pass,
8 skipped peer limitations) and iec61850-rust (120 pass).

## Changes

### Added

- **Errors** — `ErrServerClosed`, `ErrInvalidArgument`; `PhaseSession`, `PhasePresentation`, `PhaseACSE`, `PhaseMMS`; `RejectType` (with `String`) and `RejectError` for MMS Reject PDUs (it unwraps to the previous `*ProtocolError`, so `errors.Is(err, ErrProtocol)` still holds); `ServiceError.CodeName()` (ISO 9506-2 code names). Failures carry sentinel kinds without changing their messages: association → `ErrAssociationFailed`, negotiation → `ErrNegotiationFailed`, connection loss → `ErrClosed` (+ `ErrDecodeFailed` / `ErrInvalidPDU`), request deadline → `ErrInvokeTimeout` + `context.DeadlineExceeded`, argument validation → `ErrInvalidArgument`.
- **Metrics** — `Metrics` interface (`ObserveRequest`, `ObserveConnection`), `NopMetrics`, `Role`, `Service`, `RequestEvent`, `ConnectionState`, `ConnectionEvent`; set via `DialOptions.Metrics` and `ServerOptions.Metrics`. OBSERVABILITY.md has a Prometheus adapter example.
- **Retry** — `RetryPolicy` (attempts, exponential backoff, jitter, `Retryable`, `OnRetry`), `DefaultRetryPolicy`, `IsRetryable`, `Retry`; `iso.WithRetry` retries `DialTCP` and `Dial` (connect, TLS, COTP and association), honouring the context.
- **Lifecycle** — `Client.Done`, `Client.Err`, `DialOptions.RequestTimeout`, `Server.Shutdown(ctx)` (closes listeners, waits for in-flight handlers, aborts associations; `Serve` / `ListenAndServe` then return `ErrServerClosed`), `ServerOptions.AssociationTimeout`, `iso.WithHandshakeTimeout`, `iso.WithDialer`.
- `RawHookSend` / `RawHookRecv` constants for the raw PDU hook direction.

### Changed

- **Request cancellation** — a request whose context ends mid-write returns at once; the write completes in the background (an unstarted one is skipped) instead of closing the association.
- **Association timeout** — `Serve` aborts an association that has not completed its handshake within 30s by default (`ServerOptions.AssociationTimeout`; negative disables). `Serve` also closes the transport when its context is cancelled.
- **iso.Listener** — TLS and COTP handshakes run concurrently (up to 64 pending) with a 10s default timeout, so a peer that connects and stays silent no longer blocks other connections. Temporary accept errors (such as EMFILE) are retried with backoff.
- **`ServiceError.Error()`** includes the code name, e.g. `(object-non-existent)`. Compare with `errors.As` and the `Class` / `Code` fields, never the string.
- **Server error mapping** — a `*DataAccessError` returned by a Read/Write callback is sent with its code (other errors: temporarily-unavailable, as before); a `*ServiceError` from a handler is sent as returned; a malformed Status request gets the invalid-request service error.
- **`Value.Equal`** compares floats bitwise (all NaNs equal, `+0` ≠ `-0`).
- Logs carry `role` and `remote_addr`; requests are logged at debug level with `service`, `invoke_id`, `duration` and `error`. Messages are prefixed `mms:` / `iso:`.

### Fixed

- **Cancel PDUs** — cancel-Request/Response/Error use tags `[5]`, `[6]`, `[7]` (the tag constants were wrong).
- **BinaryTime** — values below one day encode in the 4-octet TimeOfDay form (previously not re-encodable after decoding); the decoder rejects a millisecond-of-day ≥ 86 400 000.
- **UTCTime** — the fraction of a second round-trips losslessly.
- **GeneralizedTime** — a fractional second accepted on decode is kept on encode (it was dropped); whole seconds encode as before.
- **Long-form tags** — MMS PDUs with a long-form outer tag are rejected; tag numbers above 30 encode correctly.
- **Deadline classification** — an I/O timeout caused by a context deadline is reported as `context.DeadlineExceeded` even when the connection deadline fires just before the context's timer (association timeout, ISO transport).
- **Full-duplex deadlines** — go-cotp v1.0.4 arms a both-direction deadline around each read and write; a write deadline could cut a concurrent read (`read tpkt header: i/o timeout`). transport/iso now uses per-direction deadlines.
- **`Client.Abort`** honours its context; closing a transport whose deadline already fired no longer returns a timeout error.
- Server callback errors that are not wire errors no longer reach the error-code encoder (possible panic path).

### Tests

- Coverage ≥90% in every package and in total, enforced by `scripts/coverage-gate.sh` (`make coverage`, CI quality job).
- `internal/chaos`: fault-injecting `net.Conn` / `net.Listener` (delays, chunked I/O, bandwidth limit, drops, resets, stalls). `e2e` chaos tests (lossy, drops with reconnect via `Retry`, slow peer) and a concurrent stress test under `-race`; `make chaos`.
- 57 fuzz targets, including `FuzzValueCodec`, `FuzzServerDispatch`, `FuzzServerSession` and new session/presentation/ACSE, codec and BER targets; `scripts/fuzz.sh` discovers them (`make fuzz`, `make fuzz-short` in `make check` and CI).
- Interop is stack-parametrized (`MMS_INTEROP_STACK`, `make interop-all`): one test body per scenario, run in CI against libiec61850, dscsystems/go-iec61850 and iec61850-rust from mms-interop v0.3.0. Peer limitations are explicit per-stack quirks or skips with reasons (INTEROP.md). New `TestClient_PeerDisconnect` (Done/Err) and `TestServer_Shutdown`.

### Docs

- ERRORS.md, OBSERVABILITY.md, TIMEOUT_AND_CLOSE.md, API.md, README.md, LIMITS.md, KNOWN_LIMITATIONS.md, COMPLIANCE.md, INTEROP.md, RACE_NOTES.md and RELEASE_CHECKLIST.md updated; PROGRESS.md replaced by a current-status summary. Removed stale PLAN.md, REQUIREMENTS.md, extract_c_functions.py and mms_functions.csv.

---

## v1.1.0

**Date:** 2026-10-28
**Previous release:** v1.0.7

## Summary

Fixes FileDirectory against conforming servers ([#2](https://github.com/otfabric/go-mms/issues/2))
and fifteen further wire and behaviour bugs. All of them were found by
extending the tests to the whole public API: a new `e2e` package runs every
exported method between a go-mms client and server, and the libiec61850
interop suite now covers files, journals, reports, Status, alternate access,
every NVL scope and both abort directions. Both suites fail when a new public
method has no test. No exported API is added or removed; some error codes and
edge behaviours change (see Changed).

Requires the mms-interop v0.2.0 adapters (files, journals, reports, Status,
alternate access, abort). CI pulls
`ghcr.io/otfabric/mms-interop-libiec61850@sha256:0ce17d8471eda3a3ef8949a5819b44359a2aeaec23695fee06c5dbea083f0391`
from that [release](https://github.com/otfabric/iec61850-interop/releases/tag/v0.2.0).

## Changes

### Fixed

- **FileDirectory** ([#2](https://github.com/otfabric/go-mms/issues/2)) — `listOfDirectoryEntry [0]` is an EXPLICIT tag; the server now encodes the inner SEQUENCE OF, and the client accepts both forms.
- **FileDelete request** — the file name is the direct content of `[76] IMPLICIT FileName`; the extra wrapper made libiec61850 reject the request.
- **ReadJournal response** — entries include the mandatory `originatingApplication`; the client skips it on decode.
- **TypeDescription objId** — the tag is `[15]`, not `[8]` (which does not exist). The server can now describe and register GeneralizedTime `[11]`, BCD `[13]` and ObjectIdentifier `[15]` variables; it previously failed to encode their type.
- **OBJECT IDENTIFIER** — first-subidentifier decoding follows X.690 §8.19.4 (first arc 2 with a second arc ≥ 40 decoded wrongly); invalid arcs are rejected on encode.
- **BinaryTime** — instants outside 1984-01-01…2163-06-05 fail to encode instead of silently wrapping the 16-bit day count. Applies to `NewBinaryTime` values and journal start, stop, after and occurrence times.
- **FileOpen `initialPosition`** — the server ignored it; reads now start at the requested offset, and a position past the end returns File / position-invalid.
- **Server responses and the negotiated PDU size** — FileRead, FileDirectory, GetNameList (including journals) and ReadJournal responses are sized to the negotiated maximum; lists continue on the next request with `moreFollows`. A response that cannot fit returns ServiceError Resource / other instead of an oversized PDU.
- **PDU size checks** — client and server measured the session/presentation-framed frame instead of the MMS PDU, rejecting valid PDUs close to the limit.
- **Client hang** — a request issued while the reader loop was exiting could wait until its context expired; it now fails immediately.
- **Peer abort / release** — when the peer aborts or releases the association, or the connection drops, pending and later calls fail with an error matching `ErrClosed`.
- **`ServerConn.Abort`** — sends ACSE ABRT and now also closes the connection; previously the association stayed open.
- **`iso.Listener.Accept` cancellation** — returns as soon as the context is cancelled instead of after the next 500 ms poll.
- **Unknown file times** — a zero `FileEntry.LastModified` or `FileAttributes.LastModified` is omitted from FileDirectory and FileOpen responses (the field is OPTIONAL). It was sent as `00010101000000Z`, which libiec61850 clients read as 18446744073709551616 ms.
- **Empty / oversized alternate access** — a File/Read/Write `[5]` with no selectors, an empty component name, or a component longer than 1024 bytes is rejected (libiec61850 1.6.2.1 LIB61850-572 / LIB61850-566). `FileDirectoryAll` already stops on `moreFollows` with no entries (LIB61850-579).

### Changed

- **Unknown domain or variable in Read/Write** — the server answers DataAccessError `object-non-existent` (10) instead of `object-undefined` (4), matching libiec61850. Alternate-access mismatches keep `object-undefined`.
- **GetNameList of an unknown domain** — the server returns ServiceError Access / object-non-existent instead of an empty list. Journal name lists are still delegated to the `JournalProvider`.

### Tests

- **`e2e/`** (runs in `go test ./...`) — every exported `Client`, `Server`, `ServerConn` method and `Value` constructor exercised between a go-mms client and server over ISO transport, including paging under small PDU sizes, both device directory conventions and entries without `lastModified` (checked on the wire), authentication, per-association variables, reports, UnsolicitedStatus and both abort directions. `TestAPICoverage` fails when a method or constructor has no test.
- **`interop/`** — 117 tests against libiec61850 `v1.6.2.1-89-g6e265c54` in both directions (from 53). `TestInteropCoverage` fails when a public method or a dispatched server service has neither an interop test nor a documented exemption. Peer limitations (listOfVariable reports, FileOpen initial position, bulk NVL delete, ObtainFile role reversal) are asserted, not skipped.
- Unit tests for the fixed encodings, and libiec61850-encoded wire vectors in `internal/pdu/peer_vectors_test.go`.

### Docs

- API.md: File and Journal signatures, directory listing conventions seen on devices (flattened `/` paths vs per-level listings with `dir\` entries) and optional `lastModified`; the same on the `FileDirectoryEntry` godoc.
- INTEROP.md matrix and coverage guard, COMPLIANCE.md interop column, KNOWN_LIMITATIONS.md (BinaryTime range, Real/BooleanArray type descriptions, OID arcs, ObtainFile role reversal, client UnsolicitedStatus), ERRORS.md (`ErrClosed`, unknown-object codes).

---

## v1.0.7

**Date:** 2026-07-30
**Previous release:** v1.0.6

## Summary

Patch release: bump go-cotp to v1.0.4 (pulls go-tpkt v1.0.1). No public API
surface or behavioural changes.

## Changes

### Dependencies

- **go-cotp** — `v1.0.3` → **v1.0.4**
- **go-tpkt** (indirect) — `v1.0.0` → **v1.0.1**

### Unchanged

- No API, wire, or behavioural changes. Import path remains `github.com/otfabric/go-mms`.

---

## v1.0.6

**Date:** 2026-07-30
**Previous release:** v1.0.5

## Summary

Documentation clarification for logger configuration and outstanding-request /
concurrency behaviour, a go-cotp bump, a small ReadJournal empty-name guard,
and a large unit-test coverage pass (non-example ~**94%**). No public API
surface changes.

## Changes

### Changed

- **Logger docs** (OBSERVABILITY.md, DialOptions/ServerOptions godoc) — MMS
  (`DialOptions.Logger` / `ServerOptions.Logger`) and ISO (`iso.WithLogger`)
  are independent; neither inherits from the other. Fixed `iso.Listen` example
  signature (`Listen(addr, opts...)`).
- **Outstanding / concurrency docs** (`doc.go`, Client godoc, LIMITS.md,
  KNOWN_LIMITATIONS.md, RACE_NOTES.md, API.md) — write serialization vs
  multi-outstanding wait clarified; negotiated MaxOutstanding* defaults are
  **5** (not 8); values are proposed/negotiated and exposed but **not**
  enforced as a runtime pending-request limit. Removed incorrect
  “one in flight / pipelining unsupported” claims.
- **API.md DialOptions** — aligned with `options.go` (`RawHook`, ISO field
  names, `Authenticate` on server).
- **README** — documentation links cleaned up.
- **ReadJournal** — reject empty journal identifier when marshaling
  time-range / start-after requests (`encodeJournalName`).

### Dependencies

- **go-cotp** — `v1.0.2` → **v1.0.3** (docs-only upstream release).

### Build / tooling

- **Makefile** — exports `GOWORK=off`.

### Tests

Broad coverage lift across client, server, and internal packages (non-example
module coverage ~**94%**). Notable additions:

- **Client** — reader loop / dispatch / info-report conversion; `Read` /
  `Write` / `ReadVariables` / `WriteVariables` / convenience accessors;
  NVL / GetNameList / GetVariableAccessAttributes / Define·Get·Delete NVL
  (including DeleteAllDomain/VMD) protocol-mismatch, closed-client, and
  validation edges; wire helpers (`typeSpecFromWire`, `valueToDataValue`,
  scopes).
- **Server** — `ListenAndServe`, Identify/Status/GetNameList/Read/Write/NVL
  and file-service handler edges; alternate-access read/write/patch helpers
  at full coverage.
- **ISO / stack** — `iso.WithClientDialOptions` / `WithLogger` / `RemoteAddr` /
  `isClosed`; isostack associate/data/release decode errors (session,
  presentation, context, APDU type); presentation parse edges; session PGI
  length helpers.
- **ACSE / BER / ASN.1** — AARE/AARQ/EXTERNAL/RLRQ/ABRT and OID marshal
  edges; berutil / asn1util long-form length and high tag-number encodings.
- **PDU / codec** — initiate/status/cancel/choice/mmspdu classify paths;
  Read/Write (list-of-variable, alternate access, list-name) marshal error
  matrix; ReadJournal request/response parse edges; TypeSpec / NVL /
  alternate-access decode; `server_helpers` request/response
  marshal+unmarshal error matrix (fully covered).
- **servermodel / serverconn** — stale NVL order cleanup; abort/cancel
  handling.

### Unchanged

- Silent-by-default `slog` / discard handler behaviour.
- Invoke tracker and sendMu implementation (docs corrected to match code).

Import path remains `github.com/otfabric/go-mms`.

---

## v1.0.5

**Fix**: 32-bit / linux armv7 builds failed because `fmt.Errorf` arguments used the untyped constant `math.MaxUint32` (does not fit in 32-bit `int`). Cast to `uint32` in `internal/pdu` file open/directory size error messages.

- Added Makefile `test-armv7` (compile `./internal/pdu` for `GOOS=linux GOARCH=arm GOARM=7`) and wired it into `make check`.

No API changes. No breaking changes.

Import path remains `github.com/otfabric/go-mms`.

---

## v1.0.4

Documentation and code-quality hardening. No API changes, no behavior changes.

### Dependencies

- Bumped `github.com/otfabric/go-cotp` from **v1.0.1 → v1.0.2** (documentation and lint hygiene; no API or behavior changes).

### Documentation — complete public API reference covering `Client`, `Server`, value constructors
  and accessors, `TypeSpec`, `ObjectName`, access selectors, all error types, transport interfaces,
  dial/server options, authentication, and deprecated symbol table.
- Added link to `API.md` as the first entry in the `README.md` Documentation section.
- Removed blanket `errcheck` and `staticcheck SA2002` exclusions from `.golangci.yml`; all
  underlying code issues were fixed instead (see below).

### Linting and code quality

- **`golangci-lint` exclusion-free**: removed the blanket `errcheck` suppression for test files
  and the dead `SA2002` test-file exclusion.
- Fixed ~200 unchecked error returns across all test files:
  - Cleanup calls (`client.Close`, `ln.Close`, `tr.Close`, goroutine `srv.ListenAndServe`, etc.)
    now use explicit `_ = ...` or `defer func() { _ = ... }()` to document intentional dismissal.
  - Setup calls (`srv.RegisterVariable`) in `altaccess_test.go` and `nvl_value_test.go` now check
    errors with `t.Fatal`.
- Fixed real `SA2002` issue in `concurrency_test.go`: `mockServer` methods called from goroutines
  replaced `s.t.Fatalf` with `s.t.Errorf` + `return` (goroutine-safe test failure reporting).
- Added `vuln` target (`govulncheck`) to `Makefile` and wired it into `make check`.

No API changes. No breaking changes.

Import path remains `github.com/otfabric/go-mms`.

---

## v1.0.3

**Added**: Transport fault injection tests (`transport/iso/fault_test.go`).

Five new tests covering real-world transport failure scenarios:

- `TestFault_MidResponseDisconnect` — server closes TCP mid-response; client Read returns an error quickly rather than hanging indefinitely.
- `TestFault_TruncatedTPDU` — client sends a TPKT header announcing 100 bytes but delivers only 3 then closes; server recovers without panic or deadlock.
- `TestFault_IdleConnectionClosure` — server closes an idle connection; next client operation detects the dead peer.
- `TestFault_ConnectToClosedPort` — `iso.Dial` returns an error on connection refused rather than hanging.
- `TestFault_ConcurrentRequestAfterDisconnect` — 8 concurrent goroutines all receive errors after confirmed disconnect; none hang indefinitely.

**Race detector**: `go test -race ./...` passes cleanly.

---

## v1.0.2

**Fixed**: `Server.handleWrite` now propagates specific `DataAccessError` codes from write handlers.

Previously, any error returned by a variable write handler that was not a `*DataAccessError` was mapped to `TemporarilyUnavailable`. A `*DataAccessError` with a non-`None` code was also silently coerced to the same value. Write handlers (e.g. those installed by `go-iec61850`'s `ReportEngine.HandleRCBWrite` or `RegisterControl`) can now return precise codes such as `DataAccessErrorObjectAccessDenied` or `DataAccessErrorTypeUnsupported`, which are carried verbatim to the client in the `WriteResponse`.

**Added**: Invoke-ID edge-case tests in `internal/invoke/tracker_test.go`.

New unit tests covering correctness at the boundary of the `Tracker` protocol:
- `TestInvokeIDWraparound` — ID counter wraps from `0xFFFFFFFF` through `0` (skipped) to `1`; ID `0` is never issued.
- `TestOutOfOrderResponses` — responses completed in reverse allocation order are each delivered to their correct channel.
- `TestResponseForUnknownInvokeID` — `Complete` on an unknown ID is a no-op, not a panic.
- `TestLateResponseAfterCancel` — a `Complete` that races with `Cancel` is safely discarded.
- `TestConcurrentAllocate` — 100 goroutines allocate concurrently; all receive unique, non-zero IDs.

---

## v1.0.1

**Added**: `Server.SetVariableRead(domain, itemID, fn)` — replaces the read handler of a previously registered domain-scoped variable at runtime. Intended for post-registration configuration such as installing control-model-specific read handlers on CO attributes (e.g. `SBO[CO]` for SBO-normal controls) after the server model has been fully built.

---

## v1.0.0

**Changed**: `DataAccessErrorCode` constants realigned to ISO 9506-2 wire values.

The constants were previously offset by one from the MMS ASN.1 `data-access-error` ENUMERATED. They now match the wire encoding exactly (0–11). `DataAccessErrorNone` is now `-1`, a Go-internal sentinel that is never encoded on the wire. Names have been corrected: `DataAccessErrorTypeMismatch` → `DataAccessErrorTypeUnsupported`, `DataAccessErrorObjectExists` → `DataAccessErrorObjectAttributeInconsistent`. New constants added: `DataAccessErrorObjectNonExistent` (10), `DataAccessErrorObjectValueInvalid` (11). Old names are retained as deprecated aliases.

**Changed**: `AccessResult` and `WriteAccessResult` semantics clarified.

- `AccessResult.Value == nil` is now the authoritative signal for a per-variable error (previously `ErrorCode != 0`, which silently swallowed wire value 0 = `object-invalidated`).
- `AccessResult.ErrorCode` is `DataAccessErrorNone` on success and a validated wire code on error.
- `WriteAccessResult.ErrorCode` follows the same invariant.

**Added**: `encodeDataAccessError` / `decodeDataAccessError` helpers with validation.

All paths that previously cast raw wire integers to `DataAccessErrorCode` now go through `decodeDataAccessError`, which rejects out-of-range values. The server uses `wireErrCode()` (panics on sentinel/invalid codes) to catch accidental misuse at development time.

**Fixed**: BER tag correctness across Read, Write, and NVL PDUs.

- `ReadRequest.variableAccessSpecification` is now wrapped in the `[1] EXPLICIT` outer tag (`0xa1`) as required by the MMS ASN.1 definition.
- `ReadResponse.listOfAccessResult` now uses `[1] IMPLICIT` tag `0xa1` instead of the legacy universal `SEQUENCE` (`0x30`).
- `WriteRequest.listOfData` now uses `[0] IMPLICIT` tag `0xa0` instead of `0x30`.
- `VariableSpecification.name` is now wrapped in `[0] EXPLICIT` (`0xa0`) per ISO 9506-2 §15.4.
- `DeleteNamedVariableList-Response` fields `numberMatched`/`numberDeleted` now use `[0] IMPLICIT` (`0x80`) and `[1] IMPLICIT` (`0x81`) instead of `UNIVERSAL INTEGER` (`0x02`).
- `InitiateRequestPDU` and `InitiateResponsePDU` are now encoded as bare SEQUENCE fields (IMPLICIT outer tag) rather than double-wrapped; a compatibility path accepts both forms on decode.
- `DefineNamedVariableList-Response` is now encoded as primitive (`0x8b 0x00`) rather than constructed.

**Changed**: `codec.UnmarshalInner` replaced by `codec.UnmarshalImplicitSequence` and `codec.UnmarshalExplicit`.

`UnmarshalImplicitSequence` reconstructs the `0x30` wrapper that Go's `encoding/asn1` requires when decoding an IMPLICIT SEQUENCE. `UnmarshalExplicit` handles the EXPLICIT case where `raw.Bytes` already contains the full inner TLV. The old name is gone; all call sites have been updated.

**Added**: `codec.MarshalSequenceContent` and `codec.MarshalMmsPduBareSequence`.

`MarshalSequenceContent` strips the `0x30` wrapper from an `asn1.Marshal` result, producing bare SEQUENCE fields for IMPLICIT tags. `MarshalMmsPduBareSequence` is the MMS PDU entry point for IMPLICIT-tagged PDUs.

**Added**: `pdu.MarshalIdentifyResponse`, `pdu.MarshalStatusResponse`.

Server-side marshal helpers for Identify and Status responses. Both emit bare SEQUENCE fields (IMPLICIT tag). The `server.go` and `mms_test.go` mock server now use these instead of duplicating the ASN.1 struct inline.

**Changed**: `pdu.MarshalWriteResponse` signature.

The parameter type changed from `[]int` (integer sentinel) to `[]pdu.WriteResult` (`{Success bool; Code int}`), eliminating the ambiguity between wire value 0 (`object-invalidated`) and a success sentinel.

**Fixed**: Server-side ConfirmedError access-class codes.

`svcErrObjectNonExistent` corrected from `0` to `2` and `svcErrObjectAccessDenied` from `1` to `3`, matching the `mms-extended.asn1` `AccessError` ENUMERATED.

**Added**: `ServerConnFromContext` exported helper.

Exports the previously unexported `serverConnFromCtx` so that variable read/write handlers can access the `*ServerConn` from the request context.

**Changed**: COTP transport delegated to `go-cotp` v1.0.0.

The hand-rolled COTP CR/CC handshake, TPKT framing, and `cotpTransport` implementation have been replaced by `cotp.Connect` / `cotp.Accept` and `cotp.Conn.WriteTSDU` / `ReadTSDU`. The internal `sendTPDU`/`readTPDU` helpers, `tpkt.Reader`/`tpkt.Writer`, and per-listener `sourceRef` counter are removed. Error types from handshake failures are now `cotp.ErrConnectionRefused`, `cotp.ErrHandshake`, and `*cotp.RejectionError`.

**Changed**: Dependency updates.

- `github.com/otfabric/go-cotp` v0.1.5 → v1.0.1
- `github.com/otfabric/go-tpkt` v0.1.3 → v1.0.0 (indirect)

**Added**: Bidirectional interoperability test suite against libiec61850.

`interop/` now contains a self-contained harness (`harness_test.go`) and two test files:
- `libiec61850_client_test.go` — go-mms client ↔ libiec61850-mms-server adapter: 21 scenarios covering all primitive types, array, structure, multi-variable read/write, NVL define/read/delete, negative cases, and reconnect.
- `libiec61850_server_test.go` — libiec61850-mms-client ↔ go-mms server: matching bidirectional coverage.

Tests start Docker containers from the [mms-interop](https://github.com/otfabric/iec61850-interop) adapter images, wait for a JSON readiness event, run assertions, and tear down. No pre-running containers or manual steps are required. Gated behind `-tags=interop`; run with `make interop`.

**Added**: `make interop` target and CI workflow.

`Makefile` gains an `interop` target (`go test -tags=interop -v -timeout 300s ./interop/...`). `.github/workflows/interop.yml` runs the suite on every push and PR using a pinned digest for the libiec61850 adapter image pulled from GHCR.

**Added**: `interop/testdata/interop.json` fixture.

Canonical fixture defining the `interop` domain with ten typed variables (`boolean`, `integer`, `unsigned`, `float32`, `visible-string`, `octet-string`, `bit-string`, `utc-time`, `array`, `structure`) and server identity. Synchronized with the pinned adapter image version.

**Changed**: `INTEROP.md` rewritten; `interop/README.md` updated.

Both documents now describe the Docker-based harness architecture, environment variables (`LIBIEC61850_IMAGE`, `MMS_SERVER_BINARY`, `MMS_CLIENT_BINARY`, `MMS_FIXTURE`), and the full MMS compatibility matrix (28 capabilities, bidirectional).

---

## v0.1.5

**Changed**: Open-source release under the MIT License.

- Added root `LICENSE` file (MIT, Copyright (c) 2026 OT Fabric).
- Added `// SPDX-License-Identifier: MIT` to all first-party Go source files.
- Updated README license section to reference the MIT License.

**Changed**: README improvements for public release.

- Standardized badge block (Go, pkg.go.dev, License, CI, Codecov, Release).
- Added pkg.go.dev documentation badge.
- Removed Go Report Card badge and Codecov upload token from badge URLs.
- Added table of contents.

**Changed**: Dependency updates.

- `github.com/otfabric/go-cotp` v0.1.4 → v0.1.5
- `github.com/otfabric/go-tpkt` v0.1.2 → v0.1.3

No API or behavior changes.

---

## v0.1.4

**Changed**: Increased minimum required Go version to 1.23 (was 1.21). All documentation, CI, and go.mod references updated accordingly. No code changes.

---

## v0.1.3

**Fixed**: Race condition in `Client.Close` / conclude handshake.

When the reader loop received a `ConcludeResponse`, it signaled `concludeCh` and then returned (closing `readerDone`). Because Go's `select` picks randomly among ready cases, `conclude()` could non-deterministically hit the `readerDone` case and return a spurious `"connection closed before conclude response"` error. The fix drains `concludeCh` when `readerDone` fires before reporting failure.

**Changed**: Lint configuration and code quality.

- Restored sensible test-file exclusions in `.golangci.yml` for `errcheck` and `staticcheck` SA2002.
- Fixed `godot` comment punctuation in `internal/acse` and `internal/presentation`.
- Fixed `exhaustive` switch in `internal/acse` (missing `default` case for `AuthMechanism`).
- Fixed `errcheck` in `transport/iso` (unchecked `SetDeadline` / `SetWriteDeadline` / `SetReadDeadline` return values).
- Fixed `staticcheck` ST1023 redundant type declarations in test files.
- `make check` now passes cleanly.

---

## v0.1.2

**Changed**: Lowered minimum required Go version to 1.21 (was 1.22). All documentation, CI, and go.mod references updated accordingly. No code changes.

This release ensures compatibility with Go 1.21. No new features or bugfixes are included.

---

## v0.1.1

**Changed**: Add UTCTime Quality Byte Support — completed across all 4 layers.

- PDU layer (internal/pdu/data.go): Added TimeQuality uint8 to DataValue. Updated encodeUTCTime to write the quality byte and decodeUTCTime to return it (previously hardcoded 0x00 / discarded).
- Public Value type (value.go): Added timeQuality field, UTCTimeQuality() accessor, and NewUTCTimeWithQuality(t, quality) constructor. Updated NewUTCTime(t) to default to 0x0a (matching C reference). Updated Clone, Equal, and String to handle quality.
- Wire conversion (mms.go): Updated valueToDataValue and dataValueToValue to thread the quality byte between public and internal representations.
- Public constants (value.go): Added 5 named constants — UTCTimeQualityLeapSecondsKnown (0x80), UTCTimeQualityClockFailure (0x40), UTCTimeQualityClockNotSynchronized (0x20), UTCTimeQualityAccuracyMask (0x1F), UTCTimeQualityAccuracyUnspecified (0x1F).

---

## v0.1.0

**Changed**: N/A

Initial release.

---
