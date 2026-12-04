# Upgrading

What to check before an upgrade. [RELEASE.md](../RELEASE.md) has every change; this
page has the changes that can stop a working installation, and what to do about them.

The library stays on v1. Changes that contain what one peer or one callback can hold
are in minor releases, and have no option to restore the behaviour before.

## To v1.18.0

The isolation of v1.17.0 is now the default, and no option, value or zero value
turns it off (otfabric/engineering ADR-0021: a minor release may change a default
that lets one callback hold a shared goroutine).

| Change | Who notices | What to do |
|---|---|---|
| The `InformationReportHandler` always runs on the report delivery goroutine. `ReportQueue.Length` zero or negative means 1024; there is no inline delivery on the reader any more | A handler that relied on running before the response read after its report. A handler that blocks no longer holds responses, `Close` or `Done` | Where a report must be seen before the response that follows it, use `SetInformationReportInterceptor`, which still runs on the reader. `Close` called from the handler now completes |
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
