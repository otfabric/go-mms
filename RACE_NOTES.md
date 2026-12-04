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
  reader and the report delivery goroutine run, and of the calls into the
  application's `slog.Handler`. `Close` and `Abort` never wait for an
  operation that ran when they were called, wait for later ones within
  their context, and abandon (and keep accounted) what still runs past
  it. No goroutine identity is used.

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
  `closeAll` runs on cleanup with a bounded 10-second context.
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
- **Report handler during shutdown**: reports can be delivered between
  Close and the reader loop exiting. Handlers should not block. With
  `DialOptions.ReportQueue` the delivery goroutine delivers no report it
  takes from the queue after Close or Abort started; it still empties the
  queue, so a reader waiting for room is not left behind.
