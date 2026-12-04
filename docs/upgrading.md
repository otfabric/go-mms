# Upgrading

What to check before an upgrade. [RELEASE.md](../RELEASE.md) has every change; this
page has the changes that can stop a working installation, and what to do about them.

The library stays on v1. Changes that contain what one peer or one callback can hold
are in minor releases, and have no option to restore the behaviour before.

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
