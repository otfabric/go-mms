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
  responses are routed by invoke ID; an unconfirmed PDU goes to every
  open `ReportWatch` that matches it (a copy-on-write registry read
  without a lock; a full watch drops the report, counted) and otherwise
  to the report queue. It runs no application code (since v1.19.0).
  `Client.Done` is closed when it exits; `Client.Err` reports why.
- **deliveryApp, obs.app, shutdown**: accounts of the application code
  the report and observation delivery goroutines run, and of the reader
  and `Transport.Close` that `Close` or `Abort` abandoned. `Close` and
  `Abort` never wait for an operation that ran when they were called,
  wait for later ones within their context and `DrainTimeout`, and
  abandon (and keep accounted, `Client.CloseStats`) what still runs past
  it. No goroutine identity is used.
- **Report queue** (`DialOptions.ReportQueue`, always on since v1.18.0):
  a bounded FIFO of reports under its own mutex (no application code runs
  under it), bounded in reports and in PDU octets, and one delivery
  goroutine. The reader is its only producer: it puts each report and goes
  on; a full queue loses reports as `ReportQueueOptions.Full` says, counts
  them (`ReportStats.Lost`) and announces them on the next queued report
  (`LostBefore`). With `ReportWait` the reader waits for room at most
  `WaitTimeout`, and not again until the delivery goroutine has taken a
  report out; the waits before one response add up to at most
  `WaitTimeout` (the budget is renewed when the reader reads a PDU that
  is not unconfirmed). `Close` and `Abort` take the queued reports out at
  once and discard those queued later.
- **Observation queue** (`DialOptions.ObservationQueue`, since v1.17.0,
  always on with a `RawHook`, `Metrics` or `Logger` since v1.18.0): a
  bounded FIFO under its own mutex (no application code runs under it),
  bounded in observations and in payload octets, and one delivery
  goroutine with its own account (`obs.app`). The reader, the writers,
  `Close` and `Abort` put closures that own their data and go on; a full
  queue drops, counted. The reader's last observation (ConnectionClosed)
  has a goroutine and an account of its own (`obs.closedApp`, since
  v1.27.0), started when the reader ends: it waits for the delivery
  goroutine at most `closedOrderWait`, counted from the end of the
  release that `Close` makes (`releasing`); `Close` holds a place for the RawHook
  observations of its release, which are delivered before it. The reader's
  log records, and those of `Close`, `Abort` and the client's timers, go
  through a handler that filters by a level kept locally and queues the
  record, so none of them calls the application's `slog.Handler`;
  `Close` and `Abort` hold a place for their own record. Each
  observation queued gets a sequence number; `FlushObservations` takes
  no place in the queue and waits until the delivery goroutine has
  settled (delivered or dropped) every observation numbered before its
  call; a call whose context ends removes its waiter.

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
| `InformationReportHandler`, `InformationReportInterceptor` (deprecated; before the handler) | protocol data (IEC 61850 reports), one delivery goroutine, bounded queue (always, since v1.18.0; the interceptor since v1.19.0) | no | any client method, `Close`, `Abort` | none | `ReportQueueOptions.Full`: drop newest or oldest, or `ReportWait` (the reader waits at most `WaitTimeout` in all before a response, then drops the newest); every loss counted (`ReportStats.Lost`, `ReportDropObserver`) and announced on the next delivered report (`LostBefore`) | the reports queued are discarded at once when `Close`/`Abort` starts (counted); one running at the call is abandoned at once, one that starts later is waited for within the context and `DrainTimeout`, then abandoned; accounted in `CloseStats`; a Goexit restarts the goroutine and loses the report in hand |
| `ReportWatch` (`Client.WatchReports`) | ordering-critical protocol data (IEC 61850-8-1:2011 20.6.5, 20.7.5, 20.8.5, 20.10.2.4: a report before the response it precedes): matched by name on the reader, no application code; received by the application on its own goroutine | n/a | any | the receiver's | a full watch loses the report that arrives, counted (`ReportWatch.Dropped`); the reader never waits | closed when the association ends |
| `RawHook` (both directions), `ReportDropObserver`, the records of the reader, of `Close`/`Abort` and of the client's timers | observational, one delivery goroutine, bounded FIFO in queue order (always with a `RawHook`, `Metrics` or `Logger`, since v1.18.0) | no | any client method, `Close`, `Abort`, `FlushObservations` with a deadline | none | dropped, counted (`ObservationStats.Dropped`) | `Abort` discards the optional ones at once; the rest is delivered within the context and `DrainTimeout`, then discarded at once (counted, `CloseStats.DiscardedObservations`); one running at the call is abandoned at once, accounted in `CloseStats`; a Goexit restarts the goroutine, counted (`Exited`), and its record is queued |
| `Metrics.ObserveConnection(Closed)` on the client | observational, a security fact (OBS-R03): one goroutine of its own when the association ends (since v1.27.0) | with the observations it did not wait for, after 1 s | any client method, `Close`, `Abort` | none | one per client; never refused | waited for within the context and `DrainTimeout`; then delivered at once, waited for 100 ms more and abandoned, accounted in `CloseStats`; dropped only with a reader that was given up (`ObservationStats.DroppedConnectionClosed`) |
| `RawHook` for the association request and its answer | observational, synchronous on the goroutine of `Dial` or `NewClient`, before the reader starts | no | n/a (no `Client` yet) | the dial context does not bound it | n/a: the caller's own goroutine | not involved |
| `Metrics.ObserveRequest`, `ObserveConnection(Established/Rejected)`, client logging outside the reader | observational, synchronous on the calling goroutine (the request's, `Dial`'s) | yes, across requests | any client method | none | n/a: the caller's own goroutine | not involved |
| `Authenticate` | authorization, synchronous on the association's `Serve` | across associations | server methods, `Shutdown` with its context | `AssociationTimeout` | `MaxAssociations`: refused with AARE rejected-transient before it runs | not waited for past `Shutdown`'s context; a late accept is refused |
| `Authorize`, `Variable.Read`/`Write`, `HandleIdentify`/`HandleStatus`, `FileProvider`, `JournalProvider` | authorization, data provider: synchronous on the association's `Serve`, one request at a time per association | across associations | any server method; `Shutdown` with the context it was given (does not wait for its own request) | the request's context: ends at `Shutdown`'s bound (cause `ErrServerClosed`) or `ServerConn.Abort` (`ErrServerConnClosed`); no further callback after that | `MaxAssociations` | `Shutdown` waits within its context and `ServerOptions.DrainTimeout` (5 s by default, since v1.19.0), then cancels and abandons it (counted, `Server.Abandoned`); the association keeps its slot until it returns; `ListenAndServe` waits for it at most `ServeJoinTimeout` (5 s by default since v1.18.0), then abandons it (counted) |
| `FileProvider.Close` at the end of an association | persistence cleanup, on `Serve` during teardown | no | any server method | 10 s | n/a | as the row above |
| Server `Metrics` (since v1.21.0) | observational, one metrics goroutine of the server, bounded queue (256) | no | server methods | none | dropped, counted (`Server.DroppedMetricsEvents`) | not waited for |
| Every record of the server (since v1.20.0; the accept loop, the join and `Shutdown` since v1.19.0) | observational, one log goroutine of the server, bounded queue (256) | no | n/a | none | dropped, counted (`Server.DroppedLogRecords`) | not waited for |
| Server `SecurityEvents` (since v1.20.0) | observational, one events goroutine of the server, bounded queue (256) | no | server methods | none | dropped, counted (`Server.DroppedSecurityEvents`) | not waited for |
| `iso.WithConnectionAuthorizer`, `tls.Config` callbacks | authorization: the listener's handshake goroutine | across connections | listener and server methods | the handshake deadline | 64 handshake places, 8 per peer, 128 handshaking or lingering together: refused at once | `Listener.Close` does not wait; the goroutine lingers, counted (`ListenerStats.Lingering`), with its peer's share and no handshake place (since v1.20.0) |
| `iso.WithLogger`, `iso.WithSecurityEvents` on a `Listener` (since v1.20.0) | observational, one goroutine and one bounded queue (256) of the listener each (one for both before v1.27.0) | with each other only | listener methods | none | dropped, counted (`ListenerStats.DroppedLogRecords`, `DroppedSecurityEvents`) | not waited for |
| custom `Transport`, `TransportListener` | transport extension | as the library calls them | n/a | the context passed | n/a | `Close`/`Abort` close the transport first and wait for the reader's `Receive` and for `Transport.Close` within their context and `DrainTimeout`, then abandon them, accounted in `CloseStats`; `Shutdown` waits for a listener's `Close` within its bound; the server closes a transport once, on a goroutine of its own, and waits for its `Close` at most 1 s after it started and within `Abort`'s or `Shutdown`'s bound, then abandons it, accounted in `Server.Abandoned` (since v1.26.0; also at the normal end of an association under `ListenAndServe`, and a `Receive` before the AARQ, since v1.27.0). A panic of `Send`, `Receive` or `Close` is recovered and ends the association (since v1.27.0) |

### Server

- **Per-connection goroutine**: each association runs in its own `Serve`
  call with its own `serverconn.Conn`; `Serve` closes the transport when
  its context ends.
- **busy**: per-connection one-slot semaphore held while a request is
  dispatched. `Server.Shutdown` closes listeners (each on its own
  goroutine), waits for `busy` per connection, then aborts the
  association; every wait is bounded by its context and
  `ServerOptions.DrainTimeout` (5 s by default, since v1.19.0). When
  that wait ends at the bound, the handlers' context is cancelled with
  `ErrServerClosed`, and handlers check it, and `ServerConn.Abort`, before
  each further call into application code.
- **sendSem**: per-connection one-slot channel that serializes writes;
  the wait for it observes a context. Unsolicited sends (`Broadcast`,
  `SendInformationReport`) wait for it in the caller and start their
  writer goroutine only once they hold it, so a skipped send leaves no
  goroutine. Every write is bounded by `ServerOptions.WriteTimeout`; an
  expired wait or write closes the transport.
- **Transport close**: `serverconn.Conn` closes its transport once
  (`closeOnce`), on a goroutine of its own; nothing is written once it
  started. Waiters (`ServerConn.Abort`, `Shutdown`, a failed write, the
  idle abort) wait for it within their bound; a timer abandons it 1 s
  after it started. The `watchedCall` state CAS counts it once, whoever
  abandons it.
- **frsmTable**: per-connection file handle table with its own mutex;
  `closeAll` takes the handles out under it and calls `FileProvider.Close`
  after releasing it, with a bounded 10-second context.
- **Shutdown from a handler**: a `Shutdown` whose context carries the
  calling association (the handler's context) skips the wait for that
  association's `busy` and `Serve`, and aborts it last. With another
  context it waits for its own request until `DrainTimeout`, then aborts
  it like any other.
- **Lanes** (`internal/lane`): every record of the server, its
  `SecurityEvents` and `Metrics`, and the records and security events of an
  `iso.Listener` go into bounded queues (256) that a goroutine, started
  while something is queued, hands to the application; `Enabled`,
  `WithAttrs` and `WithGroup` of the handler run there too. A full queue,
  a panic or a Goexit drops the item, counted (`Server.DroppedLogRecords`,
  `Server.DroppedSecurityEvents`, `Server.DroppedMetricsEvents`,
  `ListenerStats.DroppedLogRecords`, `ListenerStats.DroppedSecurityEvents`).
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
