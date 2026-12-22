# Defensive Bounds and Resource Limits

This document lists all hard limits enforced by go-mms to protect against malformed or malicious peer input.

## PDU size

| Check | Location | Behavior |
|-------|----------|----------|
| Client receive | `mms.go` (`checkPDUSize`) | Rejects PDUs larger than the client's own localDetailCalling (after association only) |
| Client send | `mms.go` (`doConfirmed`) | Refuses requests larger than the server's localDetailCalled with `ErrInvalidArgument`; nothing is sent |
| Server receive | `serverconn/conn.go` (`Serve`, `rejectOversized`) | Answers a confirmed request larger than the negotiated `MaxPDUSize` with Reject confirmed-requestPDU value-out-of-range (IEC 61850-8-1 clause 8.1.3.4.3.3), any other oversized PDU with Reject pdu-error invalid-pdu; the association stays up. Only the invokeID, the first element inside the outer tag, is read (`pdu.RecoverRequestInvokeID`): the rest of the PDU is not decoded, and the answer allocates a small fixed amount whatever the size of the PDU |
| TSDU over `transport/iso` | `transport/iso/tsdu.go` (`maxTSDULength`), go-cotp `MaxTSDULength` | A received TSDU longer than the larger of 65,539 octets and the MMS PDU size plus 64 is refused by go-cotp before it is held, and the connection ends (`cotp.ErrTSDUTooLarge`); a longer TSDU is not sent. See below |
| PDU size and transport | `server_options.go` (`transportPDULimit`), used in `server.go` (`Serve`), `mms.go` (`associate`) and `client_association.go` | A client proposes, and a server supports, no PDU size larger than its transport carries; a client sends no request larger than its transport carries, whatever the server's localDetailCalled |
| Server send | `server_pdusize.go` | A response that does not fit is truncated where the service allows it (lists with moreFollows) and otherwise answered with ServiceError service/pdu-size (IEC 61850-8-1 Table 17) |
| Server minimum localDetailCalling | `internal/serverconn/association.go` (`minLocalDetailCalling`, 64 octets) | An Initiate-Request proposing less is refused with Initiate-ErrorPDU max-segment-insufficient (ISO 9506-2 §8.2): 64 octets hold every answer of a fixed size (the largest FileOpen-Response is 43 octets, a FileRead-Response with one octet of data 25) |
| Server file answers | `server_file.go` | A FileRead whose negotiated PDU size leaves no room for data is answered with ServiceError service/pdu-size without calling `FileProvider.Read`; a FileOpen whose answer does not fit is answered the same way and its handle is closed |

`Client.Negotiated().MaxPDUSize` is the smaller of the client's localDetailCalling and the server's localDetailCalled; the server negotiates min(own, proposed), or its own value when localDetailCalling is absent (ISO 9506-2 §8.2). Before negotiation (during the initial handshake), no MMS size limit is enforced; the TSDU bound applies.

The TSDU bound of `transport/iso`: a TSDU carries one session SPDU. Every SPDU but DATA carries its user data in parameters, which the LI field bounds to 65,535 octets (ISO 8327-1), so it is at most 65,539 octets: CONNECT with the AARQ, ACCEPT with the AARE, FINISH and DISCONNECT, REFUSE and ABORT. A DATA SPDU carries one MMS PDU, with at most 26 octets of session and presentation framing (64 are allowed). The MMS PDU is at most the size the side proposes or supports, so the bound is the larger of 65,539 and that size plus 64. `iso.Dial`, and `iso.DialTCP` with `iso.WithClientDialOptions`, take the size from `DialOptions.MMS.MaxPDUSize` (65,000 when zero). An `iso.Listener` and a `DialTCP` without those options do not know the size the server or client is configured with and use 65,000, so their bound is 65,539 octets, and the PDU size the transport carries is 65,475: a server or client configured with more negotiates 65,475 over such a transport. libiec61850 sizes its receive buffer the same way (`CONFIG_MMS_MAXIMUM_PDU_SIZE` + 100, 65,100 octets). go-cotp's own default, used before v1.11.0, is 4 MiB.

## Nesting depth

| Limit | Value | Location | Purpose |
|-------|:-----:|----------|---------|
| Data nesting | 64 structure and array levels | `internal/pdu/data.go` | Prevents stack overflow from deeply nested arrays/structures in `DataValue`; levels are counted as for `dataStructureNestingLevel`, an empty innermost structure included, so 65 levels are refused in any form |
| TypeSpec nesting | 32 | `internal/pdu/getvaraccess.go` | Prevents stack overflow from deeply nested type specifications |
| AlternateAccess chain | 64 levels | `internal/pdu/altaccess.go` (`maxAlternateAccessDepth`) | A selection cannot descend deeper than the Data it selects; a deeper chain does not decode, and decoding costs time and memory linear in its length |

These limits apply to recursive decoding of `DataValue`, `TypeSpec` and AlternateAccess trees. The limits are enforced internally; public API signatures are unchanged.

Both sides also enforce the negotiated `dataStructureNestingLevel` (ISO 9506-2 clause 8.2; `Client.Negotiated().NestingLevel`). It counts structure and array levels: a simple value is 0, a structure or array of simple values 1; an AlternateAccess chain counts one level per selection. The server answers a Write whose data nests deeper with Reject confirmed-requestPDU max-recursion-exceeded. The client refuses to send Data or AlternateAccess nested deeper (`ErrInvalidArgument`, nothing is sent), fails a Read, GetVariableAccessAttributes or ReadJournal response whose Data or TypeSpecification nests deeper with `ErrDecodeFailed` and answers it with Reject confirmed-responsePDU max-recursion-exceeded (5), and drops an InformationReport nested deeper with Reject unconfirmedPDU max-recursion-exceeded (3); the association continues. A negotiated level of 0 is not enforced on either side.

## Collection sizes

| Limit | Value | Location | Purpose |
|-------|------:|----------|---------|
| Access results | 65,536 | `internal/pdu/data.go`, `internal/pdu/server_helpers.go` | Caps elements in a single read/write response, and the listOfData of a received Write request |
| Directory entries | 10,000 | `internal/pdu/file.go` | Caps file directory listing entries |
| Journal entries | 10,000 | `internal/pdu/journal.go` | Caps journal read response entries |
| Name list identifiers | 100,000 | `internal/pdu/getnamelist.go` | Caps GetNameList response items |
| Array type description (`numberOfElements`) | Unsigned32 (2^31−1 on 32-bit platforms) | `internal/pdu/getvaraccess.go` | Decoded as unsigned and kept in an `int`; a negative encoding is rejected, and so is a value that does not fit an `int` |
| Alternate access index, low index, number of elements | Unsigned32 (2^31−1 on 32-bit platforms) | `internal/pdu/altaccess.go` | A value that does not fit an `int` is rejected |
| `TypeSpec.DefaultValue` | 1,048,576 values and bit-string octets | `types.go` | A type description can come from a peer, and nested arrays multiply; beyond the budget, or for a negative count, the method returns nil |
| Presentation contexts proposed in one CP | 16 | `internal/presentation` (`maxProposedContexts`) | An MMS association uses two; a CP with more is refused with a Session REFUSE whose CPR carries no result list. A refusal whose result list would not fit a REFUSE is sent without it |
| DeleteNamedVariableList numberMatched, numberDeleted | Unsigned32 (2^31−1 on 32-bit platforms) | `internal/pdu/namedvarlist.go` | A value that does not fit an `int` is rejected |
| Names accumulated by `Client.GetNameListAll` | 1,000,000; `DialOptions.MaxNameListAll` (0 → default, negative sets no limit) | `mms.go` (`maxListAll`) | More names, or a continuation point the server already sent, end it with an error matching `ErrProtocol` |
| Entries accumulated by `Client.FileDirectoryAll` | 1,000,000; `DialOptions.MaxFileDirectoryAll` (0 → default, negative sets no limit) | `client_file.go` (`maxListAll`) | The same, for directory entries |
| Named variable lists that peers define with VMD or domain scope | 4,096 per server | `ServerOptions.MaxPeerNVLs` (0 → default, negative refuses them) | They are shared and outlive the association; a delete frees a slot. Lists the application registers do not count. Beyond the limit DefineNamedVariableList is answered with ServiceError resource capability-unavailable (ISO 9506-2 clause 7.4.1) |
| Association-scope named variable lists a peer defines | 256 per association | `ServerOptions.MaxAssociationNVLs` (0 → default, negative refuses them) | The same answer beyond the limit |
| Members of a peer-defined named variable list | 1,000 | `ServerOptions.MaxNVLMembers` (0 → default, negative refuses every DefineNamedVariableList) | The same answer beyond the limit; a list without members is answered with Reject confirmed-requestPDU invalid-argument |
| Files one association holds open (FRSMs) | 32 | `ServerOptions.MaxOpenFiles` (0 → default, negative refuses every FileOpen) | FileOpen beyond the limit is answered with ServiceError resource capability-unavailable before `FileProvider.Open` is called; FileClose frees a slot |
| File data accumulated by `Client.FileReadAll` and `DownloadFile` | 2^32−1 octets, the largest sizeOfFile (Unsigned32); `DialOptions.MaxFileReadAll` (0 → default, negative sets no limit) | `client_file.go` (`maxFileReadAll`) | More data, or a chunk without data that announces more, ends it with an error matching `ErrProtocol` |
| Associations a server holds at a time | 100 | `ServerOptions.MaxAssociations` (0 → default, negative refuses every association; at most `MaxAssociationsLimit`, 65535, since v1.25.0: a larger value is refused by `ServerOptions.Validate`) | Counted from the AARQ until `Serve` returns. The AARQ beyond the limit is answered with AARE rejected-transient and an Initiate-ErrorPDU resource capability-unavailable before the `Authenticator` runs and logged at Warn level (`mms: limit reached`); `Serve` returns an error matching `ErrLimitReached` and `ErrAssociationFailed`. libiec61850's MMS server accepts 100 connections by default |
| Associations one source holds at a time | 8, and below `MaxAssociations` | `ServerOptions.MaxAssociationsPerSource` (0 or negative → 8, or `MaxAssociations` − 1 when that is smaller; since v1.21.0, 8 by default since v1.22.0, below `MaxAssociations` since v1.25.0) | Counted with `MaxAssociations`, per source of the transport's remote address: an IPv4 address on its own, an IPv6 address by its /64, as `iso.Listener` groups its peers; every connection is counted against a source, and a transport that reports no remote address (no `RemoteAddrTransport`, a nil `RemoteAddr`, or an empty address) counts as one source together with every other such transport (since v1.25.0; implement `RemoteAddrTransport` so that each peer is counted apart); refused the same way, logged with limit `MaxAssociationsPerSource`. When `MaxAssociations` is above 1, a share of `MaxAssociations` or more is refused by `ServerOptions.Validate`, so no source takes every slot; `MaxAssociations` 1 gives the one association to its source. The slot is taken before the `Authenticator` runs, so neither it nor `IdleTimeout` lifts the share. Several sources can still fill `MaxAssociations` together: limit connections per source network at the network edge. `IdleTimeout` (opt-in) ends associations that stay idle |
| Authorizer decision per request | 5 s | `ServerOptions.AuthorizeTimeout` (0 → default; negative or above `MaxAuthorizeTimeout`, 1 minute, refused by `ServerOptions.Validate`; since v1.25.0) | The request is refused (access, object-access-denied; `ErrDecisionTimedOut`), the call is abandoned, counted (`Server.AuthorizerStats`, `Abandoned`, `AbandonedRunning`) and holds one place of `MaxAssociations` until it returns; the association's next requests are refused without a call while it runs |
| InformationReports queued by the client | 1024 reports and max(4 MiB, Length × 4 KiB) of PDU octets; `DialOptions.ReportQueue.Length` (0 or negative → default; since v1.18.0 there is always a queue) | `report_queue.go` (`defaultReportQueueLength`, `queueByteBudget`) | A report that arrives while the queue is full is lost (`ReportDropNewest`, the default, or `ReportDropOldest`), or the reader waits for room and then loses it (`ReportWait`): the waits before one response add up to at most `ReportQueueOptions.WaitTimeout` (1 s by default; per report before v1.19.0). Every loss is counted (`Client.ReportStats`), announced on the next delivered report (`InformationReportIndication.LostBefore`) and reported to a `Metrics` that implements `ReportDropObserver`; the first of an overflow episode is logged at Warn. Sizing below |
| Matching reports a `ReportWatch` holds | 8 | `ReportWatchOptions.Length` (0 or negative → default) | `report_watch.go` (`defaultReportWatchLength`) | The report that arrives at a full watch is lost, counted (`ReportWatch.Dropped`); the reader never waits |
| Server log records queued | 256 | fixed (`lane.Length`) | `internal/lane` | Dropped, counted (`Server.DroppedLogRecords`) |
| Server `SecurityEvents` queued | 256 | fixed (`lane.Length`) | `internal/lane` | Dropped, counted (`Server.DroppedSecurityEvents`) |
| Server `Metrics` events queued | 256 | fixed (`lane.Length`) | `internal/lane` | Dropped, counted (`Server.DroppedMetricsEvents`) |
| Listener log records queued | 256 | fixed (`lane.Length`) | `internal/lane` | Dropped, counted (`ListenerStats.DroppedLogRecords`) |
| Listener security events queued | 256 | fixed (`lane.Length`) | `internal/lane` | Dropped, counted (`ListenerStats.DroppedSecurityEvents`); a queue apart from the log records since v1.27.0 |
| Observations queued by the client | 1024 observations and max(4 MiB, Length × 4 KiB) of RawHook payload copies; `DialOptions.ObservationQueue.Length` (0 or negative → default) | `report_queue.go` (`defaultObservationQueueLength`), `observation.go` | Since v1.18.0 the client has the queue whenever a `RawHook`, `Metrics` or `Logger` is set. An observation that arrives while it is full is dropped and counted (`ObservationStats.Dropped`); the ConnectionClosed observation has a place and, since v1.27.0, a goroutine of its own |
| `ConnectionClosed` observation waiting for those queued before it | 1 s, or half of `DialOptions.DrainTimeout` when that is less | fixed (`closedOrderWait`) | `observation.go` | It is then delivered while the others go on (since v1.27.0; before, it waited without a bound) |
| Client waiting for a custom `Transport`'s `Receive` in `NewClient` and in `Close`'s release | 100 ms after the context or `ReleaseTimeout` ended | fixed (`receiveGraceRaw`) | `mms.go` | The transport is closed; the call is abandoned, in the release counted in `CloseStats` (since v1.27.0) |
| Failed `NewClient` waiting for the `Transport`'s `Close` | 1 s | fixed (`failedCloseTimeout`) | `mms.go` | The error says that the `Close` had not returned (since v1.27.0) |
| Connections `ListenAndServe` keeps open: associating, associated, being refused or closing | `MaxAssociations` and 16 to 128 more (`MaxAssociations` within those), and one more per `ListenAndServe` | `ServerOptions.MaxAssociations` | `server_transport_bound.go` (`openHeadroom`, `waitRoom`) | Counted from `Accept` until the transport's `Close` returned; at the bound nothing is accepted until one ends (since v1.27.0; before, unbounded) |
| Connections of one source waiting for their association request | its share of the associations and 8 more, at most half of the headroom above | `ServerOptions.MaxAssociationsPerSource` | `server_transport_bound.go` (`receivingPerSource`) | A further one is closed without being read (`ErrLimitReached`, since v1.27.0); connections without a remote address are not grouped |
| `Authorizer` and transport `Receive` or `Send` calls that did not return | `Authorizer`: `MaxAssociations`; `Receive` and `Send`: within the open connections above | `ServerOptions.MaxAssociations` | `server_transport_bound.go` (`placesHeld`) | Each holds a place; with every place held by them a further connection is closed with nothing read or sent (`ErrLimitReached`, since v1.27.0) |
| `Close` of an `iso` transport under TLS | about 500 ms | none | `transport/iso/transport.go` (`tlsCloseWait`) | The TCP connection is closed without the close_notify alert (since v1.27.0; before, up to 5 s) |
| Transport `Close` calls that did not return | within the open connections above | `ServerOptions.MaxAssociations` | `server_transport_bound.go` (`waitRoom`) | Each is counted 1 s after it started and holds a place of `MaxAssociations`; with every place held `ListenAndServe` accepts nothing until one returns (since v1.27.0) |
| Transport `Receive` calls that did not return before the AARQ | within the open connections above | `ServerOptions.MaxAssociations` | `server_transport_bound.go` (`abandonReceive`) | Each is counted 1 s after `AssociationTimeout` and holds a place; with every place held a connection is refused before it is read (since v1.27.0) |
| `ListenAndServe` wait for its listener's `Close` and for `Serve` goroutines inside application code | 5 s; `ServerOptions.ServeJoinTimeout` (0 or negative → default) | `server.go` (`defaultServeJoinTimeout`) | Since v1.18.0 no value waits without a bound. A `Serve` goroutine still inside a callback is abandoned, counted (`Server.Abandoned`), and keeps its `MaxAssociations` slot until the callback returns |

### Sizing of the report queue

The queue absorbs a burst of reports while the handler does not run at all; it does not turn a handler that is slower than the server on average into one that keeps up.

- **The burst.** The largest burst a client meets in normal operation is the buffered reports a server sends at once when the client resynchronises a buffered report control block after a reconnect. A go-iec61850 server keeps at most 1000 entries per buffered RCB by default (`NewMemoryReportBuffer`, `defaultRCBBufMax`); libiec61850, the reference peer of the interop suite, 65536 octets per buffered RCB (`CONFIG_REPORTING_DEFAULT_REPORT_BUFFER_SIZE`, `config/stack_config.h:140` at the revision pinned in iec61850-interop `versions.yaml`), which holds fewer than 1000 entries of the smallest report. 1024 reports take one such burst. A general interrogation or an integrity period produces one report per enabled RCB (more when segmented), far less.
- **The octets.** A report PDU of a typical data set is a few hundred octets; 4 MiB holds 1024 reports of 4 KiB. A report as large as the negotiated PDU size (65000 octets by default) takes about 64 places' worth of octets, so a peer that sends the largest reports fills the queue after about 64 of them: the memory a client holds for queued reports stays within 4 MiB of PDU octets (plus their decoded form) whatever the peer sends.
- **Saturation.** Several RCBs resynchronised at once, or a handler slower than the server for long enough, exceed the queue. What happens then is defined: reports are lost as `ReportQueueOptions.Full` says, and every loss is counted and announced ([KNOWN_LIMITATIONS.md](KNOWN_LIMITATIONS.md#behavioral-limitations), "Report loss under saturation"). An application that expects larger bursts sets a larger `Length`, which raises the octet budget with it.

## String lengths

| Limit | Value | Location | Purpose |
|-------|------:|----------|---------|
| File name | 255 bytes | `internal/pdu/file.go` | Decoded (all elements joined with `/`) and sent FileName; IEC 61850-8-1 clause 23.1 |
| Identifier name (received) | 1,024 bytes | `internal/pdu/getnamelist.go` | Caps individual identifier strings from a peer |
| Identifier name (sent, registered, and in a peer's DefineNamedVariableList) | 1..64 characters | `mms.go` (`validateIdentifier`), `server.go` (`handleDefineNVL`) | ISO 9506-2 clause 7.5.2, IEC 61850-8-1 Annex F.3.2; the character set only with `ValidateIdentifier` |

## BER encoding limits

| Limit | Value | Location | Purpose |
|-------|------:|----------|---------|
| Length field (PDU and service layer) | up to 2^31−1, any number of octets | `internal/berutil/element.go` | Non-minimal long forms accepted on receive (X.690 §8.1.3.5 NOTE 2); octet 0xff rejected |
| Length field (inner decoders) | 3 octets (max 16 MB) | `internal/berutil/berutil.go` | Applies after the receive path rewrites lengths to the minimal form |
| Tag field | multi-octet at the PDU and service layer; 1 octet (0–30) inside service bodies | `internal/berutil/element.go`, `berutil.go` | MMS service tags 31 and above (for example 46, 65, 67, 72–77) use the multi-octet form |
| Multi-octet tag number | 2^28−1 (4 subsequent octets) on every platform | `internal/berutil/element.go` (`maxTagNumber`) | A larger number is rejected, never wrapped |
| INTEGER (sizes, counts, IDs) | 4 octets after trimming redundant leading octets | `internal/berutil/berutil.go` | Data INTEGER / Unsigned values take up to 8 octets (9 with the pad) |
| Indefinite length | Accepted on constructed encodings, at most 64 levels | `internal/berutil/element.go` | X.690 §8.1.3.6; rewritten to definite lengths on receive, never sent |
| OID arc value | what an `int` holds (2^31−1 on 32-bit platforms) | `internal/berutil/berutil.go` (`decodeBase128`) | A larger arc is rejected, never wrapped; a subidentifier with a leading 0x80 octet is rejected (X.690 clause 8.19.2) |

## Connection setup and timeouts

| Limit | Default | Configured by | Location | Behavior |
|-------|--------:|---------------|----------|----------|
| TLS + COTP handshake per accepted connection | 10 s | `iso.WithHandshakeTimeout` (0 → default; negative refused since v1.24.0, meant the default in v1.23.0 and disabled it before) | `transport/iso/listen.go` | Peer closed and logged; never blocks `Accept` for others |
| Pending handshakes per `iso.Listener` | 64 | fixed (`maxPendingHandshakes`) | `transport/iso/listen.go` | Connections in their TLS and COTP handshakes; a further connection is closed when it is accepted (`ListenerStats.RefusedCapacity`) |
| Pending handshakes per peer | 8 | fixed (`maxPendingPerPeer`) | `transport/iso/listen.go` | A peer is an IPv4 address or an IPv6 /64 (`ipv6PeerBits`); its lingering goroutines count too. A further connection from that peer is closed when it is accepted (`ListenerStats.RefusedPeer`); connections without a TCP address are not grouped |
| Time a connection holds its handshake place | the handshake deadline | `WithHandshakeTimeout` (10 s; always bounded since v1.23.0) | `transport/iso/listen.go` | At the deadline the connection is closed and its place given back, even while a connection authorizer, a `tls.Config` callback or `WithSecurityEvents` still runs (`ListenerStats.TimedOut`) |
| Handshake goroutines lingering past their deadline or `Close` | 8 per peer (its share), and 128 connections handshaking or lingering together | fixed (`maxPendingPerPeer`, `maxOpen`) | `transport/iso/listen.go` | `ListenerStats.Lingering`; at 128 a further connection is closed when it is accepted (`ListenerStats.RefusedLingering`, since v1.27.0); a lingering goroutine keeps no handshake place (since v1.20.0; before, at most 64 lingered and a further connection at its deadline kept its place) |
| Handshaken connections waiting for `Accept` | 64 | fixed (`maxAdmitted`) | `transport/iso/listen.go` | Counted apart from the handshakes; a further one is closed after its handshake (`ListenerStats.RefusedAdmitted`) |
| Listener `Close` waiting for its log records and `WithSecurityEvents` reports | the handshake timeout | `WithHandshakeTimeout` | `transport/iso/listen.go` | Since v1.23.0: what is still queued then is discarded (`ListenerStats.DroppedLogRecords`, `DroppedSecurityEvents`), a call still running abandoned (`ListenerStats.AbandonedEvents`, `AbandonedEventsRunning`); records and events after `Close` are dropped, counted |
| Temporary accept error backoff | 5 ms → 1 s | fixed | `transport/iso/listen.go` | Doubles per consecutive error, resets on success |
| Association (AARQ → Authenticate → AARE) | 30 s | `ServerOptions.AssociationTimeout` (0 → default; negative refused since v1.24.0, meant the default in v1.23.0 and disabled it before) | `server.go` | Transport closed; `Serve` returns `ErrAssociationFailed`. An `Authenticator` still running then is counted in `Server.Abandoned` and `Server.AbandonedRunning` (since v1.23.0); its late accept is refused |
| Established association without a PDU from its peer | none | `ServerOptions.IdleTimeout` (0 or negative → no limit, the default; since v1.21.0) | `internal/serverconn/conn.go` | Association aborted (ABRT within 1 s, transport closed); `Serve` returns an error matching `context.DeadlineExceeded` and `ErrClosed`, logged at Info (`mms: association idle`). Only the wait for the peer's next PDU counts. Without it an idle association keeps its `MaxAssociations` slot until the peer ends it |
| Server wait for A-RELEASE after Conclude | 2 s | `ServerOptions.ReleaseTimeout` (0 → default, negative does not wait) | `internal/serverconn/release.go` | Association ends normally |
| Server write (response, Reject, ServiceError, refusal, abort, release response; unsolicited sends together with the deadline of their context) | 10 s | `ServerOptions.WriteTimeout` (0 → default; negative refused since v1.24.0, meant the default in v1.23.0 and disabled it before) | `internal/serverconn/conn.go` | Transport closed; `Serve` returns an error matching `context.DeadlineExceeded`. A peer that stops reading holds its association at most this long |
| Client Conclude in `Close` | 5 s | `DialOptions.ConcludeTimeout` (0 or negative → default; since v1.19.0) | `mms.go` (`defaultConcludeTimeout`) | Transport closed; `Close` returns an error matching `context.DeadlineExceeded` |
| Client A-RELEASE in `Close` | 2 s | `DialOptions.ReleaseTimeout` (0 → default, negative skips the release) | `client_association.go` | Transport closed; `Close` returns nil |
| Client drain in `Close` and `Abort` (reader, report and observation delivery, `Transport.Close`) | 5 s | `DialOptions.DrainTimeout` (0 or negative → default; since v1.19.0), and the context | `mms.go` (`defaultDrainTimeout`) | What is queued then is discarded, application code still running abandoned; both counted in `Client.CloseStats`. Since v1.21.0 `Close` waits for a callback that is running within this bound (unless called from it); `Abort` does not wait for one that was running when it was called |
| `Server.Shutdown`'s waits (requests in progress, listener `Close`, `Serve`, the queues of `Logger`, `SecurityEvents` and `Metrics`) | 5 s | `ServerOptions.DrainTimeout` (0 or negative → default; since v1.19.0), and the context | `server.go` | Associations aborted; each `Serve` still running, in a request or other application code, and each lane call still running counted in `Server.Abandoned` and `Server.AbandonedRunning` (since v1.23.0: before, only a request); what the lanes still hold is discarded, counted in their `Dropped…` counters; `Shutdown` returns `context.DeadlineExceeded` |
| Confirmed request | none | `DialOptions.RequestTimeout` or the request context | `mms.go` | `ErrInvokeTimeout` + `context.DeadlineExceeded` |
| ABRT send and transport `Close` in `Server.Shutdown` | 1 s per association, ending with `Shutdown`'s bound (since v1.26.0; before, 1 s after the bound for the ABRT, none for the `Close`) | fixed | `server.go` | Transport closed regardless; a `Close` that has not returned counted in `Server.Abandoned` and `AbandonedRunning` |
| Server transport `Close` (`ServerConn.Abort`, idle abort, failed write) | 1 s after it started (since v1.26.0; before, none outside the idle abort) | fixed | `internal/serverconn/conn.go` | Abandoned, counted in `Server.Abandoned` and `AbandonedRunning` until it returns |
| File handle cleanup on disconnect | 10 s | fixed | `server_file.go` | `FileProvider.Close` context |
| Client dial / association | none | `ctx` of `iso.Dial` / `NewClient`; retries via `iso.WithRetry` | `transport/iso/dial.go` | — |

## Invoke tracker / outstanding requests

| Limit | Configured by | Enforced? |
|-------|---------------|-----------|
| Client outstanding requests | Proposed via `DialOptions.MMS.MaxOutstandingCalling` (default 5); negotiated value in `Client.Negotiated().MaxOutCalling` | **Enforced**: at most that many confirmed requests are outstanding. A further request waits for a slot, first come first served, until its context ends (`ErrInvokeTimeout` / `context.Canceled`, nothing sent); with `MMSOptions.FailFastOutstanding` it fails at once with `ErrMaxOutstanding`. A request whose caller gave up after it was sent keeps its slot, and its invoke ID, until the server answers it: the server still counts it. When it is still unanswered `MMSOptions.AbandonedRequestTimeout` (30 s by default since v1.24.0; before, no bound by default) after the caller gave up, the association ends and the waiting requests fail with `ErrClosed`; none is sent past the limit. `Client.AbandonedRequestStats` counts them. |
| Server outstanding requests | Negotiated per association from `ServerMMSOptions.MaxOutstandingCalling` (requests the client may issue, default 5) | The server serves confirmed requests **serially** per connection, so at most one indication is outstanding and the negotiated value (at least 1) cannot be exceeded; requests a client pipelines beyond it wait in the transport and are answered in order. `MaxOutstandingCalled` bounds requests the server issues; it issues none. |

Canonical concurrency wording: package `doc.go` (Concurrency) and [KNOWN_LIMITATIONS.md](KNOWN_LIMITATIONS.md).

## Wire value ranges

| Limit | Enforced where |
|-------|----------------|
| Session SPDU parameters (CONNECT/ACCEPT user data) at most 65535 bytes, the ISO 8327-1 extended length form; longer is an encode error | `internal/session` `encodeSPDU` |
| Invoke IDs are Unsigned32, 0..2^31−1 in MMS (ISO 9506-2 clause 7.5.2); negative or larger values are rejected (server: Reject invalid-invokeID); the client counter wraps after 2^31−1 | `internal/codec` `unmarshalConfirmedEnvelope`, `internal/pdu` `ExtractInvokeIDFor`, `internal/invoke` |
| InitializeJournal entriesDeleted is capped at 2^31−1 | `server_journal.go` |
| `UtcTime` seconds 0..2^32-1 (1970-01-01..2106-02-07); outside is an encode error; the zero `time.Time` is written as the epoch (unset) | `internal/pdu` `encodeUTCTime` |
| Alternate-access indices, file sizes: Unsigned32; FRSM IDs: Integer32 | `internal/pdu` |
| An alternate-access index range applied by the server lies within the array: start and count are checked without overflow | `server_altaccess.go` (`patchRange`) |
| REAL (Data [8]) is M × 2^F × B^E (X.690 §8.5), scaled in one step: a zero mantissa is zero for every exponent, and a product within the float64 range is that product | `internal/pdu/data.go` |

## Limits not enforced (by design)

| Area | Reason |
|------|--------|
| File data chunk size | Bounded by PDU size limit; no separate cap needed |
| File size metadata | `Unsigned32` (max 4 GB) from BER; `FileRead` reads it in chunks, and `FileReadAll` keeps at most that much (above) |
| OID arc count | Bounded by content length which is bounded by BER length limit |
| Structure/array element count per level | Bounded by access results limit and PDU size |
