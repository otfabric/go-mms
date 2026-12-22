# Upgrading

What to check before an upgrade. [RELEASE.md](../RELEASE.md) has every change; this
page has the changes that can stop a working installation, and what to do about them.

The library stays on v1. Changes that contain what one peer or one callback can hold
are in minor releases, and have no option to restore the behaviour before unless the
section names one.

## To v1.28.0

| Change | Who notices | What to do |
|---|---|---|
| An `Authorizer` or custom `Transport` call that the server stopped waiting for keeps its association's place of `MaxAssociations`, and of its source's `MaxAssociationsPerSource`, until it returns, also after the association ended. Before, it held a further place that no source was charged for | Servers whose `Authorizer` takes longer than `AuthorizeTimeout`: a source that associates again while such calls run is refused at its share. Other sources keep their places | Make the `Authorizer` return in time; watch `AuthorizerStats.Running` |
| A connection is closed with nothing read or sent when connections of its source with a `Receive` or `Send` that did not return hold the source's share | Servers on a custom `Transport` that blocks | Make the calls return when the transport is closed |
| An association keeps its place, and its source's share, until `FileProvider.Close` has closed the files it left open; its end is logged and reported after that | Servers whose `FileProvider.Close` is slow: a source that associates again meanwhile is refused at its share, and the end is reported late | Make `Close` return when its context ends (10 s) |

## To v1.27.0

What a custom `Transport`, a connection authorizer or an observer that does not return
can hold is bounded in the places that were left, and security events no longer share a
queue with log records or raw PDUs. No option restores the behaviour before.

| Change | Who notices | What to do |
|---|---|---|
| At most 128 connections of an `iso.Listener` are handshaking or lingering together. Beyond it a connection is closed when it is accepted, counted in `ListenerStats.RefusedLingering`. Before, only a peer's share of 8 bounded the lingering ones | Listeners whose connection authorizer or `tls.Config` callback does not return: after 128 such calls no connection is accepted until one returns | Honour the callback's `ctx`; watch `Lingering` and `RefusedLingering` |
| The log records and the security events of an `iso.Listener` have a queue and a goroutine each | Programs whose `slog.Handler` and `WithSecurityEvents` function share state without a lock, or rely on the order between a record and an event | Guard what they share |
| The client's `ConnectionClosed` observation waits for the observations queued before it at most 1 s (half of `DrainTimeout` when that is less), with a `RawHook` counted from the end of the release that `Close` makes, on a goroutine of its own. At the bound of `Close` or `Abort` it is delivered, for which they may take 100 ms longer | Programs whose `RawHook` or log handler is that far behind when the association ends: `ConnectionClosed` is then not the last call, and can overlap the others. Programs that treat it as "no more calls" | Guard what a `Metrics` shares with a `RawHook`; use `FlushObservations` or `Close` to know that everything was delivered |
| `ListenAndServe` waits for a `Transport`'s `Close` at most 1 s after it started; one that has not returned holds a place of `MaxAssociations`. While they hold every place no connection is accepted | Servers on a custom `Transport` whose `Close` blocks | Make `Close` return; watch `AbandonedRunning` |
| A `Receive` that waits for the association request and returns for neither its context nor `Close` is counted 1 s after `AssociationTimeout` and holds a place; with every place held a connection is refused before it is read (`ErrLimitReached`) | Servers on such a custom `Transport` | Make `Receive` return when the transport is closed |
| `ListenAndServe` keeps at most `MaxAssociations` and 16 to 128 more connections open; at the bound it accepts nothing until one ends. One source has at most `MaxAssociationsPerSource` and 8 more connections waiting for their association request; a further one is closed without being read | Servers whose clients open many connections at once or hold them open without associating | Raise `MaxAssociations`, and for many waiting connections from one source `MaxAssociationsPerSource` as well |
| With every place of `MaxAssociations` held by `Authorizer` or `Transport` calls that do not return, a further connection is closed with nothing read or sent, instead of being refused with an AARE | Servers whose `Authorizer` or `Transport` does not return | Make the call honour its context |
| `Close` of an `iso` transport under TLS takes at most about 500 ms; before, up to 5 s when the peer read nothing | A peer that stopped reading: its connection ends or is reset without the close_notify alert | None |
| `ListenAndServe` waits for its listener's `Close` at most `ServeJoinTimeout`, then counts it | Servers whose listener takes longer than 5 s to close, such as an `iso.Listener` with a log handler that blocks: `ListenAndServe` returns before | Raise `ServeJoinTimeout`, or watch `AbandonedRunning` |
| `NewClient` returns within 100 ms of its context's end although the `Transport`'s `Receive` does not return, and waits 1 s for its `Close` when the association failed | Clients on a custom `Transport` that blocks | Make `Receive` and `Close` return |
| A panic of a custom `Transport` ends its association with an error matching `ErrCallbackFailed`. Before, it ended the process on a goroutine of the library, and reached the caller of `Serve` or `NewClient` on theirs | Programs that recover such a panic around `Serve` or `NewClient` | Check for `ErrCallbackFailed` |

## To v1.26.0

The server closes a custom `Transport` on a goroutine of its own and waits for its
`Close` within a bound: `Server.Shutdown` returns by its bound, and
`ServerConn.Abort` and an association whose write failed return at most a second
after the `Close` started. A `Close` that has not returned then is counted in
`Server.Abandoned` and `AbandonedRunning`. No option restores the behaviour before.

| Change | Who notices | What to do |
|---|---|---|
| `Shutdown` returns by its bound (the earlier of its context and `DrainTimeout`). Each association's ABRT and the wait for its transport's `Close` take at most a second and end with the bound, so an association still handling a request when the bound ends is closed without an ABRT. Before, each ABRT had a second of its own after the bound, and `Shutdown` waited for the `Close` of a custom `Transport` without a bound | Servers whose `Shutdown` ends at its bound with a request still running: that peer sees the connection close instead of an ABRT. Servers on a custom `Transport` whose `Close` blocks: `Shutdown` now returns | Nothing; watch `Abandoned` and `AbandonedRunning` |
| `ServerConn.Abort`, and a write that fails or is cut, wait for a custom `Transport`'s `Close` at most a second after it started (and `Abort` at most until its context ends); `Serve` can return before such a `Close` has. A `Close` that has not returned then is counted in `Abandoned`, and in `AbandonedRunning` until it returns. `Abort` then returns an error matching `context.DeadlineExceeded` (or its context's error). Nothing is written on the association once its `Close` started. Before, each waited for the `Close` without a bound | Servers on a custom `Transport` whose `Close` blocks | Make `Close` return; read `Abandoned` and `AbandonedRunning` |
| A custom `Transport`'s `Send` gets a context that ends 20 ms before the write's bound (half the time left when that is less): a `Send` that returns when its context ends is no longer counted in `Abandoned` | Monitoring that reads `Abandoned`: write timeouts on `iso.Listener` connections no longer raise it | Nothing |

## To v1.25.0

The server's `Authorizer` decides each request within `ServerOptions.AuthorizeTimeout`
(5 s by default); a server association ends without waiting for a custom
`Transport`'s `Send` that ignores its context and `Close`; the per-source share stays
below `MaxAssociations`, and `MaxAssociations` has an upper limit. A client whose
association ends on its own closes a custom `Transport` without waiting for its
`Close`. No option restores the behaviour before.

| Change | Who notices | What to do |
|---|---|---|
| An `Authorizer` call that has not returned within `ServerOptions.AuthorizeTimeout` (zero: 5 s) refuses its request (ServiceError access, object-access-denied; the reason matches `ErrDecisionTimedOut`) and is abandoned: counted in `Server.AuthorizerStats`, `Abandoned` and `AbandonedRunning`, holding one place of `MaxAssociations` until it returns. The association's next requests are refused without calling the Authorizer while it runs. A negative value, or one above `MaxAuthorizeTimeout` (1 minute), is refused by `ServerOptions.Validate`. Before, the server waited for the Authorizer until it returned or `Shutdown` stopped waiting | Servers whose Authorizer can take longer than 5 s, such as one that asks a remote directory: those requests are now refused | Make the decision within the bound, honour its `ctx` (it now carries the deadline), or set `AuthorizeTimeout` up to 1 minute; watch `AuthorizerStats` (example below) |
| A server write whose custom `Transport` `Send` ignores its context and `Close` is abandoned at its bound (`WriteTimeout`, the deadline of an unsolicited send, or the 1 s of the ABRT of `IdleTimeout`); the transport is closed and `Serve` returns, giving back the association's slot and share. The `Send` is counted in `Abandoned` and `AbandonedRunning` and holds one place of `MaxAssociations` until it returns. Before, `Serve` waited for it | Servers on a custom `Transport` whose `Send` can block past its context: `Serve` now returns where it waited, and new associations may be refused while such calls hold places | Make `Send` return when its context ends or the transport is closed; watch `AbandonedRunning` |
| `MaxAssociationsPerSource` stays below `MaxAssociations` when `MaxAssociations` is above 1. An explicit share of `MaxAssociations` or more is refused (`ServerOptions.Validate`, so `Serve` and `ListenAndServe` return the error before they read or accept), whatever `Authenticate` and `IdleTimeout` are. Zero or a negative share means 8, or `MaxAssociations` − 1 when that is smaller (1 for 2). `MaxAssociations` 1 is unchanged | Servers with `MaxAssociations` from 2 to 8 and the default share: one source now holds `MaxAssociations` − 1. Servers that set the share to `MaxAssociations` or more: they no longer serve | Leave the share below `MaxAssociations`. A device that gives every association to one upstream sets `MaxAssociations` to 1 or accepts the share (example below) |
| Every connection is counted against a source for `MaxAssociationsPerSource`. Before, not every connection served was | Programs and test harnesses that serve more associations than the share at a time from one peer over a transport of their own | Keep such a peer below the share, or set `MaxAssociations` to 1 for a device with one upstream |
| `MaxAssociations` above `MaxAssociationsLimit` (65535) is refused by `ServerOptions.Validate`. Before, any value was taken, `math.MaxInt` included, which removed the bound | Servers that set a larger value, `math.MaxInt` in particular | Set the number of associations the device serves |
| A client whose association ends on its own (the peer closes, `AbandonedRequestTimeout`, a failed read or write) cancels its reader first and closes a custom `Transport` on a goroutine of its own: `Done` and `Err` report the end at once; a `Close` that has not returned within `DrainTimeout` is counted in `CloseStats` until it returns. Before, the goroutine that ended the association called the `Transport`'s `Close` and waited for it, so a `Close` that blocked kept `Done` open | Clients on a custom `Transport` whose `Close` blocks; code that checks right after `Done` that the transport was closed | Make `Close` return; read `CloseStats` |
| `iso.ListenerStats.LingeringTotal` counts every handshake goroutine counted in `Lingering`, also those that `Listener.Close` left | Nobody; monitoring may read it | Nothing |

Bounding and watching the Authorizer:

```go
srv := mms.NewServer(mms.ServerOptions{
	Authorize:        policy.Authorize,
	AuthorizeTimeout: 2 * time.Second, // zero: 5 s; at most mms.MaxAuthorizeTimeout
})
// ...
if st := srv.AuthorizerStats(); st.Running > 0 {
	log.Printf("authorizer: %d calls past their bound still run (%d in all, %d returned late, %d requests refused without a call)",
		st.Running, st.Abandoned, st.Late, st.NotCalled)
}
```

A device that serves one upstream with every association:

```go
// Before: MaxAssociations: 4, MaxAssociationsPerSource: 4 (now refused).
srv := mms.NewServer(mms.ServerOptions{MaxAssociations: 1}) // the one association is the upstream's
// Or keep MaxAssociations 4: the upstream holds 3 (the default share), one stays free.
```

## To v1.24.0

A request whose caller gave up after it was sent holds its outstanding-request slot
at most `MMSOptions.AbandonedRequestTimeout`, 30 s by default: if the server has not
answered it by then, the association ends. A negative value of
`AbandonedRequestTimeout`, `ServerOptions.AssociationTimeout`,
`ServerOptions.WriteTimeout` or `iso.WithHandshakeTimeout` is an error at the
earliest call that can return one; zero means the default. No value means no bound.

| Change | Who notices | What to do |
|---|---|---|
| `MMSOptions.AbandonedRequestTimeout` zero means 30 s. A request whose caller gave up (its context ended, or `RequestTimeout`) after it was sent, and that the server has not answered 30 s later, ends the association: `Done` is closed, the pending requests fail with `ErrClosed`, `Err` matches `ErrClosed` and `ErrInvokeTimeout`, and the log has `mms: ending association: abandoned request unanswered`. `Client.AbandonedRequestStats` counts these requests. Before, zero kept such a request outstanding, and its slot taken, until the server answered | Clients whose requests time out against a server that answers more than 30 s after the caller gave up, or never: the association now ends where it went on before, and a program that reconnects on `Done` reconnects | Set `AbandonedRequestTimeout` to the longest late answer you accept; read `AbandonedRequestStats` and `Err` |
| A negative `MMSOptions.AbandonedRequestTimeout` is refused: `NewClient` and `iso.Dial` return an error matching `ErrInvalidArgument` before anything is sent or dialled. Before, it kept such a request outstanding without a bound | Programs that set it negative | Use zero for the default or the longest late answer you accept |
| A negative `ServerOptions.AssociationTimeout` or `WriteTimeout` is refused: `NewServer` keeps the error, and `Serve` and `ListenAndServe` return it, matching `ErrInvalidArgument`, before they read or accept anything (`ListenAndServe` closes the listener). In v1.23.0 a negative value meant the default; before, it disabled the bound | Servers built with a negative value: they serve nothing | Use zero for the default or the longest wait you accept; check with `ServerOptions.Validate` where the options are built |
| A negative `iso.WithHandshakeTimeout` is refused: `iso.Listen`, `iso.Dial` and `iso.DialTCP` return an error matching `mms.ErrInvalidArgument` before they bind or dial, and a `Listener` of `iso.NewListener` accepts nothing (`Accept` returns the error; `Close` closes the `net.Listener`). In v1.23.0 it meant 10 s; before, it disabled the bound | Programs that pass a negative value | Use zero for the default or a positive value; check with `iso.ValidateOptions` |

Checking options where they are built, since `NewServer` and `iso.NewListener` return
no error:

```go
opts := mms.ServerOptions{AssociationTimeout: assocTimeout, WriteTimeout: writeTimeout}
if err := opts.Validate(); err != nil {
	return err // matches mms.ErrInvalidArgument
}
isoOpts := []iso.Option{iso.WithHandshakeTimeout(handshakeTimeout)}
if err := iso.ValidateOptions(isoOpts...); err != nil {
	return err
}
srv := mms.NewServer(opts)
ln := iso.NewListener(tcpListener, isoOpts...)
```

## To v1.23.0

`Server.Shutdown` and `iso.Listener.Close` end the queues of the application's
log handler, security events and metrics within their bound and count what they
stop waiting for; `Shutdown` counts every `Serve` it stops waiting for; no
timeout option of the server or the listener can be set to wait for a peer
without a bound. No option restores the behaviour before.

| Change | Who notices | What to do |
|---|---|---|
| `Server.Shutdown` hands what is queued for `Logger`, `SecurityEvents` and `Metrics` to the application before it returns, within its bound (`ctx`, `DrainTimeout`). Past the bound it discards the rest, counted in `DroppedLogRecords`, `DroppedSecurityEvents` and `DroppedMetricsEvents`, and counts a call still running in `Abandoned` and the new `AbandonedRunning`. Nothing queued runs after `Shutdown` returned; records and events after it are dropped, counted | Servers whose log handler, security-events function or metrics are slow or block: `Shutdown` may now take up to `DrainTimeout` for them. Programs that expected records or events from abandoned associations after `Shutdown` | Make those callbacks fast, or give `Shutdown` the deadline you accept. Read `Abandoned` and `AbandonedRunning` after it (example below) |
| `Server.Shutdown` counts each `Serve` it stops waiting for in `Abandoned`, once, whether it is handling a request or is inside other application code (a `FileProvider`'s `Close` of the handles its association left open, a custom `Transport`), and logs `mms: shutdown stopped waiting for connections`. An `Authenticator` still running at `AssociationTimeout` is counted then | Monitoring that alerts on `Abandoned` | Expect it to count these too; `AbandonedRunning` says how many still run |
| `iso.Listener.Close` hands the queued log records and security events to the application within the handshake timeout, then discards the rest (`ListenerStats.DroppedEvents`) and counts a call still running (`ListenerStats.AbandonedEvents`, `AbandonedEventsRunning`). Records and events after `Close`, such as the refusal by a connection authorizer that returns after `Close`, are dropped, counted | Programs with a slow or blocked listener log handler: `Close` may take up to the handshake timeout. Code that expected events after `Close` | Make the handler fast; read `ListenerStats` after `Close` |
| A negative `ServerOptions.AssociationTimeout`, `ServerOptions.WriteTimeout` or `iso.WithHandshakeTimeout` means the default (30 s, 10 s, 10 s); before, it disabled the bound | Programs that set a negative value to wait without a bound | Set the longest wait you accept (example below) |
| `Close` called from a callback leaves no goroutine of the library waiting for its drain bound: the callback's own delivery goroutine drains the queue behind it, and a timer ends it at the bound | Nobody, unless a test counted goroutines | Nothing |

Reading what `Shutdown` stopped waiting for:

```go
err := srv.Shutdown(ctx)
if n := srv.AbandonedRunning(); n > 0 {
	// Callbacks of the application that still run; each Serve among them
	// keeps its association's MaxAssociations slot until it returns.
	log.Printf("shutdown: %d callbacks still running (%d abandoned in all): %v", n, srv.Abandoned(), err)
}
log.Printf("shutdown: dropped %d log records, %d security events, %d metrics events",
	srv.DroppedLogRecords(), srv.DroppedSecurityEvents(), srv.DroppedMetricsEvents())
```

Replacing a negative timeout with the longest wait you accept:

```go
// Before: AssociationTimeout: -1 and WriteTimeout: -1 waited without a bound.
srv := mms.NewServer(mms.ServerOptions{
	AssociationTimeout: 2 * time.Minute,
	WriteTimeout:       time.Minute,
})
ln, err := iso.Listen(":102", iso.WithHandshakeTimeout(time.Minute)) // was -1
```

## To v1.22.0

`ServerOptions.MaxAssociationsPerSource` is 8 by default, and an IPv6 source is
its /64. No zero or negative value removes the share. Since v1.25.0 a share of
`MaxAssociations` or more is refused (see To v1.25.0): no setting lets one source
take every slot of a server of more than one association.

| Change | Who notices | What to do |
|---|---|---|
| One source (an IPv4 address, or an IPv6 /64) holds at most 8 associations at a time by default; the next one from it is refused like one beyond `MaxAssociations` (logged with limit `MaxAssociationsPerSource`, `Serve` returns an error matching `ErrLimitReached`). Zero or a negative value means 8; before, they meant no limit, the default | Servers that serve more than 8 associations at a time from one address or one IPv6 /64: a gateway, a proxy or NAT in front of many clients, or tests that connect many clients over real TCP from one host | Set `MaxAssociationsPerSource` to the number one source needs, below `MaxAssociations` (example below) |
| IPv6 sources are counted by their /64 for `MaxAssociationsPerSource`, as `iso.Listener` groups its peers; before, each address on its own | Servers with a per-source limit and IPv6 clients that share a /64 | Raise the limit for such networks |

Allowing one gateway more associations:

```go
srv := mms.NewServer(mms.ServerOptions{
	MaxAssociations:          100,
	MaxAssociationsPerSource: 32, // a gateway in front of up to 32 clients
})
```

## To v1.21.0

No server `Metrics` method runs on an association's goroutine; `Close` drains
what is queued within its bounds, also behind a callback that is running; two
optional server limits (off by default). No option restores the behaviour
before.

| Change | Who notices | What to do |
|---|---|---|
| The server's `Metrics` methods are called on a goroutine of their own, after the event, in order; one that calls `runtime.Goexit` loses its event (`Server.DroppedMetricsEvents`) and no longer ends the association. The client's `Metrics` is unchanged | Code that read server metrics synchronously after a request or an association, or relied on the call running on the association's goroutine | Wait for the event |
| `Client.Close` waits within its context and `DialOptions.DrainTimeout` for an observation or report callback that is running when it is called, and delivers what is queued behind it; only past that bound is the rest discarded and the callback abandoned (`Client.CloseStats`). Before, Close discarded the queue at once behind any callback that was still running after the release. Called from a callback, Close recognises it and does not wait for it: it returns at once, the callback is counted as abandoned, and the queue drains behind it within the same bound | Programs whose observation or report callbacks are slow and that call `Close` from another goroutine: `Close` may now take up to `DrainTimeout` | Give `Close` a context with the deadline you accept, or call `Abort`, which does not wait for a running callback |
| New `ServerOptions.MaxAssociationsPerSource` and `ServerOptions.IdleTimeout`, both off by default | Nobody unless set | Set them where one source must not take every `MaxAssociations` slot, or idle associations must end (see LIMITS.md) |

Bounding `Close` while callbacks may be slow, or not waiting for them at all:

```go
ctx, cancel := context.WithTimeout(context.Background(), time.Second)
defer cancel()
if err := c.Close(ctx); err != nil { // waits for a running callback at most 1 s
	log.Printf("close: %v", err)
}
if st := c.CloseStats(); st.Abandoned > 0 {
	log.Printf("close: %d callbacks abandoned, %d still running", st.Abandoned, st.Running)
}
// Or, where no callback is worth waiting for:
_ = c.Abort(ctx)
```

Waiting for a server metrics event instead of reading it right after the request:

```go
type countingMetrics struct {
	mms.NopMetrics
	requests chan mms.RequestEvent
}

func (m countingMetrics) ObserveRequest(ev mms.RequestEvent) { m.requests <- ev }

m := countingMetrics{requests: make(chan mms.RequestEvent, 16)}
srv := mms.NewServer(mms.ServerOptions{Metrics: m})
// ... a client sends Identify ...
ev := <-m.requests // the event arrives after the response, on the server's own goroutine
```

## To v1.20.0

No application log handler or security-events function runs while a handshake
place of an `iso.Listener` or a `MaxAssociations` slot of the server is held, and
a client's `Transport.Send` is bounded by the library. No option restores the
behaviour before.

| Change | Who notices | What to do |
|---|---|---|
| Every record of the server reaches the `slog.Handler` on a goroutine of the server, after the event, in order; so do the records of an `iso.Listener`. `Enabled`, `WithAttrs` and `WithGroup` of the handler are called there too. Ones that do not fit (256) are counted (`Server.DroppedLogRecords`, `ListenerStats.DroppedEvents`) | Tests that read a server's or listener's log right after the operation | Wait for the record itself |
| `ServerOptions.SecurityEvents` and `iso.WithSecurityEvents` are called on a goroutine of their own, after the event, in order; one that calls `runtime.Goexit` loses its event (`Server.DroppedSecurityEvents`, `ListenerStats.DroppedEvents`) and no longer ends the association | Code that read the events synchronously after a request, or relied on the call running on the association's goroutine | Wait for the event; do not rely on the goroutine |
| An association gives its `MaxAssociations` slot back before the application is told that it ended or was refused (records, `SecurityEvents`, `Metrics`, the `FileProvider`'s `Close` of its handles) | Nobody, unless a program counted on the slot being held until those returned | Nothing |
| A handshake goroutine of an `iso.Listener` that lingers past its deadline keeps no handshake place; `ListenerStats.Lingering` is no longer capped at 64 (each peer has at most 8) | Programs that read `Lingering` as bounded by 64 | Read it as a gauge; limit connections per source network at the edge |
| Each client `Transport.Send` runs on a goroutine of its own and is bounded by `DialOptions.SendTimeout` (5 s by default) as well as the request's deadline: a write without a request deadline now has one. A Send that has not returned by then is abandoned (`Client.CloseStats`), the association ends, and the request fails with `ErrOutcomeUnknown` (also `ErrClosed`, `context.DeadlineExceeded`) | Applications writing PDUs that take more than 5 s on a slow link | Raise `SendTimeout`. Treat `ErrOutcomeUnknown` as "the request may have been carried out" |

Allowing slow writes, and treating an unknown outcome as possibly carried out:

```go
c, err := iso.Dial(ctx, addr, iso.WithClientDialOptions(mms.DialOptions{SendTimeout: 30 * time.Second}))
if err != nil {
	return err
}
if _, err := c.Write(ctx, req); errors.Is(err, mms.ErrOutcomeUnknown) {
	// The write may have reached the server: read the value back on a new
	// association before writing again.
}
```

Waiting for a server's log record in a test instead of reading the log right away:

```go
type waitHandler struct {
	slog.Handler
	seen chan string
}

func (h waitHandler) Handle(ctx context.Context, r slog.Record) error {
	h.seen <- r.Message
	return h.Handler.Handle(ctx, r)
}

// The server adds attributes (WithAttrs): keep the wrapper around them.
func (h waitHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return waitHandler{Handler: h.Handler.WithAttrs(as), seen: h.seen}
}

func (h waitHandler) WithGroup(name string) slog.Handler {
	return waitHandler{Handler: h.Handler.WithGroup(name), seen: h.seen}
}

h := waitHandler{Handler: slog.NewTextHandler(io.Discard, nil), seen: make(chan string, 64)}
srv := mms.NewServer(mms.ServerOptions{Logger: slog.New(h)})
// ...
for msg := range h.seen {
	if msg == "mms: association ended" {
		break
	}
}
```

## To v1.19.0

No application code runs on the client's reader in any configuration, and no
shutdown waits for application code past a bound of the library's own
(otfabric/engineering ADR-0021). No option restores the behaviour before.

| Change | Who notices | What to do |
|---|---|---|
| `SetInformationReportInterceptor` is deprecated. The interceptor runs on the report delivery goroutine, right before the handler, and no longer runs before the response read after its report | Applications that used it to see a report before the response it precedes, such as the IEC 61850 LastApplError before the negative response to a control write (IEC 61850-8-1:2011 20.6.5, 20.7.5, 20.8.5, 20.10.2.4) | Open a `Client.WatchReports` watch on the report's variable before the request and receive from it after the request returned (example below). Move the rest of the interceptor's work into the handler |
| `ReportWait` holds a response for at most `ReportQueue.WaitTimeout` in all, however many reports precede it; before, each report could cost a `WaitTimeout` | Applications that chose `ReportWait` so that a handler a little faster than `WaitTimeout` loses nothing | Handle `LostBefore` as for the other policies, or raise `WaitTimeout` |
| `Close` and `Abort` wait for the client's goroutines within their context and at most `DialOptions.DrainTimeout` (5 s by default), also with `context.Background()`. They take the queued reports out at once (`ReportStats.Discarded`), `Abort` discards the optional observations at once, and past the bound what is queued is discarded and running application code abandoned. Their records no longer call the `slog.Handler` on their goroutine | Applications that expected `Close(context.Background())` to wait for a slow `ConnectionClosed` observer or a slow log handler | Read `Client.CloseStats()` to see what was discarded or abandoned; raise `DrainTimeout` where a callback legitimately needs longer. There is no unbounded value |
| `Close` waits for the Conclude-Response at most `DialOptions.ConcludeTimeout` (5 s by default), and then closes the transport and returns an error matching `context.DeadlineExceeded` | Applications whose servers answer the Conclude after more than 5 s | Raise `ConcludeTimeout` |
| `Server.Shutdown` waits for requests in progress, listeners and `Serve` at most `ServerOptions.DrainTimeout` (5 s by default), also with `context.Background()`, and then returns `context.DeadlineExceeded`. Called from a handler with a context other than its own, it no longer waits for itself until that context ends | Servers whose requests legitimately take longer than 5 s to finish during `Shutdown` | Raise `ServerOptions.DrainTimeout` |
| The server's records of the accept loop, the join of `ListenAndServe` and `Shutdown` reach the `slog.Handler` on a goroutine of the server, after the event; ones that do not fit are counted in `Server.DroppedLogRecords` | Tests that read a log right after `Shutdown` returned | Wait for the record itself |
| `FlushObservations` is a completion barrier that takes no place in the queue | Nobody, unless a program relied on a flush taking a place in a full queue | Nothing |

Correlating a control's LastApplError with its write:

```go
lastApplError := mms.ObjectName{Scope: mms.ObjectScopeVMD, ItemID: "LastApplError"}
w, err := c.WatchReports(mms.ReportWatchOptions{Variables: []mms.ObjectName{lastApplError}})
if err != nil {
	return err
}
defer w.Close()
_, werr := c.Write(ctx, req)
if werr != nil {
	select {
	case ind := <-w.Reports(): // read before the response: already here
		cause = decodeLastApplError(ind)
	default: // the server sent none
	}
}
```

The CommandTermination of an operate arrives after the response: open a watch on the
control's `Oper` variable before the operate and receive from it with a context.

## To v1.18.0

The isolation of v1.17.0 is now the default, and no option, value or zero value
turns it off (otfabric/engineering ADR-0021: a minor release may change a default
that lets one callback hold a shared goroutine).

| Change | Who notices | What to do |
|---|---|---|
| The `InformationReportHandler` always runs on the report delivery goroutine. `ReportQueue.Length` zero or negative means 1024; there is no inline delivery on the reader any more | A handler that relied on running before the response read after its report. A handler that blocks no longer holds responses, `Close` or `Done` | Where a report must be seen before the response that follows it, use `Client.WatchReports` (since v1.19.0; in v1.18.0 `SetInformationReportInterceptor`, which then still ran on the reader). `Close` called from the handler now completes |
| A full report queue loses reports, and says so: `InformationReportIndication.LostBefore` on the next delivered report, `Client.ReportStats().Lost`, one `ReportDropObserver` event per report, a Warn record per overflow episode | Applications that receive reports faster than their handler returns | Check `LostBefore` and resynchronise (see the example below). Size `ReportQueue.Length` to the largest burst; LIMITS.md has the sizing |
| `ReportWait` waits at most `ReportQueue.WaitTimeout` (1 s by default) for room, and after a wait that expired does not wait again until the handler has taken a report; then it loses the report as `ReportDropNewest` does. Before, it waited without a bound | Applications that chose `ReportWait` so that no report is ever lost | Handle `LostBefore` as for the other policies |
| With a `RawHook`, `Metrics` or `Logger`, the observation queue is always on (`ObservationQueue.Length` zero or negative means 1024). The `RawHook`, the ConnectionClosed observation, the `ReportDropObserver` and the reader's log records are delivered on one goroutine of the client, in order, after the event; a full queue drops, counted | Capture tools that attribute a PDU to the operation that was running when the `RawHook` was called, or that read their capture right after a request returned. Applications that expect `ConnectionClosed` before `Close` returns | Call `Client.FlushObservations(ctx)` before reading what the hooks recorded. Wait for the ConnectionClosed observation itself, not for `Close` |
| The reader's log records below `ObservationQueue.LogLevel` (Info by default) are not logged | Applications that logged the reader's Debug records through a Debug logger | Set `ObservationQueue.LogLevel` to `slog.LevelDebug` |
| `ServerOptions.ServeJoinTimeout` zero or negative means 5 s: `ListenAndServe` returns at most 5 s after its accept loop stopped, and counts what is still inside a callback in `Server.Abandoned` | Servers whose handlers, `Variable`s or providers take longer than 5 s after `Shutdown` | Make callbacks follow their context; raise `ServeJoinTimeout` where they legitimately need longer. There is no unbounded value |

Handling a loss in the report handler:

```go
c.OnInformationReport(func(ind *mms.InformationReportIndication) {
	if ind.LostBefore > 0 {
		// Reports were lost locally, before this one. An IEC 61850 client
		// resynchronises: a GI for an unbuffered RCB; for a buffered RCB,
		// write the EntryID of the last report it processed and enable it
		// again (IEC 61850-7-2, 17.2 and 17.3).
		resync(ind.LostBefore)
	}
	process(ind)
})
```

A capture tool that reads its recording after an operation:

```go
v, err := c.Read(ctx, ref)
if ferr := c.FlushObservations(ctx); ferr != nil {
	return ferr // the hook is still blocked, or ctx ended
}
frames := recorder.Take() // every PDU of the Read is recorded now
```

## To v1.17.0

Nothing changes by default. Recommended where the application's callbacks may block:

| Option | What it bounds |
|---|---|
| `DialOptions.ReportQueue` (since v1.11.0) and `DialOptions.ObservationQueue` | The client's reader then runs no report handler, `RawHook`, ConnectionClosed observation, `ReportDropObserver` or log handler: one that blocks no longer holds the responses, `Close` or `Client.Done`. Observations are delivered from one goroutine, in order; a full queue drops, counted (`Client.ObservationStats`). The ConnectionClosed observation may then arrive after `Close` returned |
| `ServerOptions.ServeJoinTimeout` | `ListenAndServe` returns at that bound after its accept loop stopped, also while a handler, `Variable` or provider has not returned |

`Shutdown` called from a server callback with the callback's own context now returns once the other associations are done, and aborts the caller's association without answering its request.

## To v1.16.0

| Change | What to do |
|---|---|
| An `iso.Listener` counts IPv6 peers by their /64: the clients of one IPv6 /64 share 8 handshake places, and link-local clients of one link share fe80::/64. IPv4 addresses are counted on their own, as before | Nothing for clients that open a few connections at a time. Many clients behind one IPv6 /64 that connect at once (a gateway, a NAT64) may see a connection closed at once (`ListenerStats.RefusedPeer`); they retry, or connect over IPv4 or through separate prefixes |
| A connection holds its handshake place for at most the handshake deadline (`WithHandshakeTimeout`, 10 s): at the deadline the listener closes it even while the connection authorizer, a `tls.Config` callback or `WithSecurityEvents` still runs, and discards what the callback returns later | Return from the connection authorizer and the `tls.Config` callbacks within the deadline, or watch the authorizer's `ctx`. A callback that needs longer than 10 s raises `WithHandshakeTimeout`. Watch `ListenerStats.TimedOut` and `ListenerStats.Lingering` |
| `iso.Listener.Close` (and with it `Server.Shutdown` and `ListenAndServe`) returns without waiting for a handshake goroutine whose opening had not ended. Its callback, then `WithSecurityEvents` and the logger, may run after `Close` returned | A callback must not use what the application frees after `Close` returned, or must check for it. A test that relied on `Close` waiting for its callback waits for the callback itself, or for `ListenerStats.Lingering` to reach 0 |
