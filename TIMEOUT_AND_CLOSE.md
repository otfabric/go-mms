# Timeout, Cancellation, and Shutdown Semantics

This document describes how go-mms handles context cancellation, timeouts, and connection shutdown.

## Client shutdown

### Close

`Close(ctx)` performs an orderly shutdown:

1. Marks client as closed (idempotent — second call returns nil), and takes the InformationReports queued for the handler out at once (counted in `ReportStats.Discarded` and `CloseStats.DiscardedReports`)
2. Cancels all pending requests via `tracker.CancelAll(ErrClosed)`
3. Sends a ConcludeRequest and waits for ConcludeResponse, within `ctx` and at most `DialOptions.ConcludeTimeout` (zero or negative → 5 s; since v1.19.0, before which only `ctx` bounded it). When the bound ends the transport is closed, which also fails a request write stuck behind a peer that stopped reading and releases the write lock; `Close` then returns an error matching `context.DeadlineExceeded` (or `ctx`'s error)
4. Releases the association (ISO 9506-2 Annex A.1.2.1): sends a Session FINISH carrying an ACSE RLRQ and waits for the DISCONNECT carrying the RLRE, bounded by `ctx` and `DialOptions.ReleaseTimeout` (zero → 2 s; negative skips the release, the behaviour before v1.8.0). A server that closes the transport, aborts, or does not answer in time still yields a successful `Close`; any other answer is aborted. The transport is closed when the release timeout expires, so a stalled peer cannot hold `Close`
5. Cancels the reader loop and closes the transport
6. Drains, within `ctx` and at most `DialOptions.DrainTimeout` (zero or negative → 5 s): waits for the reader to end and for the report and observation delivery goroutines to deliver what they hold (see below)

If `ctx` ends during conclude or release, the shutdown still completes — the exchange is abandoned, the transport is closed, and `Close` returns an error matching the context error.

A Conclude-ErrorPDU makes `Close` abort the association (ISO 9506-2 §24.3: a failed Conclude leads to M-U-ABORT) and return an error carrying the `*ServiceError` (class `conclude`, e.g. `further-communication-required`).

### Abort

`Abort(ctx)` performs an immediate shutdown:

1. Marks client as closed and discards the queued InformationReports, as `Close` does
2. Sends a user abort (best-effort, bounded by `ctx`: when `ctx` is done the transport is closed, which fails a stuck send): Session ABORT carrying an ARU-PPDU with an ACSE ABRT, source acse-service-user (ISO 8823-1, ISO 8650-1)
3. Cancels all pending requests via `CancelAll(ErrClosed)`
4. Cancels the reader loop, closes the transport, discards the optional observations at once (everything but the `ConnectionClosed` observation and its own record) and drains the rest within the same bounds as `Close`

No ConcludeRequest/ConcludeResponse handshake occurs.

### Idempotency

Both `Close` and `Abort` are safe to call multiple times, including concurrently. The second call is a no-op.

### Detecting the end of an association

`Client.Done()` returns a channel closed when the association has ended: after `Close` or `Abort`, when the peer concludes, releases or aborts, or when the connection is lost or fails to decode. `Client.Err()` returns nil while the association is up and afterwards the reason it ended (always matching `ErrClosed`). Pending and later requests fail with an error matching `ErrClosed`. When the reader stops on its own (connection lost, undecodable or oversized PDU, peer release, or a Conclude-Response or Conclude-ErrorPDU that no `Close` asked for, which also matches `ErrProtocol`) it also closes the transport, so a write stalled on the dead connection fails and `Close` does not wait for its context. A request is not written once the reader has stopped, nor once `Close` or `Abort` has started: no request follows the Conclude-Request (ISO 9506-2 clause 8.4).

Since v1.25.0 an end of the association that no `Close` or `Abort` asked for (the reader stopped, a write failed, or `AbandonedRequestTimeout` passed) does not wait for the transport's `Close`: the reader's context is cancelled first, `Done` is closed and `Err` set when the reader has ended, and the `Close` runs on a goroutine of its own. One that has not returned within `DialOptions.DrainTimeout` is counted in `CloseStats` (`Abandoned`, and `Running` until it returns) and logged (`mms: transport Close not returned`). Before, the reader, or the `AbandonedRequestTimeout` timer, waited for that `Close` without a bound, and `Done` stayed open meanwhile.

Since v1.19.0 `Close` and `Abort` never wait for application code past a bound of their own and run none on their goroutine (`TestReviewQ3_CloseBoundedWithoutDeadline`, `TestReviewR2_EndLogDoesNotHoldCloseAbortShutdown`, `TestReviewR3_CustomTransportBoundedByClose`). The reader runs no application code at all: the `InformationReport` handler and the deprecated interceptor run on the report delivery goroutine; the `RawHook`, the `Metrics` observations and the records of `DialOptions.Logger` (the reader's, those of `Close` and `Abort`, and those of the client's timers) on the observation delivery goroutine. The drain follows these rules (policy 1.8, lifecycle "abandoned callbacks"):

- The bound is the earlier of `ctx` and `DialOptions.DrainTimeout` (5 s by default), so `Close(context.Background())` is bounded too. The transport is closed first, which ends a reader in a `Transport.Receive` that honours `Close`; the transport's `Close` runs on a goroutine of its own and is waited for only within the bound, so with `ctx` already done the transport is closed right after `Close` or `Abort` returned (`TestClose_ExpiredContextClosesTransport`), and one that does not return is abandoned and accounted.
- Application code that a delivery goroutine is running is waited for by `Close` within the bound, and what is queued behind it delivered; past the bound it is abandoned and accounted until it returns (since v1.21.0; before, `Close` abandoned a callback that was running when it was called at once and discarded the queue behind it). `Close` called from such a callback, of this client or another, recognises it by a frame of the library on its goroutine's stack (`runApp`, never inlined; no goroutine identity): it does not wait for the delivery goroutines, counts the callback running on each as abandoned, returns, and the queue drains behind the callback on its own delivery goroutine within the same bound; at the bound a timer discards what is still queued and abandons a callback still running, both counted. No goroutine of the library is left waiting for that bound after `Close` returned (since v1.23.0; before, one waited up to `DrainTimeout`). When the frame is not found (a callback that waits for another goroutine calling `Close`), `Close` waits as above and returns at the bound. `Abort` never waits for application code that was running when it was called: it may be the caller. It is abandoned at once and accounted until it returns.
- What is queued is delivered within the bound: the `ConnectionClosed` observation (on a goroutine of its own since v1.27.0: after the release it waits for what was queued before it at most 1 s; when the bound ends first it is delivered then, for which `Close` and `Abort` wait up to 100 ms more) and the record `mms: closed` or `mms: aborted` (which carries `abandoned_callback` when something was abandoned) included. When the bound ends, what is still queued, and what is queued later, is discarded at once and its payload released; the callback still running, a reader still in `Transport.Receive` and a `Transport.Close` still running are abandoned.
- `Client.CloseStats` accounts both: `DiscardedObservations`, `DiscardedReports`, `Abandoned` and `Running` (the abandoned goroutines that still run). `Done` is closed when the reader has ended, which may be after `Close` returned when it abandoned the reader.

The `InformationReport` handler may call `Close`, which completes the Conclude and the release at once. Once `Close` or `Abort` has started no further report is delivered: the reports queued then and later are discarded at once (counted in `ReportStats.Discarded`), so a reader that waits for room (`ReportWait`) goes on and `Close` reads the Conclude-Response. When the peer ends the association, the reports already queued are delivered.

Reconnecting is left to the caller; `mms.Retry` with a `RetryPolicy` (or `iso.WithRetry` on `iso.Dial`) provides backoff with jitter. See the `Retry` doc comment for a reconnect loop.

## Context cancellation and timeouts

### During association (Dial / NewClient)

`ctx` bounds the whole association. With `iso.Dial`, it also bounds the TCP connect and the TLS and COTP handshakes. The ISO transport maps a deadline to the connection's read/write deadline and cancellation to an immediate deadline, so both a deadline and a cancel-only context unblock promptly.

With `iso.WithRetry`, one attempt covers TCP connect, TLS and COTP handshakes and the MMS association; attempts are retried with backoff until the policy gives up or `ctx` is done. Errors `mms.IsRetryable` classifies as permanent (rejected association, authentication failure, invalid argument, `context.Canceled`) are returned at once.

### Request timeout

`DialOptions.RequestTimeout`, when positive, bounds every confirmed request; an earlier deadline on the request context still wins. A request whose deadline expires fails with an error matching both `ErrInvokeTimeout` and `context.DeadlineExceeded`. A cancelled request context yields `context.Canceled`. Zero (default) means requests wait until their context is done or the association ends.

### Waiting for an outstanding-request slot

The client keeps at most the negotiated max-services-outstanding-calling confirmed requests outstanding (ISO 9506-2 clause 8.2). A request made at the limit waits for a slot, first come first served; the wait is part of the request and bounded by the same context (and `RequestTimeout`). A request whose context ends while it waits is never sent. `Close`, `Abort` and a lost association end the waiters with `ErrClosed`. With `MMSOptions.FailFastOutstanding` a request at the limit fails at once with `ErrMaxOutstanding` instead.

### During confirmed request send

Request writes are detached from the cancellation of the request context, not from its deadline. Abandoning a PDU half-written would corrupt the stream for every other request on the association, so:

- The write runs on its own goroutine, serialized with other writes; the caller returns as soon as `ctx` is done.
- A write that has not started when `ctx` ends is skipped, also when its deadline passes while it waits for an earlier write: nothing of it is on the wire, and the association stays usable.
- A write in progress continues in the background; its response, if any, is discarded as a late response.
- The transport's `Send` receives a context with the request's deadline (the earlier of the caller's deadline and `RequestTimeout`) and without its cancellation, so a write to a peer that stopped reading ends at that deadline.
- A write that **fails**, or that the deadline cuts, leaves the association unusable: the transport is closed, the reader stops, `Done` closes and all pending and queued requests fail with `ErrClosed`.

A request's context being cancelled mid-write therefore does not tear down the association; its deadline passing mid-write does. A request without any deadline (no deadline on `ctx` and `RequestTimeout` zero) has an unbounded write: against a peer that stopped reading it stays blocked until `Close`, `Abort` or the connection ends. Set `RequestTimeout` or a deadline to bound it.

`ServerConn.SendInformationReport` and the other unsolicited sends of the server follow the same rule, with one more bound: the earlier of the deadline of `ctx` and `ServerOptions.WriteTimeout` bounds the write, and a write that fails or is cut ends the association.

A response, error or Reject from the peer completes only a request already written. A request still waiting to be written is answered only by its own response, and one that `Close`, `Abort` or a lost association ends while it waits is not sent.

### While waiting for response

`sendConfirmed` selects on the response channel, `ctx.Done()` and the reader's exit. On `ctx` done the context error is returned (`ErrInvokeTimeout` + `context.DeadlineExceeded`, or `context.Canceled`). If the reader exits, the request fails with the reader's error (matching `ErrClosed`).

A request that was sent stays outstanding at the server until the server answers it (ISO 9506-2 clause 6.3.1), so its invoke ID and its outstanding-request slot are kept after the caller returns. A request whose write was skipped frees its slot at once.

### Late responses

A response to a request whose caller gave up completes the kept invoke ID: the response is discarded, counted in `Client.AbandonedRequestStats().AnsweredLate`, and the slot frees for the next request. A server that never answers such a request keeps its slot until `MMSOptions.AbandonedRequestTimeout` (30 s by default since v1.24.0; before, no bound by default) has passed since the caller gave up: the association then ends as when the connection is lost (`Done` is closed, the pending requests fail with `ErrClosed`, and `Err` matches `ErrClosed` and `ErrInvokeTimeout`; `AbandonedRequestStats` counts the request `Unanswered` and reports `TimedOut`). The transport is closed without an ABRT. A response the server sends after that is never delivered: the invoke ID is never given to another request on the same association, and a new association starts its invoke IDs again. A response for an invoke ID that is not outstanding is discarded with a log entry (debug during shutdown, warn otherwise).

### Negative timeouts

Since v1.24.0 one rule holds for `MMSOptions.AbandonedRequestTimeout`, `ServerOptions.AssociationTimeout`, `ServerOptions.WriteTimeout` and `iso.WithHandshakeTimeout`: a negative value is an error at the earliest call that can return one; zero means the default. No value disables the bound.

| Option | Default | Error from | Check where options are built |
|---|---:|---|---|
| `MMSOptions.AbandonedRequestTimeout` | 30 s | `NewClient` (nothing sent; the transport is closed), `iso.Dial` (before dialling) | `DialOptions.Validate` |
| `ServerOptions.AssociationTimeout` | 30 s | `Server.Serve` (before reading; the transport stays the caller's), `Server.ListenAndServe` (before accepting; the listener is closed) | `ServerOptions.Validate` |
| `ServerOptions.WriteTimeout` | 10 s | as `AssociationTimeout` | `ServerOptions.Validate` |
| `iso.WithHandshakeTimeout` | 10 s | `iso.Listen` (nothing bound), `iso.Dial`, `iso.DialTCP` (before dialling); `Listener.Accept` of a listener of `iso.NewListener`, which accepts nothing, and whose `Close` closes the `net.Listener` | `iso.ValidateOptions` |

The errors match `ErrInvalidArgument`. `NewServer` and `iso.NewListener` return no error, so they keep it and fail closed. In v1.23.0 a negative value meant the default; before, it disabled the bound.

### Server-side sends

`ServerConn.SendInformationReport`, `SendUnsolicitedStatus` and `Server.Broadcast` use the same detached-write rule: `ctx` bounds how long the caller waits, also while it waits for an earlier write; a send that has not started when `ctx` ends is skipped without ending the association and leaves no goroutine behind; a write in progress completes in the background, bounded by the earlier of the deadline of `ctx` and `ServerOptions.WriteTimeout`. Since v1.25.0 a `Send` that has not returned at that bound is abandoned as a response write's is (below).

### Server response writes

Confirmed responses, Rejects, ServiceErrors, association refusals, aborts and the release response are bounded by `ServerOptions.WriteTimeout` (default 10 s; zero or negative → default, since v1.23.0; before, negative disabled it). When it expires, the transport is closed and `Serve` returns an error matching `context.DeadlineExceeded`, so a peer that stops reading ends its association after that time.

Since v1.25.0 the server does not wait past that bound for a custom `Transport`'s `Send` that ignores its context and `Close`: the `Send` runs on a goroutine of its own, and at the bound it is abandoned. The association ends and `Serve` returns an error matching `context.DeadlineExceeded`. The `Send` is counted in `Server.Abandoned` and, until it returns, `Server.AbandonedRunning`, and keeps the association's place of `MaxAssociations` and of its source's share until then (since v1.28.0; before, a place that no source was charged for), so that abandoned `Send`s never let more associations run than `MaxAssociations`. The ABRT sent to an idle peer (`IdleTimeout`) is bounded the same way, by 1 s for its `Send` and 2 s for the ABRT and the `Close` together. Before, `Serve` waited for such a `Send` or `Close` without a bound and kept the slot.

Since v1.26.0 the `Send`'s context ends 20 ms before the write's bound (halfway, when less time is left): a `Send` that returns when its context ends, as `iso.Listener` connections do, returns before the bound and is not counted. The transport's `Close` after a write that failed or was cut runs on a goroutine of its own and is waited for at most 1 s after it started; past that it is abandoned and counted the same way, and `Serve` returns (before, `Serve` waited for it without a bound).

### Authorizer

Since v1.25.0 the `Authorizer` runs on a goroutine of its own and the server waits for it at most `ServerOptions.AuthorizeTimeout` (5 s by default, at most `MaxAuthorizeTimeout`, 1 minute; a negative or larger value is refused by `ServerOptions.Validate`; no value removes the bound). Its context ends at that bound. A call that has not returned then is abandoned: the request is refused and answered (ServiceError access, object-access-denied; the reason, in `SecurityEvents`, matches `ErrDecisionTimedOut`), and the call is counted in `Server.AuthorizerStats` (`Abandoned`, `Running`), `Server.Abandoned` and `Server.AbandonedRunning`, and keeps the association's place of `MaxAssociations` and of its source's share until it returns, also after the association ended (since v1.28.0; before, it held a further place that no source was charged for). While it runs, the association's next requests are refused without calling the `Authorizer` (`AuthorizerStats.NotCalled`). What it returns later is discarded (`Late`). A timeout, panic, `runtime.Goexit` or a call that was not made never authorizes. When `Shutdown` or the end of the association ends the wait first, the request is refused with `ErrDecisionEnded` and the call counted the same way. Before, the server waited for the `Authorizer` without a bound.

## Full-duplex transport and deadlines

The client reads (reader goroutine) and writes (requests) concurrently on one connection. go-cotp (v1.4.0) arms read and write deadlines per direction, so one direction's deadline never aborts the other. In `transport/iso`:

- **Receive** passes its context to go-cotp. A context that ends before any octet of the next TSDU arrived returns the context error and leaves the connection usable; one that ends mid-TSDU aborts the connection (the error matches the context error, and later I/O fails with `ErrClosed` at the MMS layer).
- **Send** passes go-cotp a context that keeps the caller's deadline but not its cancellation: a write is bounded by the deadline (a stalled peer) but never abandoned half-written because a request was cancelled. A write cut by the deadline aborts the connection.

An I/O error caused by the context always matches `context.Canceled` or `context.DeadlineExceeded`, also when the connection deadline fires a moment before the context's own timer.

## Server shutdown

### Accepting connections (`iso.Listener`)

`iso.Listener` runs TLS and COTP handshakes in the background, concurrently, up to 64 at a time and up to 8 from one peer: an IPv4 address, or an IPv6 /64. A connection beyond either bound is closed as soon as it is accepted and counted (`Listener.Stats`); the accept loop never waits for a handshake place. A connection holds its handshake place for at most the handshake deadline, application code included: at the deadline the listener closes a connection whose opening (TLS, COTP and the connection authorizer) has not ended and gives its place back; what a callback returns later is discarded. The goroutine lingers until the callback returns (`ListenerStats.Lingering`) and keeps its peer's share, never a handshake place (since v1.20.0); at most 128 connections are handshaking or lingering together, and one beyond is closed when it is accepted (`ListenerStats.RefusedLingering`, since v1.27.0). The listener's log records and `WithSecurityEvents` reports each run on a goroutine of their own, after the place was given back (since v1.20.0). A handshaken connection gives its handshake place back and waits for `Accept` in one of 64 admitted places; one beyond them is closed and counted. Each handshake is bounded by `iso.WithHandshakeTimeout` (zero or negative → 10 s; before v1.23.0 a negative value disabled the bound). A peer that connects and stays silent is closed after the timeout and never blocks `Accept` for other peers. Failed handshakes are logged (with `iso.WithLogger`) and do not make `Accept` return. Temporary accept errors (e.g. `EMFILE`) are retried with backoff from 5 ms up to 1 s. Cancelling the `Accept` context does not close the listener; `Close` does, and also closes connections still handshaking or waiting for `Accept`.

### Per-connection lifecycle (`Server.Serve`)

1. `ReceiveAssociation` — reads the CONNECT/CP/AARQ and the Initiate-Request and negotiates. A request that cannot be accepted is answered with a Session REFUSE (ISO 8327-1) carrying a presentation CPR (ISO 8823-1) and, when the ACSE was reached, an AARE rejected-permanent with its diagnostic and, for Initiate parameters, an Initiate-ErrorPDU (IEC 61850-8-1 Tables 3 and 13), before `Serve` returns
2. Authenticator (if configured); a refusal is sent the same way, with diagnostic authentication-required (14), authentication-mechanism-name-not-recognized (11) or authentication-failure (13) and an Initiate-ErrorPDU access/object-access-denied
3. `AcceptAssociation` — sends the AARE

   Steps 1–3 are bounded by `ServerOptions.AssociationTimeout` (zero → 30 s; a negative value is refused since v1.24.0, see below); on expiry the transport is closed and `Serve` returns an error matching `ErrAssociationFailed` and `context.DeadlineExceeded`. An `Authenticator` that has not returned then is counted in `Server.Abandoned` and `Server.AbandonedRunning`, and logged (`mms: authenticator did not return within the association timeout`); what it returns later is refused (since v1.23.0).
4. `Serve` loop — reads and handles requests (serially per connection) until error or ConcludeRequest
5. On ConcludeRequest, sends the Conclude-Response, then waits up to `ServerOptions.ReleaseTimeout` (zero → 2 s, negative does not wait) for the client's FINISH + RLRQ and answers DISCONNECT + RLRE (ISO 9506-2 Annex A.1.2.2). A client that closes the transport, aborts or stays silent ends the association normally (nil); any other PDU after the Conclude-Response is aborted. A FINISH before any Conclude is aborted and `Serve` returns an error (A-RELEASE is valid only after Conclude)
6. Cleanup: `frsmTable.closeAll` (with a 10-second bounded context), while the association keeps its place of `MaxAssociations` and of its source's share (since v1.28.0), then connection deregistration. The handles are taken out of the table before the `FileProvider.Close` calls, which run with no lock held; a `Close` that calls `runtime.Goexit` does not keep the other handles open or the association registered (since v1.17.0)

`Serve` closes the transport when its `ctx` is cancelled, so a blocked read returns; `Serve` then returns an error matching `ctx.Err()`. It also closes it on association timeout and when `Shutdown` aborts the association. Otherwise the caller owns the transport.

### ListenAndServe

`ListenAndServe` owns the listener and closes it on return. Each accepted transport is served in its own goroutine with the `ListenAndServe` context and closed when its `Serve` returns. `ServerOptions.ServeJoinTimeout` (since v1.17.0; 5 s by default since v1.18.0, when no value waits without a bound) bounds how long `ListenAndServe` waits for the goroutines it started: once the accept loop has stopped, it waits at most that long, then counts each `Serve` goroutine still inside application code as abandoned (`Server.Abandoned`), logs one Warn line (`mms: ListenAndServe stopped waiting for connections inside application code`) and returns. Such a goroutine's association is already aborted or closed, its handlers' context is done and no further application code is called for it; it keeps its `MaxAssociations` slot until the callback returns, so a `ListenAndServe` started again on the same `Server` never finds more than `MaxAssociations` abandoned callbacks (`TestListenAndServe_RepeatedAbandonedBounded`). Before v1.18.0 a zero `ServeJoinTimeout`, the default, waited for every goroutine: a handler, `Variable` or provider that never returned kept `ListenAndServe` from returning, also after `Shutdown` returned.

A temporary accept error is retried after a delay that starts at 5 ms, doubles up to 1 s and starts again after a successful `Accept`; the errors are logged at Warn at most once per second, with the number not logged since (`suppressed`). An error matching `net.ErrClosed` is not retried, also when it reports itself as temporary; `iso.Listener.Accept` returns one once the listener is closed, also while its own accept loop backs off (since v1.17.0).

When the context is cancelled:
1. The accept loop exits
2. Every `Serve` goroutine sees the cancelled context and closes its transport, ending the association without a protocol-level abort
3. `ListenAndServe` returns `ctx.Err()` once those goroutines have returned

After `Shutdown` it returns `ErrServerClosed` once `Shutdown` has ended its connections. On a fatal accept error it ends its connections as a cancelled context does and returns the error.

`iso.Listener.Close` closes the TCP listener and every connection still handshaking or waiting for `Accept`, and returns when the accept loop and the handshake goroutines have stopped, except a handshake goroutine whose opening had not ended: `Close` ends that opening as the deadline does and does not wait for application code still running on it (since v1.16.0). `ListenerStats.Lingering` counts such goroutines until they return. `Close` then hands the queued log records and `WithSecurityEvents` reports to the application within the handshake timeout; what is still queued then is discarded (`ListenerStats.DroppedLogRecords`, `DroppedSecurityEvents`) and a call still running counted (`ListenerStats.AbandonedEvents`, `AbandonedEventsRunning`). Nothing queued is handed over after `Close` returned; records and events after `Close`, such as a lingering goroutine's, are dropped, counted (since v1.23.0; before, `Close` did not touch that queue).

### Graceful shutdown (`Server.Shutdown`)

`Shutdown(ctx)`:

Every wait of `Shutdown` is bounded by the earlier of `ctx` and `ServerOptions.DrainTimeout` (zero or negative → 5 s; since v1.19.0, before which only `ctx` bounded it): no context, also one without a deadline, makes it wait longer. Its records, like every record of the server (since v1.20.0), are handed to the `slog.Handler` on a goroutine of their own, so a handler that blocks holds none of them; a record the queue (256) cannot take, or whose handler panics, is counted in `Server.DroppedLogRecords`.

1. Marks the server shut down and closes the listeners of every running `ListenAndServe`, which return `ErrServerClosed`. Each listener is closed on its own goroutine: a `TransportListener`'s `Close` can wait for application code (`iso.Listener.Close` no longer does since v1.16.0). `Shutdown` waits for those closes only within the bound; a close it stops waiting for is counted, and logged (`mms: shutdown stopped waiting for a listener to close`)
2. Ends every connection that is not associated yet (its transport is closed; its `Serve` returns an error matching `ErrServerClosed`), whatever `AssociationTimeout` is
3. For each association, waits for the request it is handling (if any) to finish, then aborts it (ACSE ABRT and transport close). MMS has no server-initiated orderly release, so idle associations are aborted right away. The ABRT and the wait for the transport's `Close` take at most 1 s and end with the bound, so an association still handling a request when the bound ends is closed without an ABRT (since v1.26.0; before, each ABRT had 1 s of its own after the bound). The `Close` runs on a goroutine of its own; one that has not returned at the end of the wait is abandoned, counted in `Server.Abandoned`, and in `Server.AbandonedRunning` until it returns, and `Shutdown` does not wait for it (since v1.26.0; before, `Shutdown` waited for a custom `Transport`'s `Close` without a bound)
4. Returns when every `Serve` has returned. Called from a handler, `Variable`, provider or `Authorizer` with the context it was given (or one derived from it), `Shutdown` does not wait for that request or its association's `Serve`: it waits for the other associations, then aborts the caller's association, whose request gets no response, and returns (since v1.17.0). Called from a handler with another context, it waits for its own request until the bound ends, then aborts that association as below (`TestReviewMMS8_ShutdownFromCallbackWithoutItsContext`; before v1.19.0 it waited until that context ended)
5. If the bound ends first, remaining associations are aborted immediately and `Shutdown` returns `ctx.Err()`, or `context.DeadlineExceeded` when `DrainTimeout` ended it, without waiting further. Each `Serve` still running is counted once in `Server.Abandoned`, and in `Server.AbandonedRunning` until it returns, logged (`mms: shutdown stopped waiting for connections`): one handling a request, and since v1.23.0 one inside other application code, such as a `FileProvider`'s `Close` of the handles its association left open, or a custom `Transport`. The context of a request still running then ends, with cause `ErrServerClosed`, and the server calls no further `Variable`, provider or `Authorizer` for it: a multi-variable Write or Read stops before the next variable. The request's goroutine returns when the application code returns; its association keeps its `MaxAssociations` slot until then

6. Last, hands what is queued for `Logger`, `SecurityEvents` and `Metrics` to the application within the same bound (since v1.23.0). What is still queued at the bound is discarded and counted (`DroppedLogRecords`, `DroppedSecurityEvents`, `DroppedMetricsEvents`), and a call still running is counted in `Abandoned` and `AbandonedRunning` until it returns. Nothing queued is handed over after `Shutdown` returned; records and events after it are dropped, counted. Before v1.23.0 `Shutdown` did not touch these queues: a call held on one was not counted, and what was queued behind it ran whenever it returned

`ServerConn.Abort` does the same for one association: from the call on, no further application code is called for its request in progress, and the request's context ends with cause `ErrServerConnClosed` once the transport's `Close` has started. `Abort` waits for that `Close` until its context ends and at most 1 s after the `Close` started; nothing is written on the association once it started.

Every `Close` of the transport by the server's association (by `Abort`, `Shutdown`, an idle abort or a write that failed or was cut) runs once, on a goroutine of its own. A `Close` that has not returned 1 s after it started, or when a wait for it ends, is abandoned and counted once in `Server.Abandoned` and `AbandonedRunning`; a write that failed waits for it at most that second, so `Serve` returns then (since v1.26.0; before, these waited for a custom `Transport`'s `Close` without a bound, outside the idle abort).

After `Shutdown`, `Serve` and `ListenAndServe` return `ErrServerClosed`. `Shutdown` is safe to call more than once.

### File handle cleanup

`frsmTable.closeAll` uses a fresh 10-second timeout context (independent of the request context) to ensure file handles are properly closed even during shutdown. It calls `FileProvider.Close` with no lock of the association held.

## Tested scenarios

| Scenario | Test | Result |
|----------|------|--------|
| Silent server holds the request window | `TestAbandonedRequest_SilentServerHoldsTheWindowOnlyUntilTheBound` | With the default `AbandonedRequestTimeout`, the association ends exactly 30 s after the caller gave up; the waiting request fails with `ErrClosed`; nothing more is sent; `Err` matches `ErrClosed` and `ErrInvokeTimeout` |
| Late answer after the bound | `TestAbandonedRequest_LateAnswerNeverCompletesANewerRequest` | The late response completes no request and the abandoned request is counted unanswered; a request with the same invoke ID on a fresh association gets only its own answer |
| Outstanding requests and the bound | `TestAbandonedRequest_OutstandingNeverExceedsTheNegotiatedLimit` | At most the negotiated max-services-outstanding-calling are outstanding, at the client and at the server, while abandoned requests hold every slot and right after the bound |
| Negative timeouts | `TestServer_NegativeTimeoutServesNothing`, `TestServer_NegativeTimeoutAcceptsNothing`, `TestNewClient_NegativeAbandonedRequestTimeoutRefused`, `TestListener_NegativeHandshakeTimeoutAcceptsNothing`, `TestValidateOptions_NegativeRefusedBeforeAnyConnection` | Refused with `ErrInvalidArgument` before anything is read, written, accepted, bound or dialled; `Close` and `Shutdown` return nil |
| Close during in-flight request | `TestCloseDuringInFlightRequest` | The request held by the server fails with `ErrClosed`; `Close` returns nil once the server answers; `Serve` returns nil |
| Context cancellation during request | `TestContextCancellationDuringRequest` | Caller gets `context.Canceled`; the association stays up and serves the next request |
| Abort during in-flight request | `TestAbortDuringInFlightRequest` | The request fails with `ErrClosed`; `Abort` returns nil; `Serve` returns |
| Double Close (concurrent) | `TestDoubleCloseConcurrent` | Both return nil; `Done` closed; no goroutine left (goleak) |
| Close with timeout | `TestCloseWithTimeout` | Returns `context.DeadlineExceeded` at the deadline; `Done` closed; a second `Close` returns nil |
| Close without a deadline | `TestClose_DrainTimeoutBoundsBackgroundContext`, `TestReviewQ3_CloseBoundedWithoutDeadline` | Returns after `DrainTimeout` (5 s by default) with a held `ConnectionClosed` observer; the observer is abandoned and accounted in `CloseStats` |
| Graceful drain | `TestClose_GracefulDrain` | Everything queued, the `ConnectionClosed` observation and the `mms: closed` record included, is delivered before `Close` returns; `CloseStats` is zero |
| Close and Abort discard what is queued (R4) | `TestClose_DiscardsQueuedObservationsAtOnce`, `TestClose_DiscardsQueuedReportsAtOnce`, `TestAbort_AccountsDiscardedAndAbandoned`, `TestReviewR4_CloseAccountsAndReclaimsQueuedObservations` | Taken out at once, counted, payload released |
| Conclude not answered | `TestClose_UnansweredConcludeBoundedWithoutDeadline`, `TestClose_ConcludeTimeout` | `Close(context.Background())` returns after `ConcludeTimeout` with an error matching `context.DeadlineExceeded`; the association has ended |
| Log handler blocks at the record of `Close`, `Abort` or `Shutdown` (R2) | `TestCloseAbort_LogHandlerHeldAtTheirRecord`, `TestReviewR2_EndLogDoesNotHoldCloseAbortShutdown` | Each returns within its bound; the record is delivered on another goroutine |
| Reader held in a custom `Transport` (R3) | `TestClose_ReaderHeldInTransport_ReturnsAtContext`, `TestClose_TransportCloseHeld`, `TestReviewR3_CustomTransportBoundedByClose` | `Close` and `Abort` return at their bound; the reader or the `Transport.Close` is abandoned and accounted |
| Association-scoped objects | `TestAssociationScopeIsolation` | A list defined by one association is not listed or readable by another |
| Close already closed | `TestCloseAlreadyClosed` | Returns nil |
| Close with a request queued behind a write | `TestCloseWritesNoQueuedRequest`, `TestCloseWhileConcurrentRequests` | The queued request is not written; every request fails with `ErrClosed`; the release completes |
| Close while a request write is stalled | `TestCloseBoundedByContextWhileWriteStalled` | Returns `context.DeadlineExceeded` when `ctx` ends; transport closed |
| Reader stops on an undecodable PDU while a write is stalled | `TestReaderExitClosesTransport` | Transport closed at once; `Err` matches `ErrDecodeFailed`; `Close` returns promptly |
| Abort already closed | `TestClientAbort` | Returns nil |
| Conclude PDU without a Conclude-Request | `TestConcludeWithoutRequestEndsAssociation` | `Done` closed, `Err` matches `ErrClosed` and `ErrProtocol`, transport closed, a later request is not written |
| Report handler calls `Abort` or `Close` (C4) | `TestReportHandlerEndsAssociation` | Both return at once (since v1.18.0 the handler runs on the delivery goroutine, so `Close` reads the Conclude-Response) |
| Report handler calls `Abort`, with a report queue | `TestReportQueueHandlerAborts` | `Abort` returns at once; the delivery goroutine stops afterwards |
| `Abort` while the handler runs, with a report queue and a waiting reader | `TestReportQueueAbort` | `Abort` returns at once, the reader stops; the delivery goroutine stops when the handler returns, without delivering the queued reports |
| `Close` while the reader waits for room in the report queue | `TestReportQueueCloseWithWaitingReader` | The queued reports are taken out without being delivered; the Conclude exchange completes and `Close` returns nil |
| Peer ends the association with reports queued | `TestReportQueueDrainsOnPeerEnd` | The queued reports are delivered in order |
| Peer goes away | `TestClient_Done_Err_Reconnect`, `TestClient_PeerDisconnect` (interop) | `Done` closed, `Err` matches `ErrClosed`, reconnect succeeds |
| Request timeout | `TestClient_RequestTimeout`, `TestClient_RequestTimeout_Loopback` | `ErrInvokeTimeout` + `context.DeadlineExceeded`; association stays up |
| Write failure | `TestClient_SendFailureClosesAssociation` | Association closed, pending requests get `ErrClosed` |
| Write deadline | `TestRequestWriteCarriesDeadline`, `TestSendUnconfirmedWriteCarriesDeadline` (`internal/serverconn`) | `Send` receives the caller's deadline or the one `RequestTimeout` sets |
| Expired before the write | `TestExpiredRequestIsNotWritten`, `TestSendUnconfirmedExpiredIsNotWritten` (`internal/serverconn`) | Write not started; association stays up |
| Write stalled past its deadline | `TestStalledWriteEndsAssociation` | `Done` closes, `Err` matches `ErrClosed`, queued requests fail, no goroutine left (goleak) |
| Context ends before write starts | `TestClient_SendAbandonedBeforeWrite` | Write skipped |
| Dial with retry | `TestDial_WithRetry`, `TestDial_RetriesDialFailure` | Retries until the peer is up; permanent errors not retried |
| Silent peer during association | `TestServer_AssociationTimeout`, `TestServer_AssociationTimeout_Loopback` | Disconnected after `AssociationTimeout` |
| Silent peer during COTP handshake | `TestListener_SlowHandshake`, `TestListener_HandshakeTimeoutLogged` | Other peers accepted; slow peer closed after the handshake timeout |
| `Shutdown` without a deadline | `TestServer_Shutdown_DrainTimeout` (`e2e`), `TestReviewMMS8_ShutdownFromCallbackWithoutItsContext` | Returns after `DrainTimeout` with `context.DeadlineExceeded`; the request is counted in `Abandoned` |
| Graceful shutdown | `TestServer_Shutdown`, `TestServer_Shutdown_InFlight`, `TestServer_Shutdown_StopsListenAndServe`, `TestServer_Shutdown` (interop) | In-flight request completes; `ListenAndServe` returns `ErrServerClosed`; no association left |
| Shutdown while a connection is associating | `TestShutdownWaitsForAssociatingServe` | `Shutdown` returns after that `Serve` returned `ErrServerClosed`, for every `AssociationTimeout` |
| Shutdown twice | `TestShutdownTwice` | Both return nil; `Serve` and `ListenAndServe` afterwards return `ErrServerClosed` |
| `ListenAndServe` return | `TestListenAndServeJoinsConnections` | Returns after its connection goroutines, on cancel, `Shutdown` and a fatal accept error |
| `Close` while the `ConnectionClosed` observation is held (C11) | `TestClose_ObserverHeld_ReturnsAtContext` | `Close` returns at its `ctx`; `Done` is closed (the observation runs on the observation goroutine); the observer is accounted as abandoned until it returns |
| `Close` from the `ConnectionClosed` observation (C4) | `TestClose_FromClosedObserver` | Returns without waiting for the reader that runs it |
| `Close` while the receive-side `RawHook` is held (C1, C11) | `TestClose_RecvHookHeld_ReturnsAtContext` | The observed response completes its request; `Close` returns nil at its context (at once before v1.21.0); the hook is abandoned and accounted |
| `Close` while the `slog.Handler` holds a record of the reader (C11) | `TestClose_LoggerHoldsReader_ReturnsAtContext` | `Done` is closed; `Close` returns at its context (at once before v1.21.0); the handler is abandoned and accounted |
| `Close` while a slow callback runs | `TestClose_SlowCallbackRunningDeliversTheQueue` | Everything queued behind it is delivered; nothing discarded or abandoned |
| `Close` while a callback is blocked | `TestClose_BlockedCallbackAbandonedAtTheBound` | `Close` returns at `DrainTimeout`; what is queued is discarded and the callback abandoned, both counted |
| `Close` and `Abort` from the callback itself, or from another client's callback | `TestClose_FromTheCallbackDoesNotWaitForItself`, `TestClose_FromAnotherClientsCallback`, `TestReportHandlerEndsAssociation`, `TestOnCallbackGoroutine`, `TestRunAppNotInlined` | Return at once; the calling callback is counted as abandoned; behind it `Close` still delivers the queue (the `ConnectionClosed` observation included), `Abort` discards it |
| `Close` while the queued handler is held (C11) | `TestClose_QueuedHandlerHeld_JoinsReader` | The reader is joined (`Done` closed); only the handler is abandoned and accounted |
| `Abort` from a goroutine the report handler waits for (C4) | `TestAbort_FromGoroutineOfInlineHandler` | `Abort` returns; no goroutine identity involved |
| `Abort` or `Close` from the send-side `RawHook` (C4) | `TestRawHookSend_AbortOrCloseFromHook` | Both complete; the request is not written |
| A send-side `RawHook` held on one request (C1) | `TestRawHookSend_HeldHookHoldsOnlyItsRequest` | The request and later ones complete; `Abort` completes |
| `ListenAndServe` with the default `ServeJoinTimeout` while a callback ignores its context (C11) | `TestDefault_ListenAndServeJoinBounded` | Returns 5 s after `Shutdown` was called; `Server.Abandoned` counts the callback |
| `ListenAndServe` started again and again, each time with an abandoned callback (C6) | `TestListenAndServe_RepeatedAbandonedBounded` | At most `MaxAssociations` callbacks are ever held |
| `Close` and `Abort` called again and again while callbacks are held (C6) | `TestRepeatedClose_HeldCallbacks_NoPileUp` | No goroutine is started |
| The send-side `RawHook` changes its argument | `TestRawHookSend_OwnedCopy` | The hook owns a copy; the exchange is unaffected |
| `Shutdown` while a Write callback is held (C7, C11) | `TestShutdown_HeldWrite_NoWriteAfterShutdown` | `Shutdown` returns at its `ctx`; the callback's context ends with `ErrServerClosed`; the second variable is not written; the slot is held until the callback returns |
| `ServerConn.Abort` while a Write callback is held (C7) | `TestAbort_HeldWrite_NoWriteAfterAbort` | The second variable is not written; the context ends with `ErrServerConnClosed` |
| `Shutdown` while a Read callback is held (C7) | `TestShutdown_HeldRead_NoReadAfterShutdown` | The second variable is not read |
| `Shutdown` while the `Authorizer` is held (C7) | `TestShutdown_CancelsAuthorizerContext` | Its context ends; the request is not served |
| An `Authorizer` that ignores its context (C1, C6, C7, C11) | `TestAuthorizer_BoundRefusesAndCounts`, `TestAuthorizer_AbandonedCallHoldsCapacity`, `TestAuthorizer_ShutdownEndsTheWait` | Refused and answered at `AuthorizeTimeout`; counted; the next requests of its association refused without a call; one `MaxAssociations` place held until it returns; `Shutdown` ends the wait first |
| A server `Transport.Send` that ignores its context and `Close` (C1, C5) | `TestServer_ResponseWriteWithSendIgnoringCancellation`, `TestServer_IdleAbortWithSendIgnoringCancellation` | `Serve` returns at `WriteTimeout`, or `IdleTimeout` and the ABRT's bound; the slot is given back; the `Send` counted and holding one place until it returns |
| A server `Transport.Close` that does not return (C11) | `TestShutdown_TransportCloseHeldReturnsAtItsBound`, `TestShutdown_BusyAssociationWithTransportCloseHeld`, `TestServerConnAbort_TransportCloseHeldBoundedAndCounted`, `TestServer_FailedWriteWithTransportCloseHeld` | `Shutdown` returns at its bound, an association still handling a request closed without an ABRT; `Abort` and `Serve` after a failed write return 1 s after the `Close` started; the `Close` counted in `Abandoned` and `AbandonedRunning` until it returns |
| A server `Transport.Send` that returns when its context ends (C7) | `TestWrite_SendHonouringItsDeadlineNotAbandoned` (`internal/serverconn`) | Returns before the write's bound; not counted |
| A client `Transport.Close` that does not return at the end of an association (C11) | `TestAbandonedRequestTimeout_HeldTransportCloseBoundedAndCounted`, `TestReaderEnd_HeldTransportCloseDoesNotHoldDone`, `TestReaderEnd_HeldTransportCloseLeavesOnlyItsGoroutine` | `Done` closed and `Err` set at once; the `Close` counted in `CloseStats` at `DrainTimeout`; no goroutine but its own waits for it |
| `Shutdown` while a listener's `Close` is held (C11) | `TestShutdown_ListenerCloseHeld_ReturnsAtContext` | `Shutdown` returns at its `ctx`; the wait is counted |
| `Shutdown` while a connection authorizer is held (C11) | `TestServerShutdown_ConnectionAuthorizerHeld` (`transport/iso`) | `Shutdown` returns nil before its `ctx` ends, `ListenAndServe` returns and the connection is closed while the authorizer is held; the goroutine lingers until it returns |
| `Listener.Close` while a connection authorizer is held (C11) | `TestListener_CloseDoesNotWaitForABlockedAuthorizer` (`transport/iso`) | `Close` returns at once; the connection is closed; `Lingering` counts the goroutine until the authorizer returns |
| `Listener.Close` with records queued for a slow or a blocked log handler (C11) | `TestListener_CloseDeliversQueuedRecords`, `TestListener_CloseBoundsAndAccountsABlockedLogHandler` (`transport/iso`) | Slow: every record handed over before `Close` returns. Blocked: `Close` returns at the handshake timeout; the queued records are dropped, the blocked call abandoned, both counted; nothing handed over afterwards |
| `Server.Shutdown` with a `Logger`, `SecurityEvents` or `Metrics` call held, or slow (C11) | `TestServer_ShutdownBoundsAndAccountsTheLanes`, `TestServer_ShutdownDeliversWhatTheLanesHold` | Held: `Shutdown` returns at `DrainTimeout`; the call counted in `Abandoned` and `AbandonedRunning`, what is queued behind it dropped, counted; nothing runs after `Shutdown` returned. Slow: everything handed over before `Shutdown` returns |
| `Server.Shutdown` with a `Serve` held outside a request (C11) | `TestServer_ShutdownCountsAServeHeldOutsideARequest` | Returns at `DrainTimeout`; the `Serve` counted once in `Abandoned`, and in `AbandonedRunning` until it returns |
| `Authenticator` past `AssociationTimeout` | `TestServer_AuthenticatorPastAssociationTimeoutCounted`, `TestServer_AuthenticatorInTimeNotCounted` | Counted in `Abandoned` and `AbandonedRunning` at the timeout; peer disconnected; late accept refused; `Shutdown` does not count it again |
| Handshake places at the deadline (C5, C11) | `TestListener_BlockedAuthorizerGivesBackItsPlaceAtTheDeadline`, `TestListener_BlockedTLSCallbackGivesBackItsPlaceAtTheDeadline`, `TestListener_BlockedSecurityEventsHoldsNoPlace`, `TestListener_BlockedLogHandlerHoldsNoPlace` (`transport/iso`) | With every place held by a callback that ignores its context, the deadline closes the connections and gives the places back; a new connection opens and reaches `Accept`; the late result is discarded |
| Lingering goroutines (C5) | `TestListener_LingeringIsBoundedOverall`, `TestListener_LingeringKeepsThePeerShare` (`transport/iso`) | A lingering goroutine gives its handshake place back at its deadline and keeps its peer's share; new connections are served until 128 handshake or linger, then refused, counted, until one returns |
| Transport `Close` held at the normal end (C6, C11) | `TestListenAndServe_TransportCloseHeldBounded`, `TestListenAndServe_ShutdownWhileClosesHeld` | Counted after 1 s, holding a place of `MaxAssociations`; with every place held nothing is accepted until one returns; `Shutdown` and `ctx` still end `ListenAndServe` at once |
| Transport `Receive` held before the AARQ (C6) | `TestServe_ReceiveHeldBeforeAssociationBounded` | Counted 1 s after `AssociationTimeout`, holding a place; with every place held a connection is refused before it is read |
| Listener `Close` held (C11) | `TestListenAndServe_ListenerCloseHeld` | `ListenAndServe` returns at `ServeJoinTimeout`, `Shutdown` at its bound; both count the call |
| `NewClient` with a held `Receive` or `Close` (C11) | `TestNewClient_ReceiveHeld`, `TestNewClient_CloseHeld` | Returns 100 ms after its `ctx`; at most 1 s after the failure, and the error names the `Close` |
| Release with a held `Receive` (C11) | `TestClose_ReleaseReceiveHeld` | `Close` returns 100 ms after `ReleaseTimeout`; the call is accounted in `CloseStats` |
| Listener log handler and `WithSecurityEvents` held (C5) | `TestListener_BlockedLogHandlerHoldsNoPlace`, `TestListener_BlockedSecurityEventsHoldsNoPlace` (`transport/iso`) | No handshake place is held while they block; new connections are served |
| Server records, `SecurityEvents` and `Metrics` of an ended or refused association held | `TestServer_HeldEndOfAssociationCallbackHoldsNoSlot` | The next peer associates under `MaxAssociations` 1 while they block |
| Server `Metrics` held | `TestServer_HeldMetricsHoldsNoAssociation` | With `MaxAssociations` 2 and every `ObserveRequest` (or established `ObserveConnection`) held, four peers in turn associate and are served |
| A request handler held | `TestServer_HeldHandlerHoldsOnlyItsAssociation` | Another association is served; `Shutdown` returns at `DrainTimeout` and counts it |
| Client `Transport.Send` that ignores its context and `Close` | `TestSend_HeldSendFailsAtSendTimeout`, `TestSend_HeldSendBoundsCloseAndAbort` | The request fails at `SendTimeout` with `ErrOutcomeUnknown`; `Close` and `Abort` return within it; the Send is counted in `CloseStats` |
| Pending handshakes and `Listener.Close` | `TestListener_HandshakeCapacityRefusesAtOnce` (`transport/iso`) | At most 64 handshakes; a further connection is closed at once and counted, the next one after a freed place handshakes; `Close` returns after the handshake goroutines stopped |
| Handshakes per peer | `TestListener_HandshakePerPeerLimit`, `TestListener_IPv6PeersShareTheir64`, `TestPeerPrefix` (`transport/iso`) | At most 8 handshakes per IPv4 address or IPv6 /64; another peer still handshakes |
| Admitted connections | `TestListener_AdmittedCountedApart` (`transport/iso`) | Handshaken connections waiting for `Accept` hold no handshake place; at most 64 |
| Temporary accept errors | `TestListener_TemporaryAcceptErrors` | Retried with backoff |
| Orderly release | `TestSpec_9506_A12_OrderlyRelease` | CONNECT, DATA, FINISH sent; ACCEPT, DATA, DISCONNECT received; `Serve` returns nil |
| Release peer closes, silent, aborts, answers junk | `TestSpec_9506_A12_ReleaseTolerance` | `Close` returns nil within `ReleaseTimeout`; junk is aborted; `ctx` ending the release is an error |
| Conclude-Error | `TestSpec_9506_24_3_ConcludeErrorAborts` | Abort sent; `Close` returns the `*ServiceError` |
| Server release wait | `TestSpec_9506_A12_ServerRelease`, `TestSpec_9506_A12_ReleaseWaitBounded` (`internal/serverconn`) | DN + RLRE after FINISH; bounded by `ReleaseTimeout` and `ctx`; non-RLRQ aborted |
| Release/abort races | `TestChaos_ReleaseAbortRaces`, `TestChaos_ReleaseRaces` (`internal/serverconn`) | No deadlock, no goroutine leak (goleak) |

## Known limitations

- **Write cancellation**: a request write in progress is not interrupted by cancellation, only by the request's deadline; the caller returns, and the write continues in the background until it completes or the deadline passes. A request without a deadline has an unbounded write. Custom `Transport` implementations decide how they honour the deadline of the context passed to `Send`.
- **Cancel PDU**: the client never sends an MMS Cancel; abandoning a request only stops waiting for it.
