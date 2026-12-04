# Race and Concurrency Notes

## Race detector status

`make check` runs `go test -race ./...`; CI runs the race detector on Go
1.26–1.27 and a short chaos run (`make chaos CHAOS_DURATION=5s`) under
`-race`. `make chaos` runs the chaos and stress tests for longer with a
random seed; a failure prints `MMS_CHAOS_SEED` to replay it.

## Concurrency model

### Client

- **sendSem**: a one-slot channel that serializes outbound writes so PDU
  bytes never interleave; the wait for it observes a context, and no
  application code runs while it is held (the send-side `RawHook` runs
  before it is taken). Waiting for the response happens outside it, so
  concurrent callers can have several confirmed requests outstanding.
- **Detached writes**: a request's write runs on its own goroutine with
  `sendSem` held. If the request's context ends first, the caller returns at
  once; a write that has not started is skipped (atomic
  pending/writing/abandoned state), and one that has started completes,
  so a cancelled request never leaves a partial PDU on the wire or tears
  down the association. A failed write closes the association. The
  tracker entry is marked sent with `sendSem` held right before the write; the
  reader completes, cancels and counts only sent entries, so a peer PDU
  cannot decide a request before it is on the wire.
- **mu**: protects `closed` and the reader handles.
- **invoke tracker**: thread-safe map of pending request channels
  (`Reserve`, `AllocateWithID`, `Complete`, `Cancel`, `CancelAll`,
  `Close`), capped at the negotiated max-services-outstanding-calling.
  `Reserve` queues callers FIFO under the tracker mutex and hands a freed
  slot to the first waiter in `Complete`/`Cancel`/`CancelAll`; a waiter
  whose context ends after its slot was granted gives the slot back.
  `Close` (on `Close`, `Abort` and reader exit) fails pending requests and
  waiters and every later allocation. `TestChaos_OutstandingLimit` drives
  32 goroutines against a limit of 2 under `-race`.
- **readerLoop**: one goroutine dispatches incoming PDUs; confirmed
  responses are routed by invoke ID, unconfirmed PDUs go to the report
  handler. `Client.Done` is closed when it exits; `Client.Err` reports
  why.
- **readerApp, deliveryApp, logs**: accounts of the application code the
  reader (since v1.18.0 only the `InformationReportInterceptor`) and the
  report delivery goroutine run, and of the calls into the application's
  `slog.Handler`. `Close` and `Abort` never wait for an
  operation that ran when they were called, wait for later ones within
  their context, and abandon (and keep accounted) what still runs past
  it. No goroutine identity is used. Without a `Metrics`, the reader's
  exit runs no application code and is always joined.
- **Report queue** (`DialOptions.ReportQueue`, always on since v1.18.0):
  a bounded FIFO of reports under its own mutex (no application code runs
  under it), bounded in reports and in PDU octets, and one delivery
  goroutine. The reader is its only producer: it puts each report and goes
  on; a full queue loses reports as `ReportQueueOptions.Full` says, counts
  them (`ReportStats.Lost`) and announces them on the next queued report
  (`LostBefore`). With `ReportWait` the reader waits for room at most
  `WaitTimeout`, and not again until the delivery goroutine has taken a
  report out.
- **Observation queue** (`DialOptions.ObservationQueue`, since v1.17.0,
  always on with a `RawHook`, `Metrics` or `Logger` since v1.18.0): a
  bounded FIFO under its own mutex (no application code runs under it),
  bounded in observations and in payload octets, and one delivery
  goroutine with its own account (`obs.app`). The reader, the writers,
  `Close` and `Abort` put closures that own their data and go on; a full
  queue drops, counted. The reader's last observation (ConnectionClosed)
  has a place beyond the bound; `Close` holds a place for the RawHook
  observations of its release, which are delivered before it. The reader's
  log records go through a handler that filters by a level kept locally
  and queues the record, so the reader never calls the application's
  `slog.Handler`. `FlushObservations` puts a marker behind what is queued
  and waits for the delivery goroutine to reach it.

## Application callbacks

What each callback runs on, what it may call and what `Close`, `Abort` and
`Shutdown` do about it (otfabric/engineering standards/concurrency.md,
requirement 9). The tests are listed in [TESTING.md](TESTING.md#callback-isolation-c1c12).
No callback runs under a lock of the library. A callback that panics is
recovered and logged with its stack (its value rendered without calling
its methods); one that calls `runtime.Goexit` is described per row. The
client does not reconnect: each `Client` is one association, and what it
abandons stays accounted in that `Client` until it returns; a new
`Client` starts with nothing abandoned because nothing of the old one runs
on it.

| Callback | Model, goroutine | Calls overlap | May call | Context, deadline | Capacity exhausted | `Close`/`Shutdown` waits for, abandons |
|---|---|---|---|---|---|---|
| `InformationReportHandler` | protocol data (IEC 61850 reports), one delivery goroutine, bounded queue (always, since v1.18.0) | no | any client method, `Close`, `Abort` | none | `ReportQueueOptions.Full`: drop newest or oldest, or `ReportWait` (the reader waits at most `WaitTimeout`, then drops the newest); every loss counted (`ReportStats.Lost`, `ReportDropObserver`) and announced on the next delivered report (`LostBefore`) | waited for within the context, except one running at the call; then abandoned, accounted (`deliveryApp`); a Goexit restarts the goroutine and loses the report in hand |
| `InformationReportInterceptor` | ordering-critical (IEC 61850-8-1: a report before the response it precedes), synchronous on the reader | no | any client method, `Abort`; it must return promptly | none | n/a; an interceptor that blocks holds every response (by design: the order it gives cannot be kept otherwise) | not waited for when running at `Close`/`Abort`; abandoned, accounted (`readerApp`); a Goexit ends the association |
| `RawHook` (both directions), `Metrics.ObserveConnection(Closed)`, `ReportDropObserver`, reader log records | observational, one delivery goroutine, bounded FIFO in queue order (always with a `RawHook`, `Metrics` or `Logger`, since v1.18.0) | no | any client method, `Close`, `Abort`, `FlushObservations` with a deadline | none | dropped, counted (`ObservationStats.Dropped`); ConnectionClosed has a place of its own | waited for within the context, except one running at the call; past it the rest is dropped and the callback in hand abandoned, accounted (`obs.app`); a Goexit restarts the goroutine, counted (`Exited`) |
| `RawHook` for the association request and its answer | observational, synchronous on the goroutine of `Dial` or `NewClient`, before the reader starts | no | n/a (no `Client` yet) | the dial context does not bound it | n/a: the caller's own goroutine | not involved |
| `Metrics.ObserveRequest`, `ObserveConnection(Established/Rejected)`, client logging outside the reader | observational, synchronous on the calling goroutine (the request's, `Dial`'s) | yes, across requests | any client method | none | n/a: the caller's own goroutine | not involved |
| `Authenticate` | authorization, synchronous on the association's `Serve` | across associations | server methods, `Shutdown` with its context | `AssociationTimeout` | `MaxAssociations`: refused with AARE rejected-transient before it runs | not waited for past `Shutdown`'s context; a late accept is refused |
| `Authorize`, `Variable.Read`/`Write`, `HandleIdentify`/`HandleStatus`, `FileProvider`, `JournalProvider` | authorization, data provider: synchronous on the association's `Serve`, one request at a time per association | across associations | any server method; `Shutdown` with the context it was given (does not wait for its own request) | the request's context: ends at `Shutdown`'s bound (cause `ErrServerClosed`) or `ServerConn.Abort` (`ErrServerConnClosed`); no further callback after that | `MaxAssociations` | `Shutdown` waits within its context, then cancels and abandons it (counted, `Server.Abandoned`); the association keeps its slot until it returns; `ListenAndServe` waits for it at most `ServeJoinTimeout` (5 s by default since v1.18.0), then abandons it (counted) |
| `FileProvider.Close` at the end of an association | persistence cleanup, on `Serve` during teardown | no | any server method | 10 s | n/a | as the row above |
| Server `Metrics`, `SecurityEvents`, server logging | observational, synchronous on the association's `Serve` or the caller | across associations | server methods | none | `MaxAssociations` | as the row above |
| `iso.WithConnectionAuthorizer`, `tls.Config` callbacks, `iso.WithSecurityEvents` | authorization, observational: the listener's handshake goroutine | across connections | listener and server methods | the handshake deadline | 64 handshake places, 8 per peer: refused at once | `Listener.Close` does not wait; the goroutine lingers, counted (`ListenerStats.Lingering`) |
| custom `Transport`, `TransportListener` | transport extension | as the library calls them | n/a | the context passed | n/a | `Close` closes the transport; `Shutdown` waits for a listener's `Close` within its context |

### Server

- **Per-connection goroutine**: each association runs in its own `Serve`
  call with its own `serverconn.Conn`; `Serve` closes the transport when
  its context ends.
- **busy**: per-connection one-slot semaphore held while a request is
  dispatched. `Server.Shutdown` closes listeners (each on its own
  goroutine, waited for within its context), waits for `busy` per
  connection (bounded by its context), then aborts the association. When
  that wait ends at the context, the handlers' context is cancelled with
  `ErrServerClosed`, and handlers check it, and `ServerConn.Abort`, before
  each further call into application code.
- **sendSem**: per-connection one-slot channel that serializes writes;
  the wait for it observes a context. Unsolicited sends (`Broadcast`,
  `SendInformationReport`) wait for it in the caller and start their
  writer goroutine only once they hold it, so a skipped send leaves no
  goroutine. Every write is bounded by `ServerOptions.WriteTimeout`; an
  expired wait or write closes the transport.
- **frsmTable**: per-connection file handle table with its own mutex;
  `closeAll` takes the handles out under it and calls `FileProvider.Close`
  after releasing it, with a bounded 10-second context.
- **Shutdown from a handler**: a `Shutdown` whose context carries the
  calling association (the handler's context) skips the wait for that
  association's `busy` and `Serve`, and aborts it last.
- **ListenAndServe**: counts its `Serve` goroutines (`serveSet`, no
  waiter goroutine) and stops waiting for them at
  `ServerOptions.ServeJoinTimeout` (5 s by default); the ones left are
  counted as abandoned (`Server.Abandoned`) and keep their association
  slots, so a `ListenAndServe` started again finds at most
  `MaxAssociations` of them.
- **Connection and listener registry**: maps guarded by `connsMu`
  (`sync.RWMutex`).

### transport/iso

- **Listener**: a background accept loop hands connections to
  handshake goroutines (at most 64 pending), each bounded by the
  handshake timeout; finished transports are passed to `Accept` over a
  channel. Close is idempotent and closes connections still
  handshaking or waiting.
- **Per-direction deadlines**: go-cotp (v1.4.0) arms read and write
  deadlines separately, so a request's write deadline never cuts the
  reader's concurrent read. Send passes go-cotp a context that keeps the
  deadline but not the cancellation (a TSDU is never abandoned
  half-written); Receive passes its context as is.

### Invoke tracker

- Buffered channels (capacity 1) prevent sends from blocking.
- `CancelAll` swaps the pending map, then sends errors to all channels;
  concurrent `Complete` calls on the old map find it empty and return
  false.
- `AllocateWithID` rejects collisions immediately.

## Stress and chaos tests

| Test | What it exercises |
|------|-------------------|
| `TestTrackerConcurrentStress` (internal/invoke) | Allocate + Complete + Cancel + CancelAll racing |
| `TestAllocateWithIDConcurrent` (internal/invoke) | ID collisions under contention |
| `TestConcurrentReads`, `TestContextCancellationDuring*`, `TestDoubleClose` | client concurrency and cancellation |
| `TestStress_Concurrent` (e2e) | 4 clients × 4 goroutines sharing one server while it broadcasts reports |
| `TestChaos_LossyButIntact` (e2e) | delays, partial reads, fragmented writes on both sides |
| `TestChaos_DropsAndReconnect` (e2e) | connections dropped mid-PDU; clients reconnect with `Retry`; server releases every association |
| `TestChaos_SlowPeer` (e2e) | bandwidth-limited peer: requests time out, Abort stays bounded |
| `TestServer_Shutdown_InFlight` (e2e) | Shutdown waits for a running handler |

## Known non-issues

- **Late response after cancel**: the tracker discards late responses
  (invoke ID already removed); logged at debug level.
- **Report handler during shutdown**: the delivery goroutine delivers no
  report it takes from the queue after Close or Abort started (counted in
  `ReportStats.Discarded`); it still empties the queue, so a reader
  waiting for room is not left behind.
