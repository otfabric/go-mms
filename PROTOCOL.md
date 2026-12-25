# MMS protocol introduction

For readers who do not know MMS yet. It explains the words and the shape of
the protocol that the other documents of `go-mms` assume. It does not replace
ISO 9506.

## What it is

MMS, the Manufacturing Message Specification, is a general protocol to read,
write and supervise industrial devices. It dates from the 1980s, was made for
factory automation, and is published as ISO 9506: part 1 defines the
services, part 2 the protocol.

Today you meet it almost only as the client and server protocol of **IEC
61850** in electrical substations, and in ICCP (IEC 60870-6), which links
control centres. This is a different thing from the MMS of mobile phones.

`go-mms` implements client and server for that use;
[KNOWN_LIMITATIONS.md](KNOWN_LIMITATIONS.md) lists what it does not do.

## Roles and data model

The **client** asks and the **server**, the device, answers. The server may
also send on its own, in an **information report**.

MMS describes a device as a **virtual manufacturing device** (VMD) that holds
named things:

| Object | What it is |
|---|---|
| Domain | a named part of the device that holds other objects |
| Named variable | a value with a name and a type, often a structure |
| Named variable list | a list of variables that are read or reported together |
| Journal | a log with time-stamped entries |
| File | a file to list, read or delete |

IEC 61850 uses these as containers: a logical device becomes a domain, a data
set becomes a named variable list. MMS itself knows nothing about breakers or
voltages.

## On the wire

MMS sits on the full stack of ISO layers, which looks heavy but is mostly a
fixed set of headers when the connection opens:

```text
TCP port 102
  └─ TPKT             packet boundaries
       └─ COTP             transport connection
            └─ Session, Presentation
                 └─ ACSE        opens and closes the association
                      └─ MMS         requests and answers, in ASN.1 BER
```

| Layer | Role | Package |
|---|---|---|
| TPKT, COTP | framing and transport | [go-tpkt](https://github.com/otfabric/go-tpkt), [go-cotp](https://github.com/otfabric/go-cotp) |
| TCP connection | dial and listen | `transport/iso` |
| Session to MMS | everything above, client and server | `mms` (module root) |

**ASN.1 BER** is the encoding: every element is a tag, a length and a value,
nested as needed.

## A typical exchange

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Server
    C->>S: COTP connection request
    S-->>C: COTP connection confirm
    C->>S: association request with MMS Initiate
    S-->>C: accepted: message size, calls in parallel, services
    C->>S: GetNameList: domains
    S-->>C: names
    C->>S: Read domain, variable
    S-->>C: value, or an access error
    S-->>C: InformationReport (no answer)
    C->>S: Conclude
    S-->>C: Conclude confirmed
```

- The opening messages travel together: one request carries the session,
  presentation, ACSE and MMS parts.
- Each request has an **invoke ID** and the answer repeats it, so several can
  be open at the same time, up to the number agreed at the start.

## Terms

| Term | Meaning |
|---|---|
| VMD | virtual manufacturing device: the server as MMS sees it |
| Association | the connection between client and server at the application level |
| Initiate | the first MMS message, which agrees limits and services |
| Invoke ID | the number that matches an answer to its request |
| Confirmed, unconfirmed | a service with an answer, and one without |
| PDU | one MMS message |
| Selector | a short address inside a layer: TSEL, SSEL and PSEL for transport, session and presentation |
| AP-title, AE-qualifier | the name of an application in ACSE |
| BER | basic encoding rules of ASN.1 |

## Security

MMS has little: ACSE can carry a password in clear text, and nothing is
encrypted. IEC 62351 defines TLS below it for the power industry. Without
that, anyone who reaches port 102 can read, and often write.
[SECURITY.md](SECURITY.md) has the settings of this library.

## What to read next

- [README.md](README.md): install, client and server
- [KNOWN_LIMITATIONS.md](KNOWN_LIMITATIONS.md): what is not implemented
- [COMPLIANCE.md](COMPLIANCE.md): the services, one by one
- [go-iec61850's introduction](https://github.com/otfabric/go-iec61850/blob/main/PROTOCOL.md): the usual application
- ISO 9506-1 and 9506-2, sold by ISO
