# Testing

Set-up and the pull request gate are in [CONTRIBUTING.md](CONTRIBUTING.md).
`make help` lists every target. The Makefile sets `GOWORK=off`.

## Tiers

| Tier | Command | Prerequisites | Runs in CI |
|---|---|---|---|
| Unit and e2e | `make test` | Go | `ci.yml` |
| Race detector | `make test-race` | Go, cgo for `-race` | `ci.yml` |
| Self-recognition of `Close` without inlining | `make test-noinline` (`-gcflags=all=-l`, `-race`) | Go, cgo for `-race` | `ci.yml` (quality job) |
| End-to-end only | `make e2e` | Go | as part of the test jobs |
| Coverage gate | `make coverage` (alias `make coverage-check`) | Go | `ci.yml`, job `quality` |
| Fuzz | `make fuzz`, `make fuzz-short`, `make fuzz-ber`, `make fuzz-pdu` | Go | `ci.yml`, 10 s per target |
| Chaos and stress | `make chaos` | Go | `ci.yml`, job `quality`, `CHAOS_DURATION=5s` |
| Interop | `make interop`, `make interop-all` | Docker and adapter images | `interop.yml`, one job per stack |
| Benchmarks | `make bench` | Go | no |
| Build for other platforms | `make cross`, `make test-armv7` | Go | no |
| 32-bit platform | `GOARCH=386 go test ./...` | Go on linux/amd64 (386 binaries run natively) | `nightly.yml`, job `test-386` |
| All local gates | `make check` | golangci-lint, govulncheck | no, CI runs its parts |

`make cross` and `make test-armv7` only compile. The 32-bit tests run in
`nightly.yml` on linux/386, where an `int` is 32 bits.

## When CI runs

| Event | Workflow | What runs |
|---|---|---|
| Pull request | `pr.yml` | `docs.yml` (docsync, otfabric-policy) always; `ci.yml` and `interop.yml` unless every changed file is documentation; then `OT Fabric Required Checks` |
| Push to a branch | none | nothing; dispatch `ci.yml` or `interop.yml` to test a branch without a pull request |
| Push to `main` | `docs.yml` | docsync and otfabric-policy; the merged commit was tested as the pull request's merge commit |
| Nightly, by hand | `nightly.yml`, `self-interop.yml` | long fuzz and chaos; this commit against the latest published go-mms |
| Release | `release.yml` | the shared release workflow tests the release commit again |

Documentation means an added or modified `*.md` file outside `.github/`,
`testdata/` and `vendor/`, other than `AGENTS.md` and `CLAUDE.md`. A deleted
or renamed document, or any other file, runs everything. `OT Fabric Required
Checks` fails unless every job that applies succeeded; its summary lists
them.

## End-to-end suite

`e2e/` runs the go-mms client against the go-mms server over real TCP through
`transport/iso`. `TestAPICoverage` (`e2e/coverage_test.go`) keeps the suite
covering every exported `Client`, `Server` and `ServerConn` method. A peer
written by this project proves self-consistency, not interoperability.

## Chaos

The chaos and stress tests in `e2e/chaos_test.go` use `internal/chaos` to
inject faults. Under `go test` they run for 500 ms with seed 1.

| Variable | Meaning |
|---|---|
| `MMS_CHAOS_DURATION` | run time of each timed test, a Go duration; `make chaos` sets it from `CHAOS_DURATION` (default 30s). Six tests run one after the other, so keep `CHAOS_TIMEOUT` (default 30m) above six times this value |
| `MMS_CHAOS_SEED` | seed; `0` picks a time-based seed; `make chaos` sets it from `CHAOS_SEED` (default 0) |

Each run logs its seed. Replay a failure with
`make chaos CHAOS_SEED=<seed>`. [RACE_NOTES.md](RACE_NOTES.md) lists what each
test exercises.

## Interop

The interop suite has the build tag `interop`. Its peers, images, environment
variables and results are in [INTEROP.md](INTEROP.md) and
[interop/README.md](interop/README.md). `TestInteropCoverage`
(`interop/coverage_test.go`) fails when an exported method has no interop test
or written exemption.

A missing Docker or image fails the test rather than skipping it. `t.Skip` in
the suite is used only where the selected peer does not support the scenario,
so a green run of one stack does not cover every test. Read the skips in the
output.

`MMS_INTEROP_REQUIRE_CALLS=1` turns the skip for a client adapter that answers
`unsupported` into a failure, so an adapter image that loses a call cannot pass
unnoticed. `interop.yml` sets it for every stack except dscsystems, whose client
has six documented gaps.

## Goroutine leaks

Packages that start goroutines (root, `transport/iso`, `internal/serverconn`,
and `e2e`) run `goleak.VerifyTestMain` in `leak_main_test.go`: a goroutine left
running after the tests fails the package. `go.uber.org/goleak` is a test-only
dependency.

## Lifecycle contract matrix

The rows of the contract test matrix (otfabric/engineering
standards/lifecycle.md) and the tests that hold them. Tests in the root
package unless a directory is given. They wait for events through channels or
`testing/synctest`, not `time.Sleep`.

| Row | Contract | Tests |
|---|---|---|
| L1 | Close is idempotent | `TestCloseAlreadyClosed`, `TestDoubleClose`, `TestCloseWithTimeout`, `TestShutdownTwice`, `TestTransportCloseIdempotent` (`transport/iso`) |
| L2 | Concurrent Close | `TestDoubleCloseConcurrent`: both return nil, `Done` closed, no goroutine left |
| L3 | Close during receive | `TestCloseDuringInFlightRequest`, `TestReaderExitClosesTransport`, `TestConcludeWithoutRequestEndsAssociation`, `TestConcurrentCloseReceive` (`transport/iso`) |
| L4 | Close during a stalled write | `TestCloseBoundedByContextWhileWriteStalled` (goleak), `TestStalledWriteEndsAssociation`, `TestCloseWritesNoQueuedRequest`, `TestConcurrentCloseSend` (`transport/iso`) |
| L5 | Cancel during connect or association | `TestServer_AssociationTimeout`, `TestDialContextCancellation`, `TestShutdownWaitsForAssociatingServe`, `TestListener_SlowHandshake` (`e2e`) |
| L6 | Cancel during a request | `TestContextCancellationDuringRequest`, `TestClient_RequestTimeout_Loopback`, `OutstandingWaitHonoursContext` (`negotiated_limits_test.go`) |
| L7 | Late response after cancel | `TestSpec_9506_2_8_2_AbandonedRequestStaysOutstanding`, `TestContextCancellationDuringRequest`, `TestLateResponseAfterCancel` (`internal/invoke`) |
| L8 | Reconnect | not applicable: the library does not reconnect; dial retry is `RetryPolicy` (`TestDial_WithRetry` in `e2e`, `TestBackoffMultiplierValues`) |
| L9 | A callback re-enters the server | `TestReadCallbackRegistersHandlers`, `TestBlockedCallbackDoesNotStopOtherAssociations`, `TestSetVariableReadWhileReading` |
| L10 | A callback calls Close | `TestReportHandlerEndsAssociation`, `TestReportQueueHandlerAborts` |
| L11 | A slow callback | `TestReportQueueSlowHandler`, `TestDefault_BlockedReportHandlerHoldsNoResponse`: a response is read while the InformationReport handler runs, with the default options too. A callback that does not return normally: `TestServerCallbackNotReturningNormally` (every server handler, callback and provider method), `TestAuthenticatorNotReturningNormally`, `TestMetricsNotReturningNormally`, `TestFileCloseAtEndNotReturningNormally`, `TestRawHookNotReturningNormally`, `TestReportHandlerNotReturningNormally`, `TestListenerTLSCallbackNotReturningNormally` (`transport/iso`), `TestFileOpenPositionClosesHandle` (the handle of a FileOpen whose skip to `initialPosition` fails or does not return normally is closed) |
| L12 | Bounded queues and outstanding requests | `OutstandingCallingLimit`, `FailFast` (`negotiated_limits_test.go`), `TestCloseWhileConcurrentRequests`, `TestListener_HandshakeCapacityRefusesAtOnce`, `TestListener_HandshakePerPeerLimit`, `TestListener_AdmittedCountedApart`, `TestListener_IPv6PeersShareTheir64`, `TestListener_BlockedAuthorizerGivesBackItsPlaceAtTheDeadline`, `TestListener_BlockedTLSCallbackGivesBackItsPlaceAtTheDeadline`, `TestListener_BlockedSecurityEventsHoldsNoPlace`, `TestListener_BlockedLogHandlerHoldsNoPlace`, `TestListener_LingeringIsBoundedOverall`, `TestListener_LingeringKeepsThePeerShare`, `TestListener_AdmittedGivesBackThePeerShare` (`transport/iso`), `TestChaos_OutstandingLimit` (`e2e`), `TestReportQueueSlowHandler`, `TestReportQueueWait`, `TestReportWait_Bounded`, `TestReportQueue_ByteBudget`, `TestObservationQueue_ByteBudget`, `TestReportQueueAbort`, `TestReportQueueCloseWithWaitingReader`, `TestReportQueueDrainsOnPeerEnd` (the report and observation queues), `TestServerLimitMaxAssociations` (`ServerOptions.MaxAssociations` at max−1, max and max+1, negative, `math.MaxInt`), `TestServer_NegativeTimeoutServesNothing`, `TestServer_NegativeTimeoutAcceptsNothing`, `TestNewClient_NegativeAbandonedRequestTimeoutRefused`, `TestServerOptions_Validate`, `TestDialOptions_Validate`, `TestListener_NegativeHandshakeTimeoutAcceptsNothing`, `TestValidateOptions_NegativeRefusedBeforeAnyConnection` (`transport/iso`: a negative timeout is refused before anything is read, accepted, bound or dialled), `TestAllHelperOptions` (the `*All` helper maxima), `TestListenerTSDUBound`, `TestDialTSDUBound` (`transport/iso`: the TSDU bound at max−1, max and max+1), `TestListenerPDUSizeClamp` (`transport/iso`), `TestTransportPDULimit`, `TestTransportPDULimitSend` (no PDU size larger than the transport carries) |
| L13 | Session isolation | `TestAssociationScopeIsolation`, `TestAssocListResultsAreCopies`, `TestServerConcurrentClients`, `TestStress_Concurrent` (`e2e`) |
| L14 | A failed constructor releases its resources | `TestDialerConnWithErrorClosed` (`transport/iso`); goleak in every `TestMain` |
| L15 | Server shutdown | `TestServer_Shutdown`, `TestServer_Shutdown_StopsListenAndServe`, `TestShutdownWaitsForAssociatingServe`, `TestListenAndServeJoinsConnections`, `TestListener_HandshakeCapacityRefusesAtOnce`, `TestListener_CloseDoesNotWaitForABlockedAuthorizer`, `TestServerShutdown_ConnectionAuthorizerHeld` (`transport/iso`), `TestServer_Shutdown_InFlight` (`e2e`) |
| L16 | Reconnect loop | not applicable: no reconnect loop |

## Callback isolation (C1–C12)

The rows of the callback regression evidence (otfabric/engineering
standards/concurrency.md, CONC-R01 and CONC-R02) and the tests that hold
them, adapted from otfabric/engineering `templates/gotest/callback`. Each
callback, its goroutine and what it may call are in
[RACE_NOTES.md](RACE_NOTES.md#application-callbacks). Tests in the root
package unless a directory is given; they use gates and `testing/synctest`,
not sleeps, and end with the goroutine check of `TestMain` (goleak) after
the held callback was released.

Since v1.18.0 the safe configuration is the default, and no option turns
it off: the report queue, the observation queue and a finite
`ServerOptions.ServeJoinTimeout` (otfabric/engineering ADR-0021). The tests
of `defaults_test.go` and those marked "since v1.18.0" use the default
options; each fails with the defaults of v1.17.0, where these callbacks ran
on the client's reader and `ListenAndServe` waited without a bound (shown
by running them against v1.17.0; see RELEASE.md, v1.18.0).
Since v1.19.0 the reader runs no application code in any configuration,
and `Close`, `Abort` and `Shutdown` wait for application code only within
a bound of the library's own. `shutdown_isolation_test.go`,
`review_q_test.go` and `close_conclude_test.go` hold the tests that fail at
v1.18.0 (see RELEASE.md, v1.19.0); `TestInterceptor_HeldHoldsNoResponse`
and `TestReportInterceptorOnDeliveryGoroutine` show the deprecated
interceptor off the reader, and `TestWatchReports_LastApplErrorBeforeNegativeResponse`
the IEC 61850-8-1 ordering kept without application code.

| Row | Scenario | Tests |
|---|---|---|
| C1 | A callback blocks | `TestBlockedCallbackDoesNotStopOtherAssociations` (server callbacks hold only their association), `TestServer_HeldMetricsHoldsNoAssociation` (held server `Metrics` calls hold no association and no `MaxAssociations` slot; peers beyond the limit are served), `TestServer_HeldHandlerHoldsOnlyItsAssociation` (a held request handler holds its own association only; `Shutdown` returns at `DrainTimeout` and counts it), `TestSend_HeldSendFailsAtSendTimeout`, `TestSend_HeldSendBoundsCloseAndAbort`, `TestSend_HeldAssociationRequestFailsDial` (a `Transport.Send` that ignores its context and `Close` holds a request, `Close`, `Abort` and `Dial` at most `SendTimeout`), `TestDefault_BlockedReportHandlerHoldsNoResponse`, `TestInterceptor_HeldHoldsNoResponse`, `TestReviewQ2_InterceptorHoldsNoUnrelatedResponse`, `TestWatchReports_LastApplErrorBeforeNegativeResponse` (responses go on while the handler and the interceptor are held), `TestReviewMMS7_ReportWaitBoundsTheResponseNotOnlyEachReport` (a response behind a burst waits at most one `WaitTimeout`), `TestClose_RecvHookHeld_ReturnsAtContext`, `TestReportWait_Bounded`, `TestReportWait_RoomWithinTheWait`, `TestClient_ReportQueueOverflow` (`e2e`), `TestReportQueueSlowHandler`, `TestObservationQueue_HeldRawHookHoldsNoResponse` (both directions), `TestObservationQueue_HeldDropObserver`, `TestClient_ObservationQueue` (`e2e`), `TestRawHookSend_HeldHookHoldsOnlyItsRequest`, `TestFileCloseAtEnd_NotUnderTableLock` (no lock across `FileProvider.Close`), `TestListener_BlockedAuthorizerGivesBackItsPlaceAtTheDeadline`, `TestListener_BlockedTLSCallbackGivesBackItsPlaceAtTheDeadline`, `TestListener_BlockedSecurityEventsHoldsNoPlace`, `TestListener_BlockedLogHandlerHoldsNoPlace` (`transport/iso`), `TestAuthorizer_BoundRefusesAndCounts` (an `Authorizer` that ignores its context is abandoned at `AuthorizeTimeout`: the request is refused and answered, the call counted until it returns, the association's next requests refused without a call), `TestServer_IdleAbortWithSendIgnoringCancellation`, `TestServer_ResponseWriteWithSendIgnoringCancellation` (a server `Transport.Send` that ignores its context and `Close` is abandoned at its bound; `Serve` returns and the slot is given back), `TestWrite_SendIgnoringCancellationAbandonedAtBound`, `TestReceive_IdleAbortSendIgnoringCancellation`, `TestReceive_IdleAbortCloseIgnoringCancellation`, `TestSendUnconfirmed_SendIgnoringCancellationAbandoned` (`internal/serverconn`), `TestServer_FailedWriteWithTransportCloseHeld`, `TestServerConnAbort_TransportCloseHeldBoundedAndCounted` (a server `Transport.Close` that does not return holds `Serve` and `ServerConn.Abort` at most 1 s after it started, counted), `TestCloseWithin_HeldCloseAbandonedAtTheWaitsBound`, `TestCloseWithin_EndedContextLeavesTheCountToTheBound` (`internal/serverconn`) |
| C2 | Same-API reentrancy | `TestReadCallbackRegistersHandlers`, `TestSetVariableReadWhileReading` (server), `TestObservationQueue_RawHookCallsClient` (client) |
| C3 | Cross-API reentrancy | `TestReadCallbackRegistersHandlers` (a Read callback registers Identify and Status handlers), `TestObservationQueue_RawHookCallsClient` (a hook reads the counters and makes a request) |
| C4 | `Close` from a callback | `TestReportHandlerEndsAssociation` (`Close` from the report handler completes at once), `TestClose_FromTheCallbackDoesNotWaitForItself` (`Close` from the `RawHook` returns at once, the hook counted as abandoned, the queue still delivered behind it), `TestClose_FromAnotherClientsCallback` (the same from another client's callback), `TestOnCallbackGoroutine`, `TestRunAppNotInlined` (the frame `Close` looks for, with and without inlining), `TestFlushObservations_FromCallback` (`FlushObservations` from an observation callback ends at its context), `TestReportQueueHandlerAborts`, `TestClose_FromClosedObserver`, `TestAbort_FromGoroutineOfInlineHandler` (indirect), `TestRawHookSend_AbortOrCloseFromHook`, `TestObservationQueue_CloseFromRawHook`, `TestShutdown_FromHandlerWithItsContext` (`Shutdown` with the handler's context waits for the other association, not for itself), `TestReviewMMS8_ShutdownFromCallbackWithoutItsContext` (with another context, `Shutdown` returns at `DrainTimeout`), `TestClose_FromADeepCallbackStack` (recognised 2000 frames deep), `TestClose_FromAGoroutineTheCallbackWaitsForIsBoundedAndCounted` (not recognised: bounded by `DrainTimeout` and counted), `TestClose_FromTheCallbackLeavesNoLibraryGoroutine` (no goroutine of the library left behind the callback); `make test-noinline` runs them, `TestOnCallbackGoroutine` and `TestRunAppNotInlined` with `-gcflags=all=-l` in CI |
| C5 | Every reservation occupied | `TestListenAndServe_SilentSourceLeavesRoom` (a source that sends no association request leaves room for others), `TestAuthorizer_AbandonedCallsStayInTheirSourcesShare` and `TestServer_PlaceOfAConnection` (abandoned calls stay in the share of their source), `TestServe_SourceWithStuckTransfersRefusedUnread`, `TestReceivingPerSource`, `TestServerLimitMaxAssociations`, `TestServer_MaxAssociationsPerSource` (a source at its share is refused, others are served), `TestServer_DefaultSourceShareLeavesSlotsForOtherSources` (with the default options one source holds 8; another source is served a day later), `TestServer_SourceShareGroupsIPv6By64`, `TestServer_IdleTimeout` (an idle association is aborted at `IdleTimeout`; requests keep it); `TestListener_HandshakeCapacityRefusesAtOnce`, `TestListener_HandshakePerPeerLimit`, `TestListener_AdmittedCountedApart`, `TestListener_LingeringIsBoundedOverall` (`transport/iso`); `TestObservationQueue_FullDropsCounted`, `TestObservationQueue_ByteBudget`, `TestObservationQueue_ClosedObservationHasItsPlace`, `TestObservationQueue_ReleaseObservedBeforeClosed`, `TestObservationQueue_SendObservedWhenReaderEndsFirst`, `TestObservationQueue_ReleaseWriteDroppedWhileQueueRuns` (a full queue drops, counted, and holds nobody; the Closed observation keeps its place and is the last; a PDU written while the reader ran is observed, so is Close's release); `TestReportQueue_LossAnnounced`, `TestReportQueue_DropOldestCarriesTheAnnouncement`, `TestReportQueue_ByteBudget`, `TestReportQueue_OverflowLoggedOncePerEpisode`, `TestReportStats_Discarded`, `TestClient_ReportQueueOverflow` (`e2e`): a full report queue loses reports, counted while the handler blocks, reported to the drop observer on the observation goroutine, and announced on the next delivered report (`LostBefore`); `TestReportQueueWait`, `TestReportWait_Bounded`; `TestWatchReports_FullDropsNewest` (a full watch loses the report that arrives, counted; the reader never waits); `TestReviewR1_FlushMarkersBoundedByCapacity`, `TestFlushObservations_BoundedBehindHeldCallback`, `TestFlushObservations_WaitersReleased` (`FlushObservations` takes no place; a call whose context ended leaves nothing behind); `TestLane_FullAndGoexit` (`internal/lane`: the server's and the listener's queues drop, counted); `TestServer_HeldEndOfAssociationCallbackHoldsNoSlot` (the records, `SecurityEvents` and `Metrics` of an ended or refused association hold no `MaxAssociations` slot); `TestServerOptions_ShareBelowMaxAssociations`, `TestServer_DefaultShareBelowSmallLimits`, `TestServer_DefaultShareIPv6By64`, `TestServer_ShareCountsAssociationsInAuthentication`, `TestServer_ShareHoldsForAuthenticatedSources`, `TestServer_OneAssociationServer` (with `MaxAssociations` above 1 no source holds every slot, with or without an `Authenticator`, and another source is served), `TestServerOptions_MaxAssociationsLimit` (no value removes `MaxAssociations`), `TestServer_ShareCountsEveryConnection` (every connection is counted against a source); `TestAuthorizer_AbandonedCallHoldsCapacity` (an abandoned `Authorizer` call or `Send` holds one `MaxAssociations` place until it returns) |
| C6 | Repeated timeouts | `TestListener_LingeringIsBoundedOverall` (`transport/iso`: abandoned handshake goroutines keep their peer's share and no handshake place; at most 128 connections handshake or linger, whatever number of peers and deadlines), `TestListenAndServe_TransportCloseHeldBounded`, `TestServe_ReceiveHeldBeforeAssociationBounded`, `TestServer_HeldSendsBounded`, `TestListenAndServe_BurstOfHeldTransportsBounded` (calls of a custom `Transport` that do not return hold a place of `MaxAssociations` once counted, and the connections open, a burst included, stay within `MaxAssociations` and the headroom), `TestListenAndServe_RepeatedAbandonedBounded` (abandoned `Serve` callbacks stay at most `MaxAssociations` however often `ListenAndServe` starts again), `TestRepeatedClose_HeldCallbacks_NoPileUp`, `TestRepeatedDialClose_NoGoroutineLeft`, `TestReportWait_Bounded` (a blocked handler costs the reader one `WaitTimeout`, not one per report), `TestSpec_9506_2_8_2_AbandonedRequestStaysOutstanding`, `TestAbandonedRequest_SilentServerHoldsTheWindowOnlyUntilTheBound`, `TestAbandonedRequest_OutstandingNeverExceedsTheNegotiatedLimit` (abandoned requests hold the request window at most `AbandonedRequestTimeout`, 30 s by default, and never more than the negotiated limit is outstanding), `TestChaos_DropsAndReconnect` (`e2e`: reconnects release every association), `TestReviewR6_GoexitRecoveryDoesNotPileUpWorkers`, `TestListener_LingeringTotalCountsWhatCloseLeaves`, `TestListener_LingeringTotalCountsTheDeadline` (`transport/iso`: `LingeringTotal` counts every lingering goroutine, also after it returned), `TestAuthorizer_BoundRefusesAndCounts` (one `Authorizer` call per association runs abandoned at a time: later requests are refused without a call). The client does not reconnect: an abandoned callback stays accounted in its own `Client` |
| C7 | A late result | `TestAbandonedRequest_LateAnswerNeverCompletesANewerRequest` (a response after the bound completes no request, also with its invoke ID on a fresh association), `TestShutdown_HeldWrite_NoWriteAfterShutdown`, `TestAbort_HeldWrite_NoWriteAfterAbort`, `TestShutdown_HeldRead_NoReadAfterShutdown`, `TestShutdown_CancelsAuthorizerContext`, `TestAuthorizer_LateAllow`, `TestListenAndServe_ServeJoinTimeout` (the late value is not written), `TestAuthorizer_BoundRefusesAndCounts` (the late decision of an abandoned `Authorizer` call is discarded, counted `Late`), `TestAuthorizer_ReturningAtTheBoundStands`, `TestWrite_SendReturningAtTheBoundNotAbandoned`, `TestReceive_IdleAbortEndingAtTheBoundNotAbandoned` (`internal/serverconn`); late handshake decisions in `TestListener_Blocked*` (`transport/iso`), `TestWrite_SendHonouringItsDeadlineNotAbandoned` (`internal/serverconn`: a `Send` that returns when its context ends is not counted) |
| C8 | An observer blocks or fails | `TestDefault_ObservationQueueOn` (the queue with the default options), `TestClose_ObserverHeld_ReturnsAtContext`, `TestObservationQueue_HeldClosedObserver` (`Done` closes, `Close` returns at its context), `TestObservationQueue_HeldDropObserver`, `TestObservationQueue_GoexitAndPanic`, `TestMetricsNotReturningNormally`, `TestRequestEvent_AfterTheWrite`. InformationReports are protocol data: their order and loss semantics are `ReportQueue`'s (`TestReportQueue*`), never the observation queue's; since v1.19.0 the deprecated interceptor runs on the report delivery goroutine (`TestReportInterceptorOnDeliveryGoroutine`), and reports ordered against a response go to a `ReportWatch` (`TestWatchReports_*`) |
| C9 | A store commits and fails | n/a: the library persists nothing. `FileProvider` and `JournalProvider` are data providers that the server reads from; no commit of the library depends on them |
| C10 | Panic or `runtime.Goexit` | `TestClose_GoexitInSendEndsTheClient`, `TestServer_AuthenticatorErrorMethodPanics`, `TestServer_HandlerErrorMethodPanics`, `TestServer_HandlerErrorNotWalkedOutsideTheGuard` (the methods of an error that a callback returned), `TestListenAndServe_TransportPanics`, `TestServe_RemoteAddrStringPanics`, `TestClient_TransportPanics` (a custom `Transport`), `TestGoexit_ServerCallbacks`, `TestGoexit_ClientCallbacks`, `TestServerCallbackNotReturningNormally`, `TestServer_MetricsGoexitOnItsGoroutine`, `TestFileCloseAtEnd_GoexitClosesTheRest`, `TestObservationQueue_GoexitAndPanic`, `TestObservationQueue_PanickingLogHandler`, `TestObservationQueue_SendGoexitGivesUpItsPlace` (a transport `Send` that calls `runtime.Goexit` gives up the place of its observation), `TestObservationQueue_GoexitRecordQueued`, `TestReportDelivery_GoexitRecordDoesNotStopDelivery`, `TestReviewR6_ReportGoexitLoggerDoesNotHoldClose` (the record of a Goexit is queued, the restart calls no handler), `TestServer_SecurityEventsGoexitAndPanicOnTheirGoroutine` (a `SecurityEvents` that panics or calls `runtime.Goexit` loses its event, counted, and the association goes on), `TestSend_ExitAtTheBoundNotAbandoned`, `TestCallbackPanicValue_NotFormatted` (the value of a panic is rendered without calling its methods; `TestGuard_JoinedPanicValueNotCalled` and `TestString_WrappedApplicationErrorNotCalled` for an application error, whose `Error` panics and `Unwrap` blocks, joined by `errors.Join`), `TestListener_TLSCallbackGoexit` (`transport/iso`), `TestAuthorizer_GoexitStillEndsTheAssociation`, `TestWrite_SendGoexitEndsTheCaller` (`internal/serverconn`: an `Authorizer` or `Send` on a goroutine of its own that calls `runtime.Goexit` ends the caller as before), `TestCloseWithin_OnceWithItsResult` (`internal/serverconn`: a transport `Close` that calls `runtime.Goexit` ends only its own goroutine) |
| C11 | Shutdown while a callback is abandoned | `TestListenAndServe_ListenerCloseHeld`, `TestListenAndServe_ShutdownWhileClosesHeld`, `TestNewClient_ReceiveHeld`, `TestNewClient_CloseHeld`, `TestClose_ReleaseReceiveHeld`, `TestServer_ShutdownBoundsAndAccountsTheLanes` (a `Logger`, `SecurityEvents` or `Metrics` call held at `Shutdown`: bounded, counted, nothing runs after), `TestServer_ShutdownDeliversWhatTheLanesHold`, `TestServer_ShutdownCountsAServeHeldOutsideARequest` (a `Serve` held in a `FileProvider`'s `Close` counted), `TestServer_AuthenticatorPastAssociationTimeoutCounted`, `TestClose_FromTheCallbackLeavesNoLibraryGoroutine`, `TestListener_CloseBoundsAndAccountsABlockedLogHandler`, `TestListener_CloseDeliversQueuedRecords` (`transport/iso`), `TestClose_DrainTimeoutBoundsBackgroundContext`, `TestClose_SlowCallbackRunningDeliversTheQueue` (a slow callback running at `Close`: everything behind it delivered), `TestClose_BlockedCallbackAbandonedAtTheBound` (a blocked one: `Close` returns at `DrainTimeout`, discarded and abandoned counted), `TestReviewQ3_CloseBoundedWithoutDeadline`, `TestClose_HandlerRunning_StillBoundsObservations`, `TestReviewR5_EarlyReturnStillEndsObservationLane`, `TestClose_DiscardsQueuedObservationsAtOnce`, `TestClose_DiscardsQueuedReportsAtOnce`, `TestReviewR4_CloseAccountsAndReclaimsQueuedObservations`, `TestAbort_AccountsDiscardedAndAbandoned`, `TestClose_HandlerStartedLateAbandonedAtBound`, `TestClose_ReaderHeldInTransport_ReturnsAtContext`, `TestClose_TransportCloseHeld`, `TestReviewR3_CustomTransportBoundedByClose`, `TestClose_UnansweredConcludeBoundedWithoutDeadline`, `TestClose_ConcludeTimeout`, `TestServer_Shutdown_DrainTimeout` (`e2e`), `TestDefault_ListenAndServeJoinBounded`, `TestClose_ObserverHeld_ReturnsAtContext`, `TestClose_RecvHookHeld_ReturnsAtContext`, `TestClose_LoggerHoldsReader_ReturnsAtContext`, `TestClose_QueuedHandlerHeld_JoinsReader`, `TestClose_NoMetrics_ReaderExitIsLibraryWork`, `TestShutdown_ListenerCloseHeld_ReturnsAtContext`, `TestListenAndServe_ServeJoinTimeout`, `TestListenAndServe_ServeJoinTimeout_ConnectionsEnded`, `TestObservationQueue_HeldRawHookHoldsNoResponse`, `TestServerShutdown_ConnectionAuthorizerHeld`, `TestListener_CloseDoesNotWaitForABlockedAuthorizer`, `TestListenAndServe_ListenerClosedDuringBackoff` (`transport/iso`), `TestAuthorizer_ShutdownEndsTheWait` (`Shutdown` ends the wait for an `Authorizer` call: refused, counted), `TestAbandonedRequestTimeout_HeldTransportCloseBoundedAndCounted`, `TestReaderEnd_HeldTransportCloseDoesNotHoldDone` (the client's end of an association does not wait for a `Transport.Close` that does not return: `Done` and `Err` report the end, the `Close` is bounded by `DrainTimeout` and counted), `TestShutdown_TransportCloseHeldReturnsAtItsBound`, `TestShutdown_BusyAssociationWithTransportCloseHeld` (`Shutdown` returns at its bound while a server `Transport.Close` does not return; the `Close` counted), `TestReaderEnd_HeldTransportCloseLeavesOnlyItsGoroutine` (no goroutine but its own waits for a held client `Close`) |
| C12 | No callback configured | `TestAllocs_RequestPathUnset`; `TestDefault_ObservationQueueOn` (no observation goroutine without a `RawHook`, `Metrics` or `Logger`) |
| OBS-R03 | Security events have capacity of their own (otfabric/engineering standards/observability.md; [OBSERVABILITY.md](OBSERVABILITY.md#security-event-capacity)) | `TestServer_BlockedLoggerAndMetricsDoNotHoldSecurityEvents`, `TestListener_BlockedLoggerDoesNotHoldSecurityEvents` (`transport/iso`), `TestClient_BlockedRawHookDoesNotHoldConnectionClosed`, `TestAbort_BlockedRawHookDeliversConnectionClosed`, `TestClose_BlockedRawHookDeliversConnectionClosed`, `TestClose_ConnectionClosedLastWithSlowPeer` (a blocked ordinary consumer, and more ordinary items than its queue holds, neither delay nor drop a security event beyond the 1 s of the client's order); `TestServer_SecurityEventFloodBoundedAndCounted`, `TestListener_SecurityEventFloodBoundedAndCounted` (`transport/iso`), `TestAbort_DroppedConnectionClosedCounted` (a flood is bounded, its losses counted apart, and shutdown is bounded) |
| log | A `slog.Handler` blocks | `TestCloseAbort_LogHandlerHeldAtTheirRecord`, `TestReviewR2_EndLogDoesNotHoldCloseAbortShutdown` (the records of `Close`, `Abort` and `Shutdown`), `TestServer_DroppedLogRecords` (`e2e`), `TestObservationQueue_HeldLogHandler` (`Enabled` and `Handle`), `TestClose_LoggerHoldsReader_ReturnsAtContext` (default options), `TestObservationQueue_LogLevel`, `TestObservationQueue_LogRecordsKeepClientAttributes`, `TestSendReject_FailureLoggedOnReaderLogger` |

The accept loop of `ListenAndServe` is covered by
`TestListenAndServe_TemporaryErrorsBackOff`,
`TestListenAndServe_ClosedDuringBackoff`,
`TestListenAndServe_ClosedTemporaryIsTerminal` and, with an `iso.Listener`,
`TestListenAndServe_ListenerClosedDuringBackoff` (`transport/iso`).

## Extended tier

`.github/workflows/nightly.yml` runs every Fuzz target for 2 minutes, split
over three jobs (`make fuzz FUZZTIME=2m FUZZ_SHARD=<i>/3`), the chaos suite
under the race detector with a random seed, 5 minutes for each of its six timed
tests (`make chaos CHAOS_DURATION=5m CHAOS_TIMEOUT=45m`), and the unit and e2e
tests on linux/386 (`GOARCH=386 go test ./...`, job `test-386`).

## Coverage policy

`scripts/coverage-gate.sh` fails when the total or any package with statements
is below `COVER_PKG_MIN` (90, `make coverage-pkg-check`). `ci.yml` applies the same floor to the
shared workflow with `coverage-min: "90"`. Do not lower it.

The only exclusion is `examples/`: example programs are not library code.

## Fuzz regression

`scripts/fuzz.sh` finds targets with `go test -list`, so a new target needs no
registration. `make fuzz` uses `FUZZTIME` (default 15s); `make fuzz-short` uses
2 s and is part of `make check`. `FUZZ_SHARD=i/n` runs the i-th of every n
targets in discovery order, as the nightly jobs do.

When a target fails, Go writes the input to `testdata/fuzz/<Target>/` in the
package. Keep that file in the fix: `go test` then replays it on every run
(see `testdata/fuzz/FuzzValueCodec/`). Run one target with:

```bash
go test -run='^$' -fuzz='^FuzzValueCodec$' -fuzztime=30s .
```

The script retries once when the fuzz coordinator times out without a failing
input. A real failure is never retried.

A fuzz target asserts an invariant, not only that the decoder returns. A decoder
target in `internal/pdu` re-encodes what decodes, decodes that encoding, and
checks that encoding the result again gives the same octets
(`internal/pdu/invariant_test.go`). Where the package has no encoder for the
decoded form, the target checks that the decoded value is consistent, for
example that a CHOICE has one alternative set.

## Allocation budgets

`TestDecoderAllocationBudget` (`internal/pdu/alloc_budget_test.go`) decodes,
for each top-level decoder, the input that fits the default PDU size (65,000
octets) and decodes to the most values per octet, and fails when the heap
allocation exceeds a fixed number of octets per input octet. A cost that grows
faster than the input exceeds the budget. `TestUnmarshalReadRequestSelectionBudget`
does the same for the deepest AlternateAccess chain, and
`numeric_bounds_test.go` for `TypeSpec.DefaultValue`.
`TestOversizedRequestAllocation` (`internal/serverconn`) checks that a request
larger than the negotiated PDU size, nested 60 levels deep with indefinite
lengths, is answered for less than a sixteenth of its size.

## Golden data

`internal/pdu/testdata/golden` and `internal/codec/testdata` hold expected
encodings for the tests in those packages.
