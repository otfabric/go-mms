# Contributing to go-mms

## Development setup

- Go 1.26 or later (see [go.mod](go.mod)).
- [golangci-lint](https://golangci-lint.run/) and [govulncheck](https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck) for `make check`.
- Docker for the interop suite only.

```sh
git clone https://github.com/otfabric/go-mms.git
cd go-mms
make check
```

Run `make help` for the list of targets.

## Tests

- `make test`, `make test-race`: unit and end-to-end tests.
- `make test-noinline`: the self-recognition tests of `Close` built without inlining.
- `make coverage`: fails below `COVER_PKG_MIN` (default 90), per package and in total. Do not lower it.
- `make fuzz`: every fuzz target for `FUZZTIME` (default 15s). `make fuzz-ber` and `make fuzz-pdu` run the decoder targets only.
- `make chaos`: chaos and stress tests under the race detector.
- `make interop`, `make interop-all`: tests against independent stacks, see [INTEROP.md](INTEROP.md).
- Against the latest published go-mms (what the manual Self-interop workflow runs; not independent evidence, never required): `MMS_INTEROP_STACK=otfabric MMS_INTEROP_OTFABRIC_IMAGE=ghcr.io/otfabric/iec61850-interop-otfabric:latest make interop`.

Add a fuzz target for any new decoder of untrusted input.

## Submitting changes

1. Work on a branch and open a pull request against `main`. Pushing the branch runs no CI; the pull request runs `pr.yml`, and `OT Fabric Required Checks` must pass ([TESTING.md](TESTING.md#when-ci-runs)).
2. Add tests, including error paths.
3. Update the documents the change touches ([API.md](API.md), [ERRORS.md](ERRORS.md), [COMPLIANCE.md](COMPLIANCE.md), [KNOWN_LIMITATIONS.md](KNOWN_LIMITATIONS.md)) and add a section to [RELEASE.md](RELEASE.md) for user-visible changes.

Report security issues as described in [SECURITY.md](SECURITY.md), not in public issues.
