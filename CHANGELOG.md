# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[Semantic Versioning](https://semver.org/). Before 1.0, minor versions may
change the HTTP API or the WAL format.

## [Unreleased]

### Added
- MIT licence, contributing guide, security policy, code of conduct, issue and pull request templates.
- Release workflow: tagging `vX.Y.Z` publishes binaries for Linux, macOS and Windows with SHA-256 checksums.
- Docker image build in CI, plus a `.dockerignore`.
- Dependabot updates for Go modules, GitHub Actions and the Docker base images.
- Tests for the currency registry, error messages and WAL sync/close paths, and runnable `money` examples.

## [0.1.0] - 2026-12-11

### Added
- `money`: exact fixed-point amounts in minor units with overflow-checked arithmetic and a currency registry.
- `wal`: CRC-32C framed append-only log with torn-tail truncation and refusal to open on mid-log corruption.
- `ledger`: deterministic double-entry engine that journals before applying, idempotency keys with body fingerprints, and fail-stop on journal errors of unknown durability.
- `reconcile`: deterministic two-pass statement matching and line/column-aware CSV parsing.
- `httpapi`: JSON API on Go 1.22 routing patterns with typed error mapping, request IDs, access logging and panic recovery.
- `cmd/ledgerd`: server binary with `LEDGERD_*` environment fallbacks and graceful shutdown.
- CI: race-enabled tests on Go 1.22 and stable, fuzz smoke tests, golangci-lint and cross-platform builds.

### Fixed
- Reconciliation returned `null` instead of `[]` for empty result lists.

[Unreleased]: https://github.com/cwanjiru-dev/ledgerd/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/cwanjiru-dev/ledgerd/releases/tag/v0.1.0
