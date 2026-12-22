# go-mms Public API Reference

Public API of package `github.com/otfabric/go-mms` (package name: `mms`).

See [pkg.go.dev](https://pkg.go.dev/github.com/otfabric/go-mms) for the full generated reference.
Compatibility policy: [COMPATIBILITY.md](COMPATIBILITY.md).
Error taxonomy: [ERRORS.md](ERRORS.md).

---

## Table of contents

- [Client](#client)
- [Server](#server)
- [Decision points and security events](#decision-points-and-security-events)
- [Values and types](#values-and-types)
- [Error types](#error-types)
- [Metrics](#metrics)
- [Retry](#retry)
- [Passive decoding](#passive-decoding)
- [Transport interfaces](#transport-interfaces)
- [transport/iso](#transportiso)
- [Identity, auth, and options](#identity-auth-and-options)
- [Deprecated symbols](#deprecated-symbols)

---

## Client

```go
func NewClient(ctx context.Context, conn Transport, opts DialOptions) (*Client, error)
```

Creates an MMS client over an already-open transport connection. The transport is
owned by the client after this call. Performs the ISO/ACSE/MMS Initiate exchange.

### Association

```go
func (c *Client) Close(ctx context.Context) error
func (c *Client) Abort(ctx context.Context) error
func (c *Client) Done() <-chan struct{}
func (c *Client) Err() error
func (c *Client) CloseStats() CloseStats // since v1.19.0

type CloseStats struct { // since v1.19.0
    DiscardedObservations uint64 // observations Close or Abort discarded
    DiscardedReports      uint64 // reports not delivered because Close or Abort had started
    Abandoned             uint64 // goroutines Close or Abort stopped waiting for
    Running               int    // of those, the ones that still run now
}
```

`Close` performs a graceful MMS Conclude exchange, bounded by `ctx` and
`DialOptions.ConcludeTimeout` (5 s by default, since v1.19.0), followed by the
A-RELEASE (FINISH + RLRQ, DISCONNECT + RLRE; bounded by `ctx` and
`DialOptions.ReleaseTimeout`). A Conclude-Error makes it abort and return the
`*ServiceError`. `Abort` tears down the connection immediately without waiting for a
response; the abort (Session ABORT, ARU-PPDU, ACSE ABRT) is bounded by `ctx`. Both
methods are idempotent. Both then drain the client's goroutines within `ctx` and
`DialOptions.DrainTimeout` (5 s by default, since v1.19.0): what is queued is
delivered, and past the bound discarded at once; application code still running is
abandoned. `Close` waits for a callback that is running within that bound (since
v1.21.0), unless it is called from that callback: it then returns, counts the
callback as abandoned, and the queue drains behind it on its own delivery
goroutine within the same bound, which a timer enforces. Abort discards the optional
observations at once and does not wait for a callback that was running when it was
called. `CloseStats` accounts
what they discarded and abandoned; it can be read at any time.

`Done` is closed when the association has ended (local `Close`/`Abort`, peer
conclude/release/abort, connection lost or undecodable). `Err` returns nil while the
association is up and afterwards why it ended (matches `ErrClosed`). See
[TIMEOUT_AND_CLOSE.md](TIMEOUT_AND_CLOSE.md).

### Identity and status

```go
func (c *Client) Identify(ctx context.Context) (*ServerIdentity, error)
func (c *Client) Status(ctx context.Context) (*ServerStatus, error)
func (c *Client) StatusWithOptions(ctx context.Context, req ClientStatusRequest) (*ServerStatus, error)
func (c *Client) Negotiated() NegotiatedParameters
```

`NegotiatedParameters` carries `MaxPDUSize` (the smaller of the client's
localDetailCalling and the server's localDetailCalled), `MaxOutCalling`,
`MaxOutCalled`, `NestingLevel`, `ServerVersion`, and the server's
`ServicesSupportedCalled` and negotiated `ParameterCBB` bit strings. A request
larger than the server's localDetailCalled fails with `ErrInvalidArgument`
before it is sent.

The client keeps at most `MaxOutCalling` confirmed requests outstanding; a
further request waits for a slot (bounded by its context) or, with
`MMSOptions.FailFastOutstanding`, fails with `ErrMaxOutstanding`.
`NestingLevel` bounds Data and AlternateAccess the client sends
(`ErrInvalidArgument`) and Data and TypeSpecifications it receives
(`ErrDecodeFailed`, the response is rejected with max-recursion-exceeded).

### Read and write

```go
func (c *Client) Read(ctx context.Context, req ReadRequest) (*ReadResult, error)
func (c *Client) ReadObject(ctx context.Context, name ObjectName) (*ReadResult, error)
func (c *Client) ReadMultiple(ctx context.Context, variables []ObjectName) ([]AccessResult, error)
func (c *Client) ReadVariables(ctx context.Context, variables []VariableSpec) ([]AccessResult, error)
func (c *Client) ReadComponent(ctx context.Context, name ObjectName, component string) (*ReadResult, error)
func (c *Client) ReadByIndex(ctx context.Context, name ObjectName, index int) (*ReadResult, error)
func (c *Client) ReadArrayRange(ctx context.Context, name ObjectName, start, count int) (*ReadResult, error)

func (c *Client) Write(ctx context.Context, req WriteRequest) (*WriteResult, error)
func (c *Client) WriteObject(ctx context.Context, name ObjectName, value *Value) (*WriteResult, error)
func (c *Client) WriteVariables(ctx context.Context, variables []VariableSpec, values []*Value) ([]WriteAccessResult, error)
func (c *Client) WriteComponent(ctx context.Context, name ObjectName, component string, value *Value) error
func (c *Client) WriteArrayElement(ctx context.Context, name ObjectName, index int, value *Value) error
```

`ReadArrayElement` is a deprecated alias for `ReadByIndex`. Use `ReadByIndex` instead.

`ReadObject` supports VMD- and association-scoped `ObjectName` values.
`Read` is the simplified domain/item form; prefer `ReadObject` when full `ObjectName`
flexibility is needed.

### Named variable lists (NVL)

```go
func (c *Client) DefineNamedVariableList(ctx context.Context, req DefineNamedVariableListRequest) error
func (c *Client) GetNamedVariableListAttributes(ctx context.Context, listName ObjectName) (*NamedVariableListAttributes, error)
func (c *Client) DeleteNamedVariableList(ctx context.Context, listNames []ObjectName) (*DeleteNamedVariableListResult, error)
func (c *Client) DeleteAllDomainNVLs(ctx context.Context, domain string) (*DeleteNamedVariableListResult, error)
func (c *Client) DeleteAllVMDNVLs(ctx context.Context) (*DeleteNamedVariableListResult, error)
func (c *Client) ReadNamedVariableList(ctx context.Context, listName ObjectName, opts ...ReadNamedVariableListOptions) ([]AccessResult, error)
func (c *Client) WriteNamedVariableList(ctx context.Context, listName ObjectName, values []*Value) ([]WriteAccessResult, error)
```

### Model discovery

```go
func (c *Client) GetNameList(ctx context.Context, req NameListRequest) (*NameListResult, error)
func (c *Client) GetNameListAll(ctx context.Context, req NameListRequest) ([]string, error)
func (c *Client) GetVariableAccessAttributes(ctx context.Context, name ObjectName) (*VariableAccessAttributes, error)
```

`GetNameListAll` paginates automatically, collecting all results, at most 1,000,000
names (`DialOptions.MaxNameListAll`); a continuation point the server already sent ends it with an error matching
`ErrProtocol`. `GetNameList` exposes the low-level continuation cursor.

### Information reports

```go
func (c *Client) OnInformationReport(handler InformationReportHandler)
```

Registers a callback invoked for every `UnconfirmedPDU`/`InformationReport` received.
The reader queues each report in the report queue (`DialOptions.ReportQueue`; since
v1.18.0 always) and one delivery goroutine calls the callback, in the order the reports
arrived, so a callback that takes its time or blocks does not hold up responses; it may
call any method of the `Client`, confirmed services, `Close` and `Abort` included. Before
v1.18.0 the default delivered each report on the reader.

The queue holds 1024 reports by default. `ReportQueueOptions.Full` decides what a full
queue does: `ReportDropNewest` (the default) or `ReportDropOldest` lose a report;
`ReportWait` makes the reader wait for room and then lose the report that arrived; the
waits before one response add up to at most `WaitTimeout` (1 s by default; since v1.19.0,
before which the bound applied to each report). A loss is never silent: the next delivered report
carries the number of reports lost right before it (`InformationReportIndication.LostBefore`),
`Client.ReportStats` counts it, a `Metrics` that implements `ReportDropObserver` is told on
the observation goroutine, and the first loss of an episode is logged at Warn. This is a
local delivery overflow, not a server's report-buffer overflow (IEC 61850 BufOvfl); see
[KNOWN_LIMITATIONS.md](KNOWN_LIMITATIONS.md#behavioral-limitations) for recovery and
[LIMITS.md](LIMITS.md#sizing-of-the-report-queue) for the sizing. A callback that does not
return normally is logged at Error level with its stack, and the next report is delivered
as usual.

```go
func (c *Client) ReportStats() ReportStats // since v1.18.0

type ReportStats struct {
    Delivered uint64 // reports handed to the handler
    Lost      uint64 // reports a full queue lost (local delivery overflow)
    Discarded uint64 // reports still queued when Close or Abort started
    Queued    int    // reports in the queue now
}
```

```go
func (c *Client) WatchReports(opts ReportWatchOptions) (*ReportWatch, error) // since v1.19.0

type ReportWatchOptions struct {
    Variables []ObjectName // a report that names one of them goes to the watch
    Length    int          // reports held until received; ≤ 0 → 8
}

func (w *ReportWatch) Reports() <-chan *InformationReportIndication
func (w *ReportWatch) Dropped() uint64
func (w *ReportWatch) Close()
```

A watch receives, as data, the InformationReports whose variable list names one of
`Variables` (a report sent with a named variable list is not matched). The reader matches
each report before it reads the next PDU and runs no application code: a matched report
goes to every matching watch and not to the handler, and the reader never waits for a
watch (a full watch loses the report that arrives, counted in `Dropped`). So a report the
server sends before the response to a request is in a watch opened before the request by
the time the request returns. This is the order IEC 61850-8-1:2011 gives a negative
control response: the InformationReport of the VMD variable `LastApplError` (20.11), then
the Write response that indicates failure (20.6.5 SelectWithValue, 20.7.5 Cancel, 20.8.5
Operate, 20.10.2.4 TimeActivatedOperate). Open a watch on `LastApplError` before the
Write and receive from it without waiting after the Write returned. A report read later,
such as a CommandTermination (20.9.2), arrives in the watch later: receive it with a
context. Watches are closed when the association ends; `WatchReports` then fails with
`ErrClosed`, and with `ErrInvalidArgument` for no or invalid names.

```go
func (c *Client) SetInformationReportInterceptor(interceptor InformationReportInterceptor) // deprecated since v1.19.0
type InformationReportInterceptor func(report *InformationReportIndication) (consumed bool)
```

Deprecated: since v1.19.0 the interceptor runs on the report delivery goroutine, right
before the handler, like any other application code; a report it consumes (returns
`true`) is not passed to the handler. It no longer orders a report against the response
that follows it: use `WatchReports` for that, and `OnInformationReport` for the rest.
One that does not return normally is logged and the report goes on to the handler. `nil`
removes it.

### File services

```go
func (c *Client) FileOpen(ctx context.Context, fileName string, opts ...FileOpenOptions) (*FileOpenResult, error)
func (c *Client) FileRead(ctx context.Context, frsmID int32) (*FileReadResult, error)
func (c *Client) FileReadAll(ctx context.Context, frsmID int32) ([]byte, error)
func (c *Client) FileClose(ctx context.Context, frsmID int32) error
func (c *Client) FileDirectory(ctx context.Context, req FileDirectoryRequest) (*FileDirectoryResult, error)
func (c *Client) FileDirectoryAll(ctx context.Context, fileSpec string) ([]FileDirectoryEntry, error)
func (c *Client) FileDelete(ctx context.Context, fileName string) error
func (c *Client) FileRename(ctx context.Context, currentName, newName string) error
func (c *Client) ObtainFile(ctx context.Context, sourceFile, destinationFile string) error
func (c *Client) DownloadFile(ctx context.Context, fileName string) ([]byte, *FileOpenResult, error)
```

`FileOpen` takes an optional [FileOpenOptions]; the zero value starts at
position 0. `FileDirectory` pages with `FileDirectoryRequest.ContinueAfter`;
`FileDirectoryAll` walks the pages. `DownloadFile` is Open → ReadAll → Close
and returns the bytes plus the FileOpen metadata. The helpers that accumulate stop
with an error matching `ErrProtocol` when the server sends more than they keep
(`FileReadAll` and `DownloadFile`: 2^32−1 octets, the largest file size MMS
describes, or `DialOptions.MaxFileReadAll`; `FileDirectoryAll`: 1,000,000 entries,
or `DialOptions.MaxFileDirectoryAll`), a chunk without data that
announces more, or a continuation point it already sent ([LIMITS.md](LIMITS.md)).

`ObtainFile` requests the server to copy `sourceFile` to `destinationFile` using its
own `FileProvider`. The MMS segmented role-reversal protocol (server calling back to
the client's file services) is not implemented; see [KNOWN_LIMITATIONS.md](KNOWN_LIMITATIONS.md).

#### Directory listings differ between servers

MMS treats a file name as an opaque string and has no directory entry
type, so servers organise listings in their own way. go-mms returns names
exactly as received. Conventions seen on devices:

- **Flattened.** One listing of the whole store, every file by its full path
  with `/` separators (`COMTRADE/REC02.CFG`). libiec61850 servers do this.
- **Per level.** Only the requested level. A subdirectory appears as an
  entry of size 0 whose name ends in `\` (`COMTRADE\`); list it with another
  `FileDirectory` call using that name.

Code that walks a store should therefore treat a zero-size entry ending in
`/` or `\` as a directory to list, and pass names back to the server
unchanged rather than normalising separators.

`lastModified` is optional in MMS and some devices omit it, for some or all
entries. `FileDirectoryEntry.LastModified` and `FileOpenResult.LastModified`
are then the zero time. On the server side, a provider that leaves
`FileEntry.LastModified` or `FileAttributes.LastModified` zero has the field
omitted from the response.

### Journal services

```go
func (c *Client) ReadJournalTimeRange(ctx context.Context, domain, journal string, start, stop time.Time) (*JournalResult, error)
func (c *Client) ReadJournalStartAfter(ctx context.Context, domain, journal string, afterTime time.Time, afterID []byte) (*JournalResult, error)
```

When `JournalResult.MoreFollows` is true, call `ReadJournalStartAfter` with the
last entry's `OccurrenceTime` and `EntryID` to retrieve the next page.

---

## Server

```go
func NewServer(opts ServerOptions) *Server
```

Creates an MMS server. Call `ListenAndServe` to accept connections, or `Serve` to
handle a single already-accepted transport connection.

```go
func (s *Server) ListenAndServe(ctx context.Context, ln TransportListener) error
func (s *Server) Serve(ctx context.Context, conn Transport) error
func (s *Server) Shutdown(ctx context.Context) error
func (s *Server) Abandoned() uint64
func (s *Server) AbandonedRunning() int     // since v1.23.0
func (s *Server) DroppedLogRecords() uint64 // since v1.19.0

// Model registration.
func (s *Server) RegisterDomain(name string) error
func (s *Server) RegisterVariable(v Variable) error
func (s *Server) SetVariableRead(domain, itemID string, fn func(context.Context) (*Value, error)) error
func (s *Server) RegisterNamedVariableList(nvl NamedVariableList) error

// Identify / Status handlers.
func (s *Server) HandleIdentify(h func(context.Context, IdentifyRequest) (*ServerIdentity, error))
func (s *Server) HandleStatus(h func(context.Context, StatusRequest) (*ServerStatus, error))

// Connections and reports.
func (s *Server) Connections() []*ServerConn
func (s *Server) Broadcast(ctx context.Context, req *InformationReportRequest) error
```

Per-variable write handling is set via `Variable.Write` at registration time. A
`Variable.Read`/`Write` callback that returns a `*DataAccessError` with a valid code
has that code sent; other errors are sent as temporarily-unavailable. An Identify or
Status handler that returns a `*ServiceError` has its class and code sent.

`Shutdown` closes the listeners of running `ListenAndServe` calls, ends every
connection that is not associated yet, lets each association finish its in-flight
request, then aborts it (ACSE ABRT), and returns when every `Serve` has returned;
when `ctx` ends first, remaining associations are aborted at once and `ctx.Err()` is
returned. Afterwards `Serve` and `ListenAndServe` return `ErrServerClosed`.
`ListenAndServe` returns only after the `Serve` goroutines it started have returned.
`Serve` closes its transport when `ctx` is cancelled, when the association is not
established within `ServerOptions.AssociationTimeout`, or when `Shutdown` ends or
aborts it.

Handlers, callbacks and providers run without a lock of the `Server` held: they may
call `HandleIdentify`, `HandleStatus` and `SetVariableRead`, also while other
associations are served.

A handler, `Variable` callback, `FileProvider` or `JournalProvider` method that does not
return normally while a request is served is logged at Error level with its stack, and
the request is answered with ServiceError vmd-state vmd-operational-problem (ISO 9506-2
clause 7.4.1); the `Metrics` request event's error matches `ErrCallbackFailed`, and the
association goes on. An `Authenticator` that does not return normally refuses the
association as an error does; a `Metrics` method, `SecurityEvents`, or a
`FileProvider.Close` when the association ends, is logged and the server goes on. A
callback on Serve's goroutine that calls `runtime.Goexit` ends its association: the
transport is closed, the request in flight and the close are reported with an error
matching `ErrCallbackExited`, and that `Serve` call does not return, since its
goroutine has ended.

### Server file and journal providers

```go
type FileProvider interface {
    List(ctx context.Context, req FileListRequest) (*FileListResult, error)
    Open(ctx context.Context, path string) (FileHandle, FileAttributes, error)
    Read(ctx context.Context, handle FileHandle, maxBytes int) (data []byte, moreFollows bool, err error)
    Close(ctx context.Context, handle FileHandle) error
    Delete(ctx context.Context, path string) error
    Rename(ctx context.Context, currentName, newName string) error
    ObtainFile(ctx context.Context, sourceFile, destinationFile string) error
}

type JournalProvider interface {
    ListJournals(ctx context.Context, domain string) ([]string, error)
    ReadTimeRange(ctx context.Context, domain, journal string,
        start, stop time.Time, maxEntries int) (*JournalResult, error)
    ReadStartAfter(ctx context.Context, domain, journal string,
        afterID []byte, afterTime time.Time, maxEntries int) (*JournalResult, error)
}

// Optional: receives every ReadJournal option (IEC 61850-8-1 Table 124).
type JournalQueryProvider interface {
    JournalProvider
    ReadJournal(ctx context.Context, q JournalQuery) (*JournalResult, error)
}

// Optional: serves InitializeJournal (ISO 9506-2 clause 23.4); limit nil
// deletes every entry.
type JournalInitializer interface {
    InitializeJournal(ctx context.Context, domain, journal string, limit *JournalLimit) (deleted uint32, err error)
}
```

### Server connection context

```go
func ServerConnFromContext(ctx context.Context) *ServerConn
```

Retrieves the active `*ServerConn` from a handler context. Returns nil when called
outside a server handler.

```go
func InvokeIDFromContext(ctx context.Context) (InvokeID, bool) // since v1.13.0
```

The invoke ID of the confirmed request a handler, callback or `Authorizer` serves;
false outside a request. The ID is chosen by the peer.

### ServerConn

```go
func (sc *ServerConn) SendInformationReport(ctx context.Context, req *InformationReportRequest) error
func (sc *ServerConn) SendUnsolicitedStatus(ctx context.Context, status ServerStatus) error
func (sc *ServerConn) RegisterVariable(v Variable) error // association-scope variable
func (sc *ServerConn) Abort(ctx context.Context) error
func (sc *ServerConn) AuthToken() any
func (sc *ServerConn) ID() uint64                // since v1.13.0
func (sc *ServerConn) AuthContext() *AuthContext // since v1.13.0
```

`ID` identifies the `Serve` call: from 1, unique in the process, never reused. It is
`AssociationID` of the events of that association. `AuthContext` is a copy of what
the `Authenticator` saw, without the password (an empty `AuthContext` before the AARQ was decoded).

## Decision points and security events

Where they run, what they hold, and the identity kind of each field:
[SECURITY.md](SECURITY.md#decision-points). The facts: [OBSERVABILITY.md](OBSERVABILITY.md#security-events).

```go
// Since v1.13.0.
type Authorizer func(ctx context.Context, req AuthorizationRequest) error

type AuthorizationRequest struct {
    Conn        *ServerConn
    Service     Service
    InvokeID    InvokeID
    Variables   []ObjectName // Read, Write, GetVariableAccessAttributes, DefineNVL members
    ListName    *ObjectName  // Read/Write of a list, DefineNVL, GetNVLAttributes
    Lists       []ObjectName // DeleteNamedVariableList, specific
    ObjectClass ObjectClass  // GetNameList
    Scope       ObjectScope  // GetNameList, DeleteNamedVariableList by scope
    Domain      DomainID     // GetNameList, DeleteNamedVariableList, GetDomainAttributes
    Files       []string     // file services; the FRSM's file for FileRead/FileClose
    FRSM        int32        // FileRead, FileClose
    Journal     *ObjectName  // ReadJournal, InitializeJournal
}

type SecurityEventKind int // SecurityAssociationAccepted, SecurityAssociationRefused,
                           // SecurityAssociationClosed, SecurityAuthentication,
                           // SecurityDecision, SecurityRejected, SecurityCallbackExited
type SecurityEvent struct {
    Kind          SecurityEventKind
    AssociationID uint64 // ServerConn.ID
    RemoteAddr    string
    Service       Service  // SecurityDecision, SecurityRejected, SecurityCallbackExited
    InvokeID      InvokeID
    HasInvokeID   bool
    Err           error
}
```

`ServerOptions.Authorize` is asked once per confirmed request, after the server's own
checks and limits and before anything of the request is carried out: a `Variable`
callback, a provider, the Identify and Status handlers, and the server's own reads and
changes of the object model. Nil allows; any error refuses with ServiceError access
object-access-denied; a `*ServiceError` selects its class and code; for Read and Write a
`*DataAccessError` with a valid code fails every variable with it; a panic answers
vmd-state vmd-operational-problem. A nil returned after `Shutdown` started, after
`ServerConn.Abort` or after Serve's context ended refuses (`ErrDecisionEnded`). Since
v1.25.0 it runs on a goroutine of its own and the association waits for it at most
`ServerOptions.AuthorizeTimeout` (zero → `DefaultAuthorizeTimeout`, 5 s; negative or
above `MaxAuthorizeTimeout`, 1 minute, refused by `ServerOptions.Validate`). A call that
has not returned then is abandoned: the request is refused with a reason matching
`ErrDecisionTimedOut`, the call keeps the association's place of `MaxAssociations` and of
its source's share until it returns, also after the association ended (since v1.28.0),
and the association's next requests are refused without a call while it runs.
`Server.AuthorizerStats` counts them; before, it ran on the association's Serve
goroutine without a bound.

```go
const DefaultAuthorizeTimeout = 5 * time.Second // since v1.25.0
const MaxAuthorizeTimeout = time.Minute         // since v1.25.0
var ErrDecisionTimedOut error                   // since v1.25.0

type AuthorizerStats struct { // since v1.25.0
    Abandoned uint64 // calls not returned within their bound; also in Server.Abandoned
    Running   int    // of those, not returned yet; each keeps its association's place
    Late      uint64 // abandoned calls that returned since; their decision discarded
    NotCalled uint64 // requests refused without a call while an abandoned one ran
}

func (s *Server) AuthorizerStats() AuthorizerStats // since v1.25.0
```

`ServerOptions.SecurityEvents` receives the facts on a goroutine of the server's own,
in order (since v1.20.0; before, synchronously on the association's goroutine); at most
256 wait, and `Server.DroppedSecurityEvents()` counts those dropped. The server's `Metrics` is called
on a goroutine of its own in the same way (`Server.DroppedMetricsEvents()`).

---

## Values and types

### Value constructors

```go
func NewBoolean(v bool) *Value
func NewInteger(v int64) *Value
func NewUnsigned(v uint64) *Value
func NewFloat(v float64) *Value   // single precision (format width 32)
func NewFloat32(v float32) *Value
func NewFloat64(v float64) *Value // double precision (format width 64)
func NewReal(v float64) *Value
func NewOctetString(v []byte) *Value
func NewVisibleString(v string) *Value
func NewMmsString(v string) *Value
func NewBinaryTime(epochMillis int64) *Value
func NewBitString(bits []byte, bitLen int) *Value
func NewArray(elements []*Value) *Value
func NewStructure(elements []*Value) *Value
func NewBooleanArray(bits []byte, bitLen int) *Value
func NewDataAccessError(code DataAccessErrorCode) *Value
```

### Value accessors

```go
func (v *Value) Type() ValueType
func (v *Value) Bool() (bool, bool)
func (v *Value) Int32() (int32, bool)
func (v *Value) Int64() (int64, bool)
func (v *Value) Uint32() (uint32, bool)
func (v *Value) Uint64() (uint64, bool)
func (v *Value) Float32() (float32, bool)
func (v *Value) Float64() (float64, bool)
func (v *Value) Real() (float64, bool)
func (v *Value) BitString() ([]byte, bool)
func (v *Value) BitStringLength() (int, bool)
func (v *Value) OctetString() ([]byte, bool)
func (v *Value) VisibleString() (string, bool)
func (v *Value) MmsString() (string, bool)
func (v *Value) UTCTime() (time.Time, bool)
func (v *Value) UTCTimeQuality() uint8
func (v *Value) BinaryTime() (int64, bool)
func (v *Value) GeneralizedTime() (time.Time, bool)
func (v *Value) BCD() (int64, bool)
func (v *Value) ObjectIdentifier() ([]int, bool)
func (v *Value) BooleanArray() ([]byte, int, bool)
func (v *Value) Structure() ([]*Value, bool)
func (v *Value) ArrayElements() ([]*Value, bool)
func (v *Value) Get(selectors ...AccessSelector) (*Value, error)
func (v *Value) DataAccessErr() (DataAccessErrorCode, bool)
func (v *Value) Clone() *Value
func (v *Value) Equal(other *Value) bool
func (v *Value) String() string
```

`Equal` compares Float and Real values bit for bit, except that all NaNs are equal
(so `Equal` is reflexive); `+0` and `-0` differ.

Component-name selectors in `Get` require a `TypeSpec` context; use index selectors
(`SelectIndex`) or resolve via `TypeSpec.Resolve` for named component access.

### TypeSpec

```go
type TypeSpec struct {
    Type          ValueType
    Elements      []TypeSpecElement // structure: {Name, Type}
    Count         int               // array element count
    Element       *TypeSpec         // array element type
    Size          int               // bit width / string size
    FormatWidth   int               // floating point
    ExponentWidth int               // floating point
    TypeName      *ObjectName       // named type reference
}

func (ts *TypeSpec) ShallowCompatible(v *Value) bool
func (ts *TypeSpec) DefaultValue() *Value
func (ts *TypeSpec) ChildByName(name string) (*TypeSpec, bool)
func (ts *TypeSpec) ChildByIndex(index int) (*TypeSpec, bool)
func (ts *TypeSpec) Resolve(selectors ...AccessSelector) (*TypeSpec, error)
```

`Resolve` and `Value.Get` errors match `ErrInvalidArgument`.

`ShallowCompatible` checks the top-level type and element count only; it does not
recurse into children.

### ObjectName and addressing

```go
type ObjectName struct {
    Scope    ObjectScope
    Domain   DomainID
    ItemID   ItemID
}

type ObjectScope int
const (
    ObjectScopeVMD        ObjectScope = iota
    ObjectScopeDomain
    ObjectScopeAssociation
)

type DomainID string
type ItemID   string
type InvokeID uint32
```

### Alternate-access selectors

```go
type AccessSelector struct {
    Component  string
    Index      *int
    IndexRange *IndexRange
}

type IndexRange struct { Start, Count int }

func SelectIndex(i int) AccessSelector
func SelectComponent(name string) AccessSelector
func SelectRange(low, count int) AccessSelector
```

### VariableSpec

```go
type VariableSpec struct {
    Name            ObjectName
    AlternateAccess []AccessSelector
}
```

### Server model types

```go
type Variable struct {
    Name      ObjectName
    TypeSpec  TypeSpec
    Deletable bool
    Read      func(ctx context.Context) (*Value, error)
    Write     func(ctx context.Context, v *Value) error
}

type NamedVariableList struct {
    Name      ObjectName
    Deletable bool
    Variables []VariableSpec
}
```

### DataAccessErrorCode constants

```go
const (
    DataAccessErrorNone                        DataAccessErrorCode = -1 // Go-only; never on the wire
    DataAccessErrorObjectInvalidated           DataAccessErrorCode = 0
    DataAccessErrorHardwareFault               DataAccessErrorCode = 1
    DataAccessErrorTemporarilyUnavailable      DataAccessErrorCode = 2
    DataAccessErrorObjectAccessDenied          DataAccessErrorCode = 3
    DataAccessErrorObjectUndefined             DataAccessErrorCode = 4
    DataAccessErrorInvalidAddress              DataAccessErrorCode = 5
    DataAccessErrorTypeUnsupported             DataAccessErrorCode = 6
    DataAccessErrorTypeInconsistent            DataAccessErrorCode = 7
    DataAccessErrorObjectAttributeInconsistent DataAccessErrorCode = 8
    DataAccessErrorObjectAccessUnsupported     DataAccessErrorCode = 9
    DataAccessErrorObjectNonExistent           DataAccessErrorCode = 10
    DataAccessErrorObjectValueInvalid          DataAccessErrorCode = 11
)
```

---

## Error types

See [ERRORS.md](ERRORS.md) for the full taxonomy and `errors.Is` / `errors.As` guidance.

```go
// Sentinel errors (use errors.Is).
var (
    ErrClosed               error  // connection already closed
    ErrInvokeTimeout        error  // confirmed request timed out
    ErrConnectionRejected   error  // peer rejected ISO/ACSE association
    ErrAssociationFailed    error  // association handshake failure
    ErrNegotiationFailed    error  // MMS Initiate negotiation failure
    ErrInvalidPDU           error  // structurally invalid PDU
    ErrDecodeFailed         error  // PDU decode failure
    ErrUnsupported          error  // service not supported by this library
    ErrServiceRejected      error  // remote ConfirmedError response
    ErrDataAccess           error  // per-variable data access error
    ErrProtocol             error  // wire-level protocol error
    ErrServerConnClosed     error  // ServerConn already closed
    ErrAuthenticationFailed error  // authentication failure
    ErrFileAccessDenied     error  // FileProvider/JournalProvider permission error
    ErrServerClosed         error  // Serve/ListenAndServe after Server.Shutdown
    ErrInvalidArgument      error  // invalid caller argument; request not sent
    ErrServiceNotAllowed    error  // service not in DialOptions.AllowedServices; request not sent
)

// ProtocolError.Phase values.
const (
    PhaseSession      = "session"
    PhasePresentation = "presentation"
    PhaseACSE         = "acse"
    PhaseMMS          = "mms"
)

// Typed errors (use errors.As).
type ServiceError struct {
    Class    ErrorClass
    Code     int
    InvokeID InvokeID
}
func (e *ServiceError) CodeName() string // ISO 9506-2 code name, "" if undefined

type DecodeError struct {
    Offset  int
    Tag     byte
    Message string
}

type DataAccessError struct {
    Code DataAccessErrorCode
}

type ProtocolError struct {
    Phase   string
    Message string
}

type AuthenticationError struct {
    Reason string
}

// Association refused by the server (Session REFUSE / CPR / AARE rejected).
// Matches ErrConnectionRejected; ErrAuthenticationFailed for ACSE
// diagnostics 11–14; the Initiate-ErrorPDU is reachable as *ServiceError.
// IsRetryable reports Transient. Absent fields are -1.
type RejectionError struct {
    SessionReason    int
    ProviderReason   int
    ACSEResult       int
    DiagnosticSource int // 1 acse-service-user, 2 acse-service-provider
    Diagnostic       int
    InitiateError    *ServiceError
    Transient        bool
}

// MMS RejectPDU; unwraps to *ProtocolError (Phase PhaseMMS) → ErrProtocol.
type RejectError struct {
    Type        RejectType
    Reason      int
    InvokeID    InvokeID
    HasInvokeID bool
}

type RejectType int
const (
    RejectConfirmedRequest  RejectType = 1
    RejectConfirmedResponse RejectType = 2
    RejectConfirmedError    RejectType = 3
    RejectUnconfirmed       RejectType = 4
    RejectPDUError          RejectType = 5
    RejectCancelRequest     RejectType = 6
    RejectCancelResponse    RejectType = 7
    RejectCancelError       RejectType = 8
    RejectConcludeRequest   RejectType = 9
    RejectConcludeResponse  RejectType = 10
    RejectConcludeError     RejectType = 11
)
func (t RejectType) String() string
```

Errors carry sentinel kinds in addition to their chain (e.g. a lost connection matches
`ErrClosed`, a request deadline `ErrInvokeTimeout` and `context.DeadlineExceeded`).
Use `errors.Is`/`errors.As` and the typed fields; do not compare error strings.

---

## Metrics

See [OBSERVABILITY.md](OBSERVABILITY.md).

```go
type Metrics interface {
    ObserveRequest(RequestEvent)
    ObserveConnection(ConnectionEvent)
}

type NopMetrics struct{} // default; embed for forward compatibility

// Optional: a Metrics that also implements it is told of each
// InformationReport the client's report queue drops.
type ReportDropObserver interface {
    ObserveReportDropped(ReportDroppedEvent)
}

type ReportDroppedEvent struct {
    RemoteAddr string
    Full       ReportQueueFull // ReportDropNewest or ReportDropOldest (also after a ReportWait wait)
    Dropped    uint64          // reports this client's queue has lost so far
}

type RequestEvent struct {
    Role     Role
    Service  Service
    InvokeID InvokeID
    Duration time.Duration
    Err      error
    AssociationID uint64 // server: ServerConn.ID; since v1.13.0
}

type ConnectionEvent struct {
    Role       Role
    State      ConnectionState
    RemoteAddr string
    Err        error
    AssociationID uint64 // server: ServerConn.ID; since v1.13.0
}

type Role int            // RoleClient, RoleServer; String() "client"/"server"
type ConnectionState int // ConnectionEstablished, ConnectionRejected, ConnectionClosed
type Service int         // ServiceStatus, ServiceGetNameList, ServiceIdentify, ServiceRead,
                         // ServiceWrite, ServiceGetVariableAccessAttributes,
                         // ServiceDefineNamedVariableList, ServiceGetNamedVariableListAttributes,
                         // ServiceDeleteNamedVariableList, ServiceFileOpen, ServiceFileRead,
                         // ServiceFileClose, ServiceFileRename, ServiceFileDelete,
                         // ServiceFileDirectory, ServiceObtainFile, ServiceReadJournal,
                         // ServiceUnknown, ServiceInitializeJournal, ServiceGetDomainAttributes;
                         // String() is the ISO 9506 service name
```

Set via `DialOptions.Metrics` and `ServerOptions.Metrics`; nil means no metrics.
Methods are called synchronously and must be safe for concurrent use. A method that
does not return normally is logged at Error level with its stack; the event is lost and
the operation it reports goes on.

---

## Retry

```go
type RetryPolicy struct {
    MaxAttempts    int           // total attempts; 0 or 1 = single attempt; < 0 = until ctx done
    InitialBackoff time.Duration // 0 → 100ms
    MaxBackoff     time.Duration // 0 → 30s
    Multiplier     float64       // < 1 → 2
    Jitter         float64       // [0,1]: delay d becomes random in [d*(1-Jitter), d]
    Retryable      func(err error) bool // nil → IsRetryable
    OnRetry        func(attempt int, err error, delay time.Duration)
}

func DefaultRetryPolicy() RetryPolicy // 5 attempts, 200ms doubling to 10s, 20% jitter
func (p RetryPolicy) Backoff(attempt int) time.Duration // before jitter
func IsRetryable(err error) bool
func Retry(ctx context.Context, p RetryPolicy, fn func(ctx context.Context) error) error
```

The zero `RetryPolicy` performs a single attempt. `IsRetryable` returns false for
`context.Canceled`, `ErrInvalidArgument`, `ErrAuthenticationFailed` and
`ErrConnectionRejected`, true otherwise (including per-attempt deadlines). `Retry`
returns nil on success, otherwise the last error, joined with `ctx.Err()` when the
context ended the retries. Use it with `Client.Done` to reconnect, or use
`iso.WithRetry` for dialing.

---

## Passive decoding

For trace analysis: decode captured MMS traffic without an association. A
unit is the user data of the COTP data TPDUs of one TSDU, reassembled (what
`DialOptions.RawHook` sees). Nothing is sent and no state is kept; pair
requests and responses by invoke ID.

```go
func DecodeTSDU(b []byte) (*Captured, error) // session, presentation, ACSE, MMS
func DecodePDU(b []byte) (*CapturedPDU, error) // one MMS PDU

var ErrNotMMS error // the unit is not a session SPDU

type Captured struct {
    Session      string        // connect, accept, refuse, finish, disconnect, abort, data
    Presentation string        // CP, CPA, user-data, or "" (none, or an abort PPDU)
    ACSE         *CapturedACSE // AARQ, AARE, RLRQ, RLRE, ABRT
    PDU          *CapturedPDU
}

type CapturedACSE struct {
    Kind           string
    Result         *int   // AARE: 0 accepted, 1 rejected-permanent, 2 rejected-transient
    Authentication string // AARQ: none, password or other; credentials are never decoded
}

type CapturedPDU struct {
    Kind        string // confirmed-request, confirmed-response, confirmed-error, unconfirmed, reject, initiate-*, conclude-*, cancel-*
    InvokeID    uint32
    HasInvokeID bool
    Service     string // Read, Write, GetNameList, ..., InformationReport

    Variables        []CapturedVariable // Read/Write request, InformationReport
    ListName         *ObjectName        // or the named variable list instead
    Values           []*Value           // Read response, Write request, InformationReport
    WriteResults     []*DataAccessError // Write response: nil for success
    NameListRequest  *CapturedNameListRequest
    NameList         []string
    NameListMore     bool
    Identify         *CapturedIdentify
    VariableName     *ObjectName // GetVariableAccessAttributes request
    TypeSpec         *TypeSpec   // GetVariableAccessAttributes response
    Initiate         *CapturedInitiate
    Error            *CapturedServiceError // class and code
    Reject           *CapturedReject       // type and reason
    NamedListMembers []CapturedVariable    // GetNamedVariableListAttributes response

    Raw         []byte // content of a service not modelled
    DecodeError string // why a modelled service did not decode (Raw holds it)
}
```

`Service` is the ISO 9506-2 name of the confirmed service for every tag the
standard defines (`Service<n>` otherwise). A confirmed PDU whose envelope
does not decode but whose invoke ID does is returned with the invoke ID,
`Raw` and `DecodeError`, so that it can still be paired.

Modelled services: Read, Write, GetNameList, Identify,
GetVariableAccessAttributes, GetNamedVariableListAttributes (requests and
responses), InformationReport, Initiate, confirmed errors and Reject. Every
other service keeps its content in `Raw`. Only a PDU whose outer structure
does not decode is an error; a service body that does not decode sets
`DecodeError`. The decoders are those of the client and server, bounded the
same way, and `FuzzDecodeTSDU` fuzzes the whole path.

---

## Transport interfaces

```go
type Transport interface {
    Send(ctx context.Context, data []byte) error
    Receive(ctx context.Context) ([]byte, error)
    Close() error
}

type TransportListener interface {
    Accept(ctx context.Context) (Transport, error)
    Close() error
    Addr() net.Addr
}

// Optional interface for TLS inspection.
type TLSTransport interface {
    Transport
    TLSConnectionState() *tls.ConnectionState
}

// Optional interface for peer address inspection (also used for log
// remote_addr and ConnectionEvent.RemoteAddr).
type RemoteAddrTransport interface {
    Transport
    RemoteAddr() net.Addr
}
```

The client calls `Receive` on a reader goroutine while requests call `Send`, so
transports must support one concurrent sender and receiver. The `transport/iso`
sub-package implements these interfaces over TCP + TPKT/COTP.

---

## transport/iso

```go
func Dial(ctx context.Context, addr string, opts ...Option) (*mms.Client, error)
func DialTCP(ctx context.Context, addr string, opts ...Option) (mms.Transport, error)
func Listen(addr string, opts ...Option) (*Listener, error)
func NewListener(ln net.Listener, opts ...Option) *Listener

func WithCallingTSelector(sel []byte) Option
func WithCalledTSelector(sel []byte) Option
func WithMaxTPDULength(n int) Option
func WithClientDialOptions(opts mms.DialOptions) Option
func WithTLSConfig(cfg *tls.Config) Option
func WithLogger(l *slog.Logger) Option
func WithRetry(p mms.RetryPolicy) Option
func WithDialer(dial func(ctx context.Context, network, addr string) (net.Conn, error)) Option
func WithHandshakeTimeout(d time.Duration) Option
func WithConnectionAuthorizer(f func(ctx context.Context, req ConnectionRequest) error) Option // since v1.13.0
func WithSecurityEvents(f func(SecurityEvent)) Option                                        // since v1.13.0

type ConnectionRequest struct {
    RemoteAddr       net.Addr
    TLS              *tls.ConnectionState // nil without TLS
    CallingTSelector []byte
    CalledTSelector  []byte
}

type SecurityEventKind int // HandshakeFailed, ConnectionRefused, CallbackExited
type SecurityEvent struct {
    Kind       SecurityEventKind
    RemoteAddr net.Addr
    Err        error
}

var ErrDecisionEnded error
```

- **CR parameters of a client.** Calling and called T-selector default to `00 01`
  and the TPDU size to `DefaultMaxTPDULength` (1024, 0xC0 = 0x0A): the values
  libiec61850 sends and IEDs expect (some refuse a CR without a called selector
  with DR reason 3, address unknown). A non-nil empty selector omits the
  parameter; a selector longer than `MaxTSelectorLength` (4, IEC 61850-8-1
  §6.2.3.2.2) is refused before dialing; `WithMaxTPDULength(65531)` omits 0xC0
  (the RFC 1006 default). `Dial` falls back to `mms.DialOptions.Transport`
  selectors when the `With*TSelector` options are not set. A CC whose responding
  selector differs from the called one is accepted.
- **Listener.** Accepts any called selector and returns the CR's selectors in
  the CC. `WithCalledTSelector` makes it strict: an absent or different called
  selector (byte for byte, so `0001` ≠ `00000001`) is refused with DR reason 3.
  `WithMaxTPDULength` caps the TPDU size accepted.
- **TSDU size.** A connection receives and sends TSDUs of up to the larger of
  65,539 octets and the MMS PDU size plus 64; go-cotp refuses a longer received TSDU
  before it holds it and ends the connection (`cotp.ErrTSDUTooLarge`). The MMS PDU
  size is `MMS.MaxPDUSize` of `WithClientDialOptions` for `Dial` and `DialTCP`
  (65,000 when zero or without the option) and 65,000 for a `Listener`. The `mms`
  package proposes and supports no larger PDU size than the transport carries, so a
  server on a `Listener` negotiates at most 65,475 octets. See [LIMITS.md](LIMITS.md).
- `WithRetry` makes `Dial`/`DialTCP` retry failed attempts (backoff with jitter,
  honouring `ctx`). For `Dial` one attempt covers TCP connect, TLS and COTP handshakes
  and the MMS association; permanent errors (`mms.IsRetryable`) return at once.
  Default: single attempt. Ignored by `Listen`.
- `WithDialer` replaces the TCP dial function (default: zero `net.Dialer`'s
  `DialContext`) for proxies, socket options or fault injection. Ignored by `Listen`.
- `WithHandshakeTimeout` bounds the TLS and COTP handshakes of each accepted
  connection, application code included; 0 → 10s, negative disables. The `Listener`
  handshakes up to 64 connections concurrently in the background, 8 per peer (an IPv4
  address or an IPv6 /64), so a silent peer never blocks `Accept`. At the deadline a
  connection is closed and its handshake place given back even while a connection
  authorizer or `tls.Config` callback still runs (`ListenerStats.TimedOut`,
  `ListenerStats.Lingering`; `LingeringTotal`, since v1.25.0, counts them cumulatively). At most 128 connections are
  handshaking or lingering together; `ListenerStats.RefusedLingering` counts those closed
  beyond it (since v1.27.0).
  For clients, bound the handshake with the `ctx` of `Dial`/`DialTCP`.
- `WithConnectionAuthorizer` asks `f` for each accepted connection after the TLS
  handshake and the listener's class 0 and called-selector checks, before the CC is
  written. Nil allows; an error, a panic, a `runtime.Goexit` or a nil returned after the
  handshake deadline or `Listener.Close` refuses with DR reason 0 and closes the
  connection. It runs on the connection's handshake goroutine with the handshake
  deadline in `ctx`. `Dial` and `DialTCP` fail with `mms.ErrInvalidArgument` when it is
  set.
- `WithSecurityEvents` reports handshakes that failed, connections refused and
  callbacks that called `runtime.Goexit`, on a goroutine of the listener's own, in
  order (since v1.20.0; before, synchronously on the handshake goroutine), apart from
  the listener's log records (since v1.27.0). At most 256 wait;
  `ListenerStats.DroppedSecurityEvents` counts those dropped. A handshake goroutine that lingers past its deadline keeps no handshake
  place (since v1.20.0). `Listener.Close` hands over what is queued within the
  handshake timeout, then discards the rest (same counter) and counts a call still
  running (`ListenerStats.AbandonedEvents`, `AbandonedEventsRunning`; since v1.23.0).
- `WithHandshakeTimeout`: zero means 10 s. A negative value is refused (since
  v1.24.0): `Listen`, `Dial` and `DialTCP` return an error matching
  `mms.ErrInvalidArgument` before they bind or dial, and a `Listener` of
  `NewListener` accepts nothing (`Accept` returns the error, `Close` closes the
  `net.Listener`). In v1.23.0 a negative value meant 10 s; before, it disabled the
  bound. `ValidateOptions(opts...)` checks options where they are built.

---

## Identity, auth, and options

### DialOptions

```go
type DialOptions struct {
    Transport TransportOptions // LocalTSelector/RemoteTSelector, read by iso.Dial
    ISO       ISOOptions
    MMS       MMSOptions
    Logger    *slog.Logger // nil → silent discard; does not set iso.WithLogger
    RawHook   func(direction string, raw []byte) // direction: RawHookSend or RawHookRecv
    Metrics   Metrics       // nil → no metrics
    RequestTimeout time.Duration // > 0: default bound per confirmed request
    AllowedServices []Service   // non-nil: only these confirmed services are sent
    ReleaseTimeout time.Duration // A-RELEASE in Close; 0 → 2s, < 0 skips it
    ConcludeTimeout time.Duration // since v1.19.0; Close's wait for the Conclude-Response; ≤ 0 → 5s
    DrainTimeout   time.Duration // since v1.19.0; Close and Abort's drain; ≤ 0 → 5s
    ReportQueue    ReportQueueOptions // the report queue (always, since v1.18.0)
    ObservationQueue ObservationQueueOptions // since v1.17.0; the observation queue (always with a RawHook, Metrics or Logger, since v1.18.0)
    MaxFileReadAll      int64 // FileReadAll, DownloadFile; 0 → 2^32−1, < 0 no limit
    MaxNameListAll      int   // GetNameListAll; 0 → 1,000,000, < 0 no limit
    MaxFileDirectoryAll int   // FileDirectoryAll; 0 → 1,000,000, < 0 no limit
}

type ReportQueueOptions struct {
    Length      int             // reports the queue holds; ≤ 0 → 1024 (before v1.18.0: no queue)
    Full        ReportQueueFull // ReportDropNewest (default), ReportDropOldest, ReportWait
    WaitTimeout time.Duration   // since v1.18.0; ReportWait's bound before a response (per report before v1.19.0); ≤ 0 → 1s
}

type ObservationQueueOptions struct { // since v1.17.0
    Length   int        // observations the queue holds; ≤ 0 → 1024 (before v1.18.0: no queue)
    LogLevel slog.Level // lowest level the reader logs through the queue; zero → Info
}

func (c *Client) FlushObservations(ctx context.Context) error // since v1.18.0

type ObservationStats struct { // Client.ObservationStats(), since v1.17.0
    Delivered, Dropped, Exited uint64 // of the observation queue
    Anomalies uint64                  // PDUs the reader could not use, with or without a queue
}

const (
    RawHookSend = "send"
    RawHookRecv = "recv"
)
```

The observation queue runs the observational application code that would
otherwise run on the client's reader goroutine, or on the goroutine that writes a
PDU, on one goroutine of the client with a bounded, ordered queue: the `RawHook` in
both directions, the
`ReportDropObserver` and the records of the reader, of `Close` and `Abort` and of the
client's timers. The ConnectionClosed observation of `Metrics` follows them on a
goroutine of its own, after at most 1 s (since v1.27.0). Since v1.18.0 the client has
it whenever a `RawHook`, `Metrics` or `Logger` is set, and no option turns it off:
one of these that blocks holds neither the responses nor `Client.Done`. A full
queue drops, counted in `ObservationStats.Dropped`. `FlushObservations` is a
completion barrier: it waits, within its context, until what was queued before the
call has been delivered or dropped; it takes no place in the queue. A capture tool calls it after a request returned to see that request's PDUs (see
[RACE_NOTES.md](RACE_NOTES.md#application-callbacks)).

`RequestTimeout` applies to every confirmed request whose context has no earlier
deadline; on expiry the request fails with `ErrInvokeTimeout` and
`context.DeadlineExceeded`. Zero means no default timeout.

`AllowedServices`, when non-nil, is an allow-list of confirmed services. A
request for any other service is refused before it reaches the transport:
nothing is sent, the association stays usable, and the call (and its
`Metrics` request event) returns an error matching `ErrServiceNotAllowed`.
Nil allows every service; an empty non-nil slice refuses every confirmed
request. Initiate, Conclude and Abort are association control and are never
refused. A read-only client:

```go
opts := mms.DialOptions{AllowedServices: []mms.Service{
    mms.ServiceIdentify, mms.ServiceStatus, mms.ServiceGetNameList,
    mms.ServiceRead, mms.ServiceGetVariableAccessAttributes,
    mms.ServiceGetNamedVariableListAttributes,
}}
```

### ISOOptions

```go
type ISOOptions struct {
    LocalAPTitle       APTitle
    RemoteAPTitle      APTitle
    LocalAEQualifier   int
    RemoteAEQualifier  int
    LocalPSelector     []byte
    RemotePSelector    []byte
    LocalSSelector     []byte
    RemoteSSelector    []byte
    Password           []byte // ACSE password in AARQ; use TLS in production
}
```

Selectors are at most 16 octets (ISO 8327-1 PI 51/52); a longer one fails
`NewClient` with `ErrInvalidArgument` before anything is sent.

Client defaults (libiec61850's; IEC 61850-8-1 Table 132 names these SCL address
parameters but mandates no value): S-selector `00 01`, P-selector `00 00 00 01`,
calling AP-title `1.1.1.999`, called AP-title `1.1.1.999.1`, AE-qualifiers `12`.
A nil selector or AP-title takes the default, a non-nil empty one omits it. An
AE-qualifier is sent only with its AP-title; with a default AP-title a zero
qualifier becomes 12.

### MMSOptions

```go
type MMSOptions struct {
    MaxPDUSize                int // default 65000
    MaxOutstandingCalling     int  // default 5; the negotiated value caps outstanding requests
    MaxOutstandingCalled      int  // default 5 (negotiated only; the client serves no requests)
    DataStructureNestingLevel int  // default 10; the negotiated value bounds sent and received data
    FailFastOutstanding       bool // fail with ErrMaxOutstanding instead of waiting at the limit
    AbandonedRequestTimeout   time.Duration // end the association when a request whose caller gave up stays unanswered this long; 0 → 30s, < 0 refused (since v1.24.0; before, 0 or < 0 kept it outstanding without a bound)
}
```

`Client.AbandonedRequestStats()` counts the requests whose caller gave up after they
were sent: `Abandoned`, `AnsweredLate`, `Unanswered` (still unanswered when the
association ended), `Outstanding` and `TimedOut` (the association ended at
`AbandonedRequestTimeout`; since v1.24.0).

### Negative timeouts

A negative value of the four timeouts below is an error at the earliest call that can
return one; zero means the default (since v1.24.0):

| Option | Default | Refused by | `Validate` |
|---|---:|---|---|
| `MMSOptions.AbandonedRequestTimeout` | 30 s | `NewClient`, `iso.Dial` (before dialling) | `DialOptions.Validate` |
| `ServerOptions.AssociationTimeout` | 30 s | `Server.Serve`, `Server.ListenAndServe` (before reading or accepting) | `ServerOptions.Validate` |
| `ServerOptions.WriteTimeout` | 10 s | `Server.Serve`, `Server.ListenAndServe` (before reading or accepting) | `ServerOptions.Validate` |
| `iso.WithHandshakeTimeout` | 10 s | `iso.Listen`, `iso.Dial`, `iso.DialTCP`; `Listener.Accept` of `iso.NewListener` | `iso.ValidateOptions` |

The errors match `ErrInvalidArgument`. `NewServer` and `iso.NewListener` return no
error: they keep it, and the server or listener then serves and accepts nothing.

### ServerOptions

```go
type ServerOptions struct {
    MMS             ServerMMSOptions
    Logger          *slog.Logger // nil → silent discard; does not set iso.WithLogger
    Authenticate    Authenticator
    Authorize       Authorizer              // since v1.13.0; nil asks nothing
    SecurityEvents  func(SecurityEvent)     // since v1.13.0; nil reports nothing
    FileProvider    FileProvider
    JournalProvider JournalProvider
    Metrics         Metrics       // nil → no metrics
    LegacyServiceUnknown bool     // since v1.14.0; true: InitializeJournal and GetDomainAttributes request events report ServiceUnknown, as before v1.13.0
    AssociationTimeout time.Duration // AARQ → Authenticate → AARE; 0 → 30s, < 0 refused (see Negative timeouts)
    ReleaseTimeout     time.Duration // wait for FINISH after Conclude; 0 → 2s, < 0 does not wait
    WriteTimeout       time.Duration // every server write; 0 → 10s, < 0 refused (see Negative timeouts); a Send not returned then is abandoned (since v1.25.0)
    AuthorizeTimeout   time.Duration // since v1.25.0; bounds each Authorizer call; 0 → 5s, < 0 or > MaxAuthorizeTimeout refused
    RespondingAPTitle     APTitle    // non-empty: sent in the AARE with RespondingAEQualifier
    RespondingAEQualifier int
    MaxPeerNVLs        int // peer-defined VMD/domain NVLs per server; 0 → 4096, < 0 refuses them
    MaxAssociationNVLs int // peer-defined association-scope NVLs; 0 → 256, < 0 refuses them
    MaxNVLMembers      int // members of a peer-defined NVL; 0 → 1000, < 0 refuses DefineNamedVariableList
    MaxOpenFiles       int // open files per association; 0 → 32, < 0 refuses FileOpen
    MaxAssociations    int // associations held at a time; 0 → 100, < 0 refuses every association, > MaxAssociationsLimit refused (since v1.25.0)
    MaxAssociationsPerSource int // since v1.21.0; associations one source (IPv4 address, IPv6 /64) holds at a time; ≤ 0 → min(8, MaxAssociations−1) (since v1.25.0; 8 since v1.22.0; before, no limit); ≥ MaxAssociations refused when MaxAssociations > 1 (since v1.25.0)
    IdleTimeout        time.Duration // since v1.21.0; aborts an association whose peer sends nothing that long; ≤ 0 → no limit
    ServeJoinTimeout   time.Duration // since v1.17.0; bounds ListenAndServe's wait for its Serve goroutines; ≤ 0 → 5s (before v1.18.0: 0 waited for all)
    DrainTimeout       time.Duration // since v1.19.0; bounds Shutdown's waits; ≤ 0 → 5s
}
```

`ServeJoinTimeout` bounds how long `ListenAndServe`, once its accept loop has
stopped, waits for the `Serve` goroutines it started. One still inside a
handler, `Variable` or provider then is counted as abandoned and keeps its
`MaxAssociations` slot until the callback returns; its association is already
ended and no further callback is called for it. Zero or a negative value means
5 s; since v1.18.0 no value waits without a bound. `DrainTimeout` bounds
`Shutdown`'s waits in the same way, also when its context has no deadline (since
v1.19.0). `Server.Abandoned()` (since v1.18.0) counts the waits for application code
that `Shutdown` and `ListenAndServe` gave up; since v1.23.0 also a `Serve` that
`Shutdown` stopped waiting for outside a request, an `Authenticator` still running
at `AssociationTimeout`, and a `Logger`, `SecurityEvents` or `Metrics` call still
running when `Shutdown` ended their queues. `Server.AbandonedRunning()` (since
v1.23.0) is how many of them still run. Every record of the server goes to the
`Logger`'s handler on a goroutine of its own (since v1.20.0; v1.19.0 did so for the
accept loop, the join and `Shutdown`); `Server.DroppedLogRecords()` (since v1.19.0)
counts those it could not hand over. An association gives its `MaxAssociations` slot
back before the application is told that it ended or was refused (since v1.20.0).

The AARQ beyond `MaxAssociations` is answered with AARE rejected-transient and an
Initiate-ErrorPDU resource capability-unavailable (ISO 9506-2 clause 7.4.1), before the
`Authenticator` runs; it is logged at Warn level, and the error `Serve` returns for it
matches `ErrLimitReached` and `ErrAssociationFailed`. The slot is given back when `Serve`
returns, or when the last abandoned `Authorizer` or `Transport` call for the association
returns, if that is later; it counts for the source until then (since v1.28.0). A value above `MaxAssociationsLimit` (65535) is refused by
`ServerOptions.Validate` (since v1.25.0): no value removes the limit.
`MaxAssociationsPerSource` (since v1.21.0) refuses one more association from a source
(an IPv4 address, or an IPv6 /64) that holds that many, the same way. When
`MaxAssociations` is above 1 the share is below it: zero or a negative value means 8,
or `MaxAssociations` − 1 when that is smaller, and a share of `MaxAssociations` or more
is refused by `ServerOptions.Validate` (since v1.25.0); no setting, an `Authenticator`
or `IdleTimeout` included, lets one source take every slot. `IdleTimeout` (since v1.21.0) aborts an
established association whose peer sends nothing for that long; it is off by
default. See [LIMITS.md](LIMITS.md).

The server's Initiate-Response advertises the services it implements
(IEC 61850-8-1 Table 111): status, identify, getNameList, read, write,
getVariableAccessAttributes, the named-variable-list services,
informationReport, conclude and cancel; the file services and obtainFile only
with a `FileProvider`, readJournal only with a `JournalProvider`. The
parameter CBB is the client's proposal AND str1/str2/vnam/valt/vlis
(Table 112). An association that cannot be accepted is answered with a Session
REFUSE + presentation CPR (+ AARE with its diagnostic and an Initiate-ErrorPDU)
before `Serve` returns.

### ServerIdentity / ServerStatus

```go
type ServerIdentity struct {
    Vendor   string
    Model    string
    Revision string
}

type ServerStatus struct {
    Logical  VMDLogicalStatus
    Physical VMDPhysicalStatus
}
```

### Authentication

```go
type Authenticator func(ctx context.Context, auth *AuthContext) (AuthResult, error)

type AuthContext struct {
    Mechanism          AuthMechanism
    MechanismOID       asn1.ObjectIdentifier
    Password           []byte
    CallingApplication *ApplicationReference // claimed by the peer
    CalledApplication  *ApplicationReference // claimed by the peer; since v1.13.0
    PeerCertificate    *x509.Certificate
    PeerCertificateVerified bool // crypto/tls verified PeerCertificate (VerifiedChains non-empty)
    RemoteAddr         net.Addr
}

type AuthResult struct {
    Accept bool
    Token  any // available as ServerConn.AuthToken()
}

type AuthMechanism int
const (
    AuthMechanismUnknown AuthMechanism = iota
    AuthMechanismNone
    AuthMechanismACSEPassword
    AuthMechanismTLSCertificate
)
```

---

## Deprecated symbols

| Symbol | Replacement |
|--------|-------------|
| `ReadArrayElement` | `ReadByIndex` |
| `DataAccessErrorTemporarilyUnavail` | `DataAccessErrorTemporarilyUnavailable` |
| `DataAccessErrorObjectAccessUnsup` | `DataAccessErrorObjectAccessUnsupported` |
| `DataAccessErrorTypeMismatch` | `DataAccessErrorTypeUnsupported` |
| `DataAccessErrorObjectExists` | `DataAccessErrorObjectAttributeInconsistent` |
| `VMDPhysicalStatusPartiallyOper` | `VMDPhysicalStatusPartiallyOperational` |
