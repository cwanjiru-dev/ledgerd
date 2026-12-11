# Contributing to ledgerd

Thanks for your interest in improving ledgerd. This guide covers what a pull request needs in order to be merged.

## Before you start

- For anything larger than a small fix, open an issue first and describe the change. Changes to the HTTP API or the WAL format affect every deployment.
- Report security problems privately; see [SECURITY.md](SECURITY.md).

## Development loop

Requires Go 1.22 or newer. `golangci-lint` v2 is optional locally but runs in CI.

```sh
make ci     # gofmt check, go vet, build, race-enabled tests
make lint   # golangci-lint run ./...
make fuzz   # each fuzz target for FUZZTIME (default 30s)
```

## Ground rules

- **Correctness first.** The ledger must stay explainable after any crash, retry or I/O error. New state changes go through the journal before they are applied, and replay must rebuild identical state.
- **Standard library only.** Adding a dependency needs a strong reason, discussed in an issue first.
- **Errors are values.** Wrap with `%w`, expose sentinels or typed errors, and map them to stable problem codes in `httpapi`. Code below `httpapi` does not log.
- **Context first.** Every exported operation that can block takes a `context.Context` as its first argument.
- **Tests.**
  - New behaviour needs tests, including failure paths.
  - Concurrency changes must pass under `-race`.
  - Parsing changes should extend the matching fuzz target.
  - Bug fixes need a regression test that fails without the fix.

## WAL format changes

The on-disk format is a compatibility promise. A change to framing or record encoding must keep reading existing logs, or must ship with a migration path. Describe it in `CHANGELOG.md` under a clearly marked heading.

## Commit messages

Use `<package>: <imperative summary>` (for example `wal: …`, `ledger: …`, `httpapi: …`, `ci: …`, `docs: …`), keep the summary to 72 characters or fewer, and explain *why* in the body.

## Releasing

1. Move the *Unreleased* entries in `CHANGELOG.md` under a new version heading.
2. Tag with `git tag -a vX.Y.Z -m "ledgerd X.Y.Z"` and push the tag. The release workflow builds, checksums and publishes the binaries.
