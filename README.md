# ledgerd

[![CI](https://github.com/cwanjiru-dev/ledgerd/actions/workflows/ci.yml/badge.svg)](https://github.com/cwanjiru-dev/ledgerd/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/cwanjiru-dev/ledgerd.svg)](https://pkg.go.dev/github.com/cwanjiru-dev/ledgerd)
[![License: MIT](https://img.shields.io/badge/license-MIT-green.svg)](LICENSE)

`ledgerd` is a small, deterministic **double-entry ledger service** with a
write-ahead log, idempotent transaction posting, and statement
reconciliation, exposed over a JSON HTTP API.

It is written in Go 1.22+ using only the standard library. Its design goal is
that the ledger is *boring under failure*. A crash, a retried request, a
full disk, or a slow fsync should never produce a balance that cannot be
explained.

- **Double-entry**: every transaction's postings sum to zero per currency.
- **Deterministic replay**: state is rebuilt from the journal exactly,
  including IDs, sequence numbers and timestamps.
- **Idempotent**: clients retry with an `Idempotency-Key`. A retry returns
  the original transaction, and a retry with a changed body is rejected.
- **Crash-safe log**: CRC-framed records, torn-tail recovery, and a refusal
  to start on mid-log corruption.
- **Fail-stop**: after a journal error of unknown durability, the ledger
  stops accepting writes instead of letting memory and disk diverge.
- **Reconciliation**: matches an external CSV statement against an account's
  ledger entries deterministically.

---

## Contents

- [Quick start](#quick-start)
- [API](#api)
- [Architecture](#architecture)
- [Correctness model](#correctness-model)
- [Design trade-offs](#design-trade-offs)
- [Development](#development)
- [Continuous integration](#continuous-integration)
- [Roadmap](#roadmap)
- [Contributing](#contributing)
- [License](#license)

---

## Quick start

```sh
make build
./bin/ledgerd -addr 127.0.0.1:8080 -data-dir ./data
```

```sh
B=http://127.0.0.1:8080
J='Content-Type: application/json'   # curl -d otherwise sends a form type, which is rejected
curl -s -XPOST $B/v1/accounts -H "$J" -d '{"id":"settlement","currency":"KES","allow_negative":true}'
curl -s -XPOST $B/v1/accounts -H "$J" -d '{"id":"merchant-42","currency":"KES"}'

curl -s -XPOST $B/v1/transactions -H "$J" \
  -H 'Idempotency-Key: payout-2026-12-11-001' \
  -d '{"reference":"MPESA-QX81","postings":[
        {"account":"settlement","amount":-150000},
        {"account":"merchant-42","amount":150000}]}'

curl -s $B/v1/accounts/merchant-42
# {"id":"merchant-42","currency":"KES","allow_negative":false,...,"balance":150000,"last_seq":1,"balance_display":"1500.00"}
```

Configuration flags (each also reads an environment variable):

| Flag | Env | Default | Meaning |
|---|---|---|---|
| `-addr` | `LEDGERD_ADDR` | `127.0.0.1:8080` | listen address |
| `-data-dir` | `LEDGERD_DATA_DIR` | `./data` | directory holding `ledger.wal` |
| `-sync` | `LEDGERD_SYNC` | `always` | `always` fsyncs every write; `never` is for tests only |
| `-log-level` | `LEDGERD_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `-request-timeout` | | `10s` | per-request deadline, propagated to the engine |
| `-shutdown-timeout` | | `15s` | grace period for in-flight requests on SIGTERM |
| `-max-body-bytes` | | `1048576` | JSON body cap |

A container image builds from the included `Dockerfile` (distroless,
non-root, data in `/data`).

---

## API

All amounts are **integers in the currency's minor unit** (cents for USD,
whole units for JPY). This is the same convention used by most payment APIs,
and it avoids decimal parsing ambiguity on the hot path. Responses that show
balances also include a formatted `*_display` string.

| Method & path | Purpose |
|---|---|
| `POST /v1/accounts` | Create an account (`201`), or no-op if identical (`200`) |
| `GET /v1/accounts/{id}` | Account with balance |
| `GET /v1/accounts/{id}/transactions?after=&limit=` | History, oldest first, cursor-paged |
| `POST /v1/transactions` | Post a balanced transaction (`Idempotency-Key` required) |
| `GET /v1/transactions/{id}` | One transaction |
| `POST /v1/accounts/{id}/reconcile?window_days=&from=&to=` | Reconcile a `text/csv` statement |
| `GET /healthz` | Liveness, always `200` while the process runs |
| `GET /readyz` | Readiness, `503` once the engine is fail-stopped |

### Sign convention

A posting adds `amount` to its account's balance: positive increases it,
negative decreases it. A transfer of 15.00 from A to B is
`[{A, -1500}, {B, +1500}]`. Accounts with `allow_negative: false` (the
default, intended for customer wallets) can never go below zero. Funding,
settlement and fee accounts set `allow_negative: true`.

### Idempotency

| Situation | Response |
|---|---|
| New key | `201 Created` |
| Same key, same body | `200 OK` + `Idempotent-Replayed: true`, original transaction |
| Same key, different body | `409` `idempotency_conflict` |

Keys are stored in the journal, so they survive restarts.

### Errors

Every error has the same shape and a stable `code`:

```json
{"error":{"code":"insufficient_funds","message":"...","field":"merchant-42"}}
```

| Status | `code` |
|---|---|
| 400 | `bad_request`, `invalid_argument`, `invalid_statement` (includes `line`) |
| 404 | `not_found` |
| 409 | `already_exists`, `idempotency_conflict` |
| 413 | `body_too_large` |
| 415 | `unsupported_media_type` |
| 422 | `unbalanced`, `insufficient_funds`, `overflow` |
| 503 | `unavailable` (fail-stopped), `canceled` |
| 504 | `timeout` |

Responses for 5xx errors never include internal error text. The detail is
logged with the request's `X-Request-ID`.

### Reconciliation

Upload a statement with the columns `external_id,date,amount,reference`, in
any order (extra columns are ignored). `amount` is a decimal in the account's
currency.

```sh
printf 'external_id,date,amount,reference\nbank-881,2026-12-11,1500.00,MPESA-QX81\nbank-882,2026-12-11,20.00,\n' |
  curl -s -XPOST "$B/v1/accounts/merchant-42/reconcile" -H 'Content-Type: text/csv' --data-binary @-
```

The report lists `matched` pairs (each with the `rule` that matched it and
the `day_delta`), plus `unmatched_statement`, `unmatched_ledger`, the
totals, `difference`, and `balanced`. Without explicit `from`/`to`, the
ledger side is limited to the statement's date range padded by
`window_days`, so older history is not reported as unmatched.

---

## Architecture

```
cmd/ledgerd            flags, signals, graceful shutdown, wiring
   │
internal/httpapi       routing (Go 1.22 ServeMux patterns), JSON, error → HTTP
   │                   mapping, request IDs, access logs, panic recovery,
   │                   per-request deadlines
   ├──────────────► internal/reconcile   pure, deterministic matching + CSV
   │
internal/ledger        the state machine: accounts, postings, idempotency,
   │                   balances, history; replays a Journal on Open
   │   Journal interface
internal/wal           CRC-framed append-only file, torn-tail recovery
internal/money         exact int64 minor units, overflow-checked, Parse/Format
internal/testutil      goroutine leak checker for tests
```

Dependencies point downward only. `ledger` depends on a `Journal`
interface, not on `wal`: tests use `MemoryJournal` or fault-injecting
journals, and production wires in `*wal.Log`. `reconcile` knows nothing about
the ledger. `httpapi` converts ledger entries into reconciliation input.

### Write path

```
Post(ctx, req)
  validate shape (no locks)            ──► 400 on failure
  writeMu.Lock()                        serialise writers
    check fail-stop flag
    idempotency lookup                  ──► replay or 409
    plan: resolve accounts, check sums, compute new balances (no mutation)
    journal.Append(record)              fsync; ctx honoured before the write starts
    mu.Lock(); apply; mu.Unlock()       the only time readers are blocked
  writeMu.Unlock()
```

Reads (`Account`, `History`, `Transaction`, `Entries`) take `mu.RLock()`
only, so **readers are never blocked behind disk latency**. A writer reads
state without `mu` during `plan`, which is safe because only writers mutate
state and `writeMu` excludes every other writer.

### WAL format

```
"LDGWAL01" | [len u32 BE][crc32c u32 BE][payload] | [len][crc][payload] | ...
```

On open:

- An incomplete final frame is a torn tail and is truncated.
- A complete final frame with a bad checksum is also treated as a torn tail,
  because some filesystems persist a file's size before its data.
- A bad checksum anywhere before the end, an oversized length, or a bad
  magic number is **corruption**: `ledgerd` refuses to start.

---

## Correctness model

These properties are enforced in code and checked by tests:

| Invariant | Where it is tested |
|---|---|
| Balances across all accounts sum to zero (per currency) | `TestConcurrentTransfersConserveFunds` (8 writers + 4 readers under `-race`) |
| Restricted accounts never go negative, even transiently to readers | same, readers assert on every observation |
| Replay reproduces identical state, ignoring the clock | `TestReplayReproducesStateExactly`, `TestReplayFromWALFile`, and the concurrent test replays its own history |
| One idempotency key ⇒ at most one transaction | `TestConcurrentRetriesWithSameKey`, `TestConcurrentClientsSameKey` (over real HTTP) |
| Rejected requests leave no trace | `TestPostRejections` checks the transaction count |
| A journal error of unknown durability stops writes permanently | `TestJournalFailureIsFailStop` |
| A context error before the write is *not* fatal | `TestCanceledAppendIsNotFatal`, `TestRequestTimeoutPropagatesToEngine` |
| Replayed records that violate invariants are rejected | `TestCorruptJournalIsRejected` |
| Timestamps are monotonic in sequence even if the clock steps back | `TestClockGoingBackwardsKeepsTimestampsMonotonic` |
| Reconciliation output is independent of input order; every item appears once | `TestDeterministicAndPartitioning` (50 random seeds) |
| No goroutine leaks across server start/stop | `testutil.CheckGoroutineLeaks` in integration and `cmd` tests |

Fuzz targets: `money.FuzzParse`, `money.FuzzParseFormatRoundTrip`,
`wal.FuzzOpen` (arbitrary bytes after the header must recover cleanly or
report `ErrCorrupt`, never panic), and `reconcile.FuzzParseCSV`.

---

## Design trade-offs

**Single writer, fsync per transaction.** Throughput is bounded by fsync
latency (roughly 1–10k tx/s on SSDs). In exchange, ordering is trivial,
replay is exact, and there is no batching state to get wrong. Group commit
would raise throughput a lot, and the `Journal` interface leaves room for it
(see the roadmap).

**Fail-stop on journal errors.** After a failed `write` or `fsync`, the
record may or may not be on disk, and on Linux a failed fsync cannot be
safely retried. Continuing would risk the in-memory state disagreeing with
what a restart replays. `ledgerd` stops accepting writes, keeps serving
reads, reports `503` on `/readyz`, and recovers on restart from whatever the
disk actually holds. Availability is traded for never acknowledging a
balance that might not exist.

**Whole state in memory.** Balances and history live in RAM and are rebuilt
on startup by replaying the full log. This is simple and fast to query. The
costs are memory proportional to history and startup time proportional to
log length. Snapshots and log compaction are the standard fix.

**Torn tail versus corruption.** A damaged length field in the *final*
frames looks like a torn write and is truncated. Mid-log damage that is
followed by valid data is fatal. This matches the recovery behaviour of
LevelDB and etcd. The alternative, refusing to start after every crash, is
worse operationally.

**Integer minor units on the wire.** These are unambiguous and fast, at the
cost of clients needing to know each currency's exponent. The currency
registry is closed: an unknown code is an error, not a guess.

**Idempotency fingerprint is order-sensitive.** Reordering postings counts
as a different request. Canonicalising would hide client bugs, and clients
retry byte-identical requests in practice.

**Greedy reconciliation.** The amount/date pass is greedy in (date, ID)
order, not an optimal bipartite matching. It is deterministic, `O(n·k)`,
and easy to explain to an operator. An optimal assignment would
occasionally pair one extra line, at the cost of explainability.

**No external dependencies.** This includes the leak checker, which counts
goroutines rather than matching stacks like `goleak` does. It is adequate
because those tests own every goroutine they start, and it keeps `go.mod`
empty.

---

## Development

Requires Go 1.22 or newer. Optional: `golangci-lint` v2.

```sh
make ci          # fmt-check + vet + build + race tests (what CI's test job runs)
make race        # go test -race -count=1 -shuffle=on ./...
make cover       # race tests with a coverage summary
make lint        # golangci-lint run ./...
make fuzz        # each fuzz target for FUZZTIME (default 30s)
make fuzz FUZZTIME=5m
make run         # build and serve on 127.0.0.1:8080 with ./data
scripts/build-release.sh v0.2.0   # dry-run the release archives into dist/
```

The test suite runs in a few seconds and is race-clean. Statement coverage
is about 88% overall.

Conventions:

- Errors are wrapped with `%w`. Callers branch with `errors.Is` on
  package sentinels (`ledger.ErrNotFound`, `wal.ErrCorrupt`, ...) and
  `errors.As` on typed errors (`*ledger.ValidationError`,
  `*ledger.InsufficientFundsError`, `*reconcile.ParseError`).
- Every exported operation that can block takes a `context.Context` first.
- Code below `httpapi` does not log. The ledger's clock is injected through
  `ledger.Options.Clock` (it defaults to `time.Now`) and is never read on
  replay.

---

## Continuous integration

`.github/workflows/ci.yml` runs on pushes to `main` and on pull requests:

| Job | Steps |
|---|---|
| `test` (Go 1.22.x and stable) | `go mod tidy` diff check, `gofmt -s`, `go vet`, `go build`, `go test -race -shuffle=on` with coverage |
| `fuzz` | each fuzz target for 20s; failing inputs are uploaded as artifacts |
| `lint` | `golangci-lint` v2.6 with `.golangci.yml` (staticcheck, errorlint, gosec, revive, …) |
| `build` | `CGO_ENABLED=0` binaries for linux/amd64, linux/arm64, darwin/arm64, windows/amd64, plus a binary smoke test |
| `docker` | builds the distroless image from `Dockerfile` and runs `-version` inside it |

Pushing a `vX.Y.Z` tag runs `.github/workflows/release.yml`. It runs the tests, then `scripts/build-release.sh` builds archives for Linux, macOS and Windows (amd64 and arm64), writes `SHA256SUMS`, and publishes a GitHub release with notes taken from `CHANGELOG.md`. Dependabot keeps Go modules, GitHub Actions and the Docker base images up to date.

---

## Roadmap

Each item is a natural next change that fits the current boundaries:

- **Group commit** in `wal`: coalesce concurrent appends into one fsync.
  This requires decoupling the engine's apply order from its append order.
- **Snapshots + log compaction** to bound startup time.
- **Holds/authorisations** (two-phase transfers) as a new record kind.
- **Prometheus metrics** (`/metrics`): fsync latency, posts/s, fail-stop
  state.
- **Reversals** as first-class linked transactions rather than ad-hoc
  opposite postings.
- **Streaming reconciliation** for statements that exceed memory.

---

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) and the [code of conduct](CODE_OF_CONDUCT.md). Report security problems privately as described in [SECURITY.md](SECURITY.md). Release notes are in [CHANGELOG.md](CHANGELOG.md).

## License

MIT. See [LICENSE](LICENSE).
