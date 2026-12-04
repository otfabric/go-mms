# Security Policy

## Supported releases

Security issues are addressed in the latest v1 patch release.

| Version | Supported |
|---------|-----------|
| Latest release | Yes |
| Older releases | No |

## Reporting a vulnerability

Please report security vulnerabilities **privately** rather than opening a
public GitHub issue.

Send a report to: **security@otfabric.io**

Include:

- A description of the vulnerability and its potential impact.
- Steps to reproduce or a minimal proof-of-concept.
- The affected version(s).

**Expected acknowledgement:** within 5 business days.

We will coordinate a fix and disclosure timeline with you. We aim to release a
patch within 90 days of confirmation.

## Scope

go-mms is a protocol library that parses untrusted network data. The following
are in scope for this policy:

- Panics triggered by malformed MMS PDUs.
- Memory exhaustion caused by peer-controlled allocations (e.g. unbounded
  nesting, oversized arrays).
- Incorrect authentication or authorisation behaviour in the ISO association
  layer.
- Data races exposed by the race detector.
- Any defect that allows a remote peer to crash or deadlock the process.

The following are **out of scope**:

- Vulnerabilities in dependencies not maintained by this project.
- Issues requiring physical access to the machine running the library.
- Theoretical attacks with no practical exploitation path.

## Certification statement

go-mms has not received a formal security audit or certification. The
implementation includes decoder strictness hardening and race-detector
coverage, but no independent security evaluation has been performed.

TLS transport support relies on Go's standard `crypto/tls` implementation.
This is not equivalent to IEC 62351 conformance or certification.

## Client certificates

`AuthContext.PeerCertificate` is the certificate the client presented. It
is verified only when the listener's `tls.Config` sets `ClientAuth` to
`tls.RequireAndVerifyClientCert` or `tls.VerifyClientCertIfGiven` (with
`ClientCAs`); `AuthContext.PeerCertificateVerified` reports it. An
`Authenticator` that authorises on certificate fields uses one of those modes
or checks `PeerCertificateVerified`. With `RequestClientCert` or
`RequireAnyClientCert` the certificate is not verified, and only pinning its
exact bytes or key identifies the peer.

## Restricting which hosts a client can reach

An application that limits which IEDs its users can reach enforces the
allowlist in the dialer it passes to `iso.WithDialer`, for example a
`net.Dialer` with a `Control` hook, which sees the resolved IP right before
the connection is made. Checking the host name before calling `iso.Dial`
leaves a DNS-rebinding gap. `iso.DialTCP` and `iso.Dial` are the only paths
that open a connection, and both use the dialer on every retry attempt.

## Bounding what peers hold on a server

A `Server` bounds the associations it holds (`ServerOptions.MaxAssociations`),
the named variable lists and open files peers create (`MaxPeerNVLs`,
`MaxAssociationNVLs`, `MaxNVLMembers`, `MaxOpenFiles`) and how long each of
its writes may take (`WriteTimeout`), each with a default; see
[LIMITS.md](LIMITS.md). An association or a request beyond a limit is refused
with an MMS error and changes nothing. Application callbacks that do
not return normally are recovered where the library calls them and logged with
their stack (see [API.md](API.md)); the process goes on.

A connection of `transport/iso` receives TSDUs of up to the MMS PDU size plus
the session and presentation framing, and at least 65,539 octets (the largest
session SPDU other than DATA); go-cotp refuses a longer one before it holds
it. A request larger than the negotiated PDU size is answered from its
invokeID, without decoding the rest of it. See [LIMITS.md](LIMITS.md).

## Decision points

An application enforces its own admission and access rules at four places
the library gives it ([SEC-R02](https://github.com/otfabric/engineering/blob/main/standards/security.md#application-defined-enforcement)).
Each refuses on an error, a panic, a call of `runtime.Goexit`, and an allow
that returns after the event named below; while it has not returned,
nothing is granted. The types and their documentation are in
[API.md](API.md#decision-points-and-security-events).

| Decision point | Decides | Kind | Runs on, holds | Context ends / late allow refused after | Refusal on the wire | Grants |
|---|---|---|---|---|---|---|
| `iso.WithConnectionAuthorizer` | a TCP or TLS connection, before the COTP Connection Confirm | supplemental (after TLS, class 0 and `WithCalledTSelector`) | the connection's handshake goroutine; one of 64 handshake places, given back at the handshake deadline or `Listener.Close` even if it has not returned | handshake deadline (`WithHandshakeTimeout`), `Listener.Close` | COTP DR reason 0, connection closed | the connection, for its life |
| `ServerOptions.Authenticate` (`Authenticator`) | an association, from the AARQ | delegated: what ISO 8650-1 leaves to the implementation | `Server.Serve`'s goroutine; a `MaxAssociations` slot | `AssociationTimeout`, Serve's context, `Server.Shutdown` | AARE rejected-permanent with an authentication diagnostic | the association, for its life |
| `ServerOptions.Authorize` (`Authorizer`) | each confirmed request of an association | supplemental (after decoding, the service check and the limits) | `Server.Serve`'s goroutine; that association, its slot, the request | Serve's context, `Server.Shutdown`, `ServerConn.Abort` | ServiceError access/object-access-denied, or the `*ServiceError` / `*DataAccessError` returned | one request |
| `DialOptions.AllowedServices` | each confirmed request the client would send | table, before anything is sent | the caller's goroutine | — | `ErrServiceNotAllowed`, nothing sent | — |

What a delegated `Authenticator` must check: compare a password in
constant time (`crypto/subtle`); accept a certificate only when
`AuthContext.PeerCertificateVerified` is true or by pinning its exact
bytes; treat AP-titles as claimed.

The `Authorizer` is given a description: the service, the invoke ID, the
objects the request names (variables, list, domain, files and the file of
an FRSM, journal) and the association (`ServerConn.AuthToken`,
`ServerConn.AuthContext`, `ServerConn.ID`). It is not given the values a
Write would write: a policy on values belongs in the `Variable`'s Write
callback. Changing the description changes nothing the server does. A
named variable list a peer defined grants nothing of its own: every Read
or Write of it is asked again with its members.

A decision that blocks grants nothing and holds what the table names
until it returns; the library does not end it earlier. A decision that
calls `ServerConn.Abort` refuses the request it was asked about, also if
it then returns nil; one that starts `Server.Shutdown` (in a new
goroutine: Shutdown waits for the request in progress) refuses it once
Shutdown has started. A connection authorizer is asked before any MMS
state exists.

### Identity

| Field | Kind |
|---|---|
| `AuthContext.PeerCertificate` with `PeerCertificateVerified` true; `iso.ConnectionRequest.TLS` with `VerifiedChains` | verified cryptographically |
| `AuthContext.Password` (to the Authenticator only), and `ServerConn.AuthToken` once the Authenticator accepted the association | a validated credential |
| `AuthContext.PeerCertificate` with `PeerCertificateVerified` false, `CallingApplication`, `CalledApplication`, `MechanismOID`, the transport selectors, the invoke ID | claimed by the peer |
| `AuthContext.RemoteAddr`, `iso.ConnectionRequest.RemoteAddr`, `SecurityEvent.RemoteAddr` | a network address |

`ServerConn.AuthContext` is what the Authenticator saw, without the
password.

### Security-relevant facts

`ServerOptions.SecurityEvents` and `iso.WithSecurityEvents` report
associations and connections accepted, refused and closed, the decisions
of the Authenticator and the Authorizer, the Rejects the server sends and
callbacks that called `runtime.Goexit`, keyed by `ServerConn.ID`; see
[OBSERVABILITY.md](OBSERVABILITY.md#security-events). What has no decision
point is in [KNOWN_LIMITATIONS.md](KNOWN_LIMITATIONS.md#access-control).

## Disclosure policy

We follow coordinated disclosure. We request that you allow a reasonable fix
window before public disclosure. We will credit reporters in release notes
unless they prefer to remain anonymous.
