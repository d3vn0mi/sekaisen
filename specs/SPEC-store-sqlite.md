# Spec: store-sqlite — V1

Solution status: mandatory

Adds a SQLite 3 implementation of [`SPEC-store.md`](SPEC-store.md) alongside
[`SPEC-store-pg.md`](SPEC-store-pg.md), backed by pure-Go `modernc.org/sqlite`. `store/pgstore`
stays unchanged; hosts, the CLI and `sekaisen-mcp` choose between PostgreSQL and SQLite.

## Objective

A persistent single-file store that runs with zero external database server and zero CGo, for
single-host deployments, local development, `sekaisen-mcp`, and `sekaisen runs`/`status`.
Everything `store` promises holds as it does in `memstore` and `pgstore`: complete orders,
compare-and-set, byte-exact JSON and caller strings, millisecond UTC times, rollback on error or
panic, and crash-safe restart recovery without starting any turn twice.

PostgreSQL remains the multi-host / concurrent-writer store with schema isolation, table-level
role grants and `NOTIFY`; SQLite serves single-host deployments where one file per program is
enough.

A host that embeds `sqlitestore.Open` creates a SQLite store, and so does `sekaisen serve` with
`store.dsn: "sqlite:<path>"` since [issue #15](https://github.com/d3vn0mi/sekaisen/issues/15)
(an absolute path; `store.schema` is refused).

The file has no grants: under SQLite, an agent with a shell or file-write tool has full write access
to all engine state, including gates and limits.

## Tech Stack

- Go `1.26.0` floor (matching `go.mod`).
- `database/sql` with `modernc.org/sqlite` (pure Go, no CGo, cross-compiles cleanly with
  goreleaser, tests run without Docker).
- No changes to `store/pgstore` or its dependencies.

## Commands

```text
Build:        go build ./...
Test:         go test -race ./...
Focused:      go test -race -v ./store/sqlitestore/... ./internal/storedsn/... ./cli/... ./cmd/sekaisen-mcp/...
Conformance:  go test -race ./conformance/...
Lint:         test -z "$(gofmt -l .)" && go vet ./... && golangci-lint run
Coverage:     go test -coverprofile=cover.out ./... && git diff -U0 main...HEAD -- '*.go' | go run ./internal/covergate -profile cover.out -min 80
Vuln:         go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
```

## Project Structure

```text
store/sqlitestore/                SQLite 3 implementation of store.Store and store.Tx
  migrations/0001_init.sql        embedded initial schema (includes reserved_until)
  sqlitestore.go                  Options, Open, Attach, Inspect, Close, WAL & busy retry
  migrate.go                      embedded migration loader and runner
  perms_unix.go, perms_other.go   owner, mode and symlink checks (Unix only)
  tx.go                           InTx, sqliteTx, error mapping, query/exec helpers
  scan.go                         argument and scan helpers (BLOB, JSON, UTC ms)
  runs.go                         definitions, briefs, runs
  stageruns.go                    stage runs, ClaimStageRun, aggregates
  listings.go                     ListStageRuns, ListDispatchable, ListWorking, ListLaneHolders, ListReserved, LockDispatch, InFlightTurnIDs
  gates_limits.go                 PutGate, Gate, Limits, PutLimit, ClearLimit
  transitions.go                  AppendTransition, Transitions, LastTransition, CountTransitions
  *_test.go                       contract, open/migrate, attach/inspect, values, concurrency, multi-engine, kill-and-restart tests
internal/storedsn/                parses --store to distinguish sqlite: paths from PostgreSQL DSNs
cli/store.go, cli/cli.go          routes sqlite: --store values to sqlitestore.Inspect
cmd/sekaisen-mcp/main.go          routes sqlite: --store values to sqlitestore.Attach
```

## Interface

### `store/sqlitestore`

```go
package sqlitestore // github.com/d3vn0mi/sekaisen/store/sqlitestore

// Options configures Open, Attach and Inspect.
type Options struct {
	// Harness names the harness instance the engines on this file dispatch through,
	// such as "openclaw@host-a". Required by Open and Attach (1 to 64 characters of
	// [A-Za-z0-9_.@:-]); ignored by Inspect. Open records it on a new file and refuses
	// a later Open or Attach with another name.
	Harness string

	// BusyTimeout bounds how long SQLite waits on a write lock before returning
	// SQLITE_BUSY. InTx asks again for up to six such waits, then returns
	// store.ErrConflict. Zero defaults to 5s; negative is refused.
	BusyTimeout time.Duration
}

// Open opens or creates the SQLite file at path (or ":memory:"), switches file-backed
// databases to WAL with synchronous=FULL, applies embedded migrations in one IMMEDIATE
// transaction, checks or records the harness name, and returns the store. Refuses an
// empty path, a malformed harness, a negative BusyTimeout, a file written by a newer
// sekaisen, and a file bound to another harness.
func Open(ctx context.Context, path string, o Options) (*Store, error)

// Attach opens an existing SQLite file for a process that only commits completions or
// reads (mode=rw): it never creates the file or migrates it, refuses ":memory:", a
// missing file, a schema version other than this build's, and another harness name.
func Attach(ctx context.Context, path string, o Options) (*Store, error)

// Inspect opens an existing SQLite file read-only (mode=ro, PRAGMA query_only = ON)
// for operator tools: it checks what Attach checks except the harness name, and every
// transaction runs as a read-only WAL snapshot (BEGIN DEFERRED), so one InTx reads one
// snapshot and any write fails.
func Inspect(ctx context.Context, path string, o Options) (*Store, error)

func (s *Store) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error
func (s *Store) Close() error // closes the owned *sql.DB; idempotent; later InTx calls fail
```

`*Store` satisfies `store.Store`. `sqlitestore` imports `store` from the module and
`modernc.org/sqlite` (plus the standard library). Unlike `pgstore`, `sqlitestore` owns its
`*sql.DB` and closes it in `Close()`, and exposes no `Channel()` method.

On Unix, `Open`, `Attach` and `Inspect` refuse a store file, `-wal` or `-shm` that is a symbolic
link, owned by another user, or open to group or others. All three refuse a versioned database that
records no harness, such as one written by the TypeScript build. `Inspect` needs to write in the
file's directory when no other process has the store open (SQLite's `-shm`).

### Store selection in `cli` and `cmd/sekaisen-mcp`

Both binaries keep `--store` as the single store locator and select SQLite by an explicit
scheme prefix parsed in `internal/storedsn`:

- `sqlite:<path>` or `sqlite://<path>` selects SQLite (for example `sqlite:./state.db`,
  `sqlite:/var/lib/sekaisen/state.db`, `sqlite:///var/lib/sekaisen/state.db`). An empty path
  after the prefix or `:memory:` is refused as a usage error (exit 2).
- Any other `--store` value continues to go to PostgreSQL unchanged (including `pgdsn.HasPassword`
  and `pgdsn.ErrUnreadable`), so a typo'd PostgreSQL DSN is never misread as a SQLite file path
  and never echoed in errors.

Flag rules when `--store` selects SQLite:

- **`sekaisen runs` / `sekaisen status`** (`cli`): `--schema` and `--owner` are PostgreSQL-only;
  passing either explicitly, even empty, with a `sqlite:` store is a usage error (exit 2). Opens via
  `sqlitestore.Inspect` with `openTimeout` (30 s). Error lines use `<path>: error store <msg>`
  (matching the TypeScript reference; a SQLite path carries no credentials).
- **`sekaisen-mcp`** (`cmd/sekaisen-mcp`): `--harness` stays required; `--schema` and `--owner`
  are refused (exit 2) for SQLite and remain required for PostgreSQL. `PGPASSWORD` is checked
  only for PostgreSQL. Opens via `sqlitestore.Attach` with `attachTimeout` (30 s).

## Schema

Eight tables matching `SPEC-store.md` and `SPEC-store-pg.md`, with no foreign keys:

- **`meta`:** `key TEXT PRIMARY KEY, value TEXT NOT NULL` (`schema_version`, `engine_version`,
  `harness`).
- **`definitions`:** `pipeline_id TEXT NOT NULL, hash TEXT NOT NULL, version INTEGER NOT NULL,
  source BLOB NOT NULL, loaded_at INTEGER NOT NULL, PRIMARY KEY (pipeline_id, hash)`.
- **`briefs`:** `pipeline_id TEXT NOT NULL, hash TEXT NOT NULL, name BLOB NOT NULL, bytes BLOB
  NOT NULL, PRIMARY KEY (pipeline_id, hash, name)`.
- **`runs`:** `id TEXT PRIMARY KEY`, `inputs BLOB`, engine strings `TEXT`, times `INTEGER`,
  `version INTEGER NOT NULL`.
- **`stage_runs`:** `insert_seq INTEGER PRIMARY KEY AUTOINCREMENT` and `id TEXT NOT NULL UNIQUE`.
  Using an explicit `INTEGER PRIMARY KEY AUTOINCREMENT` for `insert_seq` makes it strictly
  monotonic across rollbacks and immune to `VACUUM` rowid renumbering, while `id` stays unique
  and byte-ordered. Includes `reserved_until INTEGER` in `0001_init.sql`.
- **`transitions`:** `id INTEGER PRIMARY KEY AUTOINCREMENT`, engine strings `TEXT`, `actor BLOB
  NOT NULL`, `at INTEGER NOT NULL`, `detail BLOB`.
- **`gates`:** `stage_run_id TEXT PRIMARY KEY`, `kind TEXT NOT NULL`, caller text `BLOB`,
  `outcomes BLOB`, times `INTEGER`, `poll_failures INTEGER NOT NULL`.
- **`limits`:** `scope TEXT NOT NULL, key_hash BLOB NOT NULL, key BLOB NOT NULL, paused_until
  INTEGER NOT NULL, reason BLOB, set_at INTEGER NOT NULL, PRIMARY KEY (scope, key_hash)`.
  `key_hash` is `sha256(key)` so arbitrarily long limit keys stay compact in the primary index
  while `ORDER BY scope, key` orders by raw bytes of `key`.

Column representation rules:

- **Caller-supplied text** (`adapter_run_id`, `session_key`, `start_error`, `runtime_provider`,
  `runtime_model`, `progress_note`, `wait_reason`, `abort_run_id`, `actor`, `waiting_on`,
  `resolved_by`, `prompt`, `poll_error`, `limits.key`, `limits.reason`, `briefs.name`) is stored
  as `BLOB` so NUL bytes and WTF-8 lone surrogates round-trip byte for byte and compare by bytes.
  Empty `[]byte{}` vs `NULL` keeps empty `Gate.Prompt` (`&""`) distinct from `nil`, and empty
  `Runtime` distinct from `nil`.
- **Engine-owned identifiers** (`id`, `run_id`, `stage`, `idempotency_key`, `state`, `outcome`,
  `ending`, `token_hash`, `pipeline_id`, `hash`, `event`, `scope`, `kind`) are `TEXT` (SQLite's
  default `BINARY` collation compares by bytes, matching PostgreSQL `COLLATE "C"`). Run and
  stage-run IDs longer than `store.MaxIDBytes` (1,024 bytes) are refused at insert, naming the
  length.
- **JSON values** (`runs.inputs`, `stage_runs.fields`, `transitions.detail`, `gates.outcomes`)
  are stored as `BLOB` and never re-encoded, preserving whitespace, duplicate keys, key order
  and non-ASCII bytes.
- **Times** are `INTEGER` UTC Unix milliseconds (`t.UTC().UnixMilli()` ↔ `time.UnixMilli(v).UTC()`).
  Zero `time.Time` maps to `NULL`; `time.UnixMilli(0)` (1970-01-01T00:00:00Z) is non-zero and
  maps to `0` (`sql.NullInt64{Int64: 0, Valid: true}`).
- **Indexes** cover every listing in the `SPEC-store.md` Order table (`runs_queue`, `runs_recent`,
  `runs_status`, `runs_pipeline`, `stage_runs_idempotency_key` unique, `stage_runs_run_stage`,
  `stage_runs_run_created`, `stage_runs_created`, `stage_runs_state`, `stage_runs_token_hash`,
  `stage_runs_wake_at`, `stage_runs_abort_next_at`, `stage_runs_observed_at`,
  `transitions_run`, `transitions_stage_event`). SQLite sorts `NULL` first in ascending order, so
  `stage_runs_observed_at` needs no `NULLS FIRST` clause.

## Migrations

Embedded SQL files `migrations/0001_*.sql` onwards, applied in ascending version order; a shipped
file is never edited.

- On file-backed `Open`, `PRAGMA journal_mode = WAL` runs inside a busy-retry backoff loop
  (`retryWhileBusy`, bounded by `BusyTimeout`), because SQLite's own `busy_timeout` does not
  cover the initial journal-mode transition when two processes open a new file simultaneously.
- Migrations run inside a single `BEGIN IMMEDIATE` transaction that reads `meta.schema_version`,
  refuses a version newer than this build, checks or writes `meta.harness`, applies missing
  migrations, and records `schema_version` and `engine_version`. Several concurrent `Open` calls
  (goroutines or processes) end with the schema applied once.

## Transactions, Concurrency and Errors

- **Connection pool:** Each `*Store` configures `SetMaxOpenConns(1)` and `SetMaxIdleConns(1)` so
  all in-process transactions serialize cleanly on one connection and per-connection pragmas
  (`busy_timeout`, `synchronous`, `query_only`) apply consistently (via URI `_pragma` parameters
  so even a reconnected connection keeps them). Multi-process concurrency (`engine`,
  `sekaisen-mcp`, `cli`, or two local engines) runs through SQLite WAL mode across processes.
- **Transaction mode:** `Open` and `Attach` start write-capable transactions with `BEGIN
  IMMEDIATE` (preventing read-to-write upgrade deadlocks where SQLite returns `SQLITE_BUSY`
  immediately without consulting `busy_timeout`). `Inspect` starts transactions with `BEGIN
  DEFERRED` on a `mode=ro` + `PRAGMA query_only = ON` connection, giving each `InTx` one
  consistent WAL snapshot where any write fails.
- **Waiting for the lock:** SQLite's busy handler is not fair, so `InTx` retries `BEGIN` for up to
  six `BusyTimeout`s; the body has not run yet, so the retry is safe.
- **Tainted transactions:** Unlike PostgreSQL, SQLite permits further statements in a transaction
  after one statement fails. `sqliteTx` records the first statement error (`failed` flag) and
  refuses every subsequent call in that transaction, matching `SPEC-store.md` and `pgstore`.
- **Compare-and-set:** Reads identity columns first (`ErrImmutable` checked before `Version`),
  then `UPDATE ... WHERE id = ? AND version = ?`; zero rows affected returns `false`.
- **Dispatch lock and claims:** Because SQLite serializes write transactions globally under
  `BEGIN IMMEDIATE`, `LockDispatch` is a no-op (as `SPEC-store.md` allows for serialized stores)
  and `ClaimStageRun` performs a normal `SELECT` inside the write transaction. Trade-off: unlike
  `pgstore`'s row-level `FOR UPDATE SKIP LOCKED`, a second engine contending on the same SQLite
  file waits rather than skipping the row, and receives `store.ErrConflict` if the wait above
  expires.
- **Limits:** `PutLimit` uses `INSERT INTO limits ... ON CONFLICT (scope, key_hash) DO UPDATE`
  with `CASE WHEN excluded.paused_until > limits.paused_until ...` so pauses never shorten and
  ties keep the stored row.
- **Error mapping:**

  | SQLite | Returned |
  |---|---|
  | `SQLITE_CONSTRAINT_UNIQUE` (2067), `SQLITE_CONSTRAINT_PRIMARYKEY` (1555) | `store.ErrDuplicate` |
  | `SQLITE_BUSY` (primary code 5), `SQLITE_LOCKED` (primary code 6) | `store.ErrConflict` from `InTx`, after rollback |
  | `sql.ErrTxDone`, any call after `InTx` returned | `store.ErrTxDone` |
  | `ctx.Err() != nil` | `ctx.Err()` |
  | anything else | wrapped with `%w`, naming the operation |

## Code Style

Matches the repository's Go conventions (`gofmt`, `go vet`, `.golangci.yml` including `errorlint`,
`gosec`, `revive`, `nolintlint`, exported doc comments, errors wrapped with `%w`):

```go
// fail maps a SQLite driver error from op to the store contract error and marks
// the transaction failed so no later statement can commit partial state.
func (tx *sqliteTx) fail(ctx context.Context, op string, err error) error {
	tx.failed.Store(true)
	if code, ok := sqliteCode(err); ok {
		switch {
		case code == sqlitelib.SQLITE_CONSTRAINT_UNIQUE || code == sqlitelib.SQLITE_CONSTRAINT_PRIMARYKEY:
			return fmt.Errorf("%w: %s: %w", store.ErrDuplicate, op, err)
		case code&0xff == sqlitelib.SQLITE_BUSY || code&0xff == sqlitelib.SQLITE_LOCKED:
			tx.conflict.Store(true)
		}
	}
	switch {
	case errors.Is(err, sql.ErrTxDone):
		return store.ErrTxDone
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return fmt.Errorf("sqlitestore: %s: %w", op, err)
}
```

## Testing Strategy

All SQLite tests run with no Docker and no network under `go test -race ./...`:

1. **Contract suite:** `storetest.Run` against `sqlitestore` in both file-backed (`t.TempDir()`)
   and `:memory:` modes.
2. **Lifecycle & migration tests:** `Open` (new file, reopen, concurrent `Open` from goroutines
   and child processes, newer schema refused, harness mismatch naming both, invalid harness /
   empty path / negative `BusyTimeout`), `Attach` (missing file refused, `:memory:` refused,
   older/newer schema refused, harness mismatch refused, never migrates), `Inspect` (missing file
   refused, `:memory:` refused, older/newer schema refused, ignores harness, read-only snapshot
   isolation, write rejected with read-only error), multi-step migration via `openWith`.
3. **Value & SQLite-specific tests:** NUL bytes, WTF-8 lone surrogates, non-UTF-8 briefs, exact
   JSON byte preservation (whitespace, duplicate keys, key order, non-ASCII), epoch `0` vs zero
   `time.Time{}`, `ProgressSeq` 0 stored as `NULL`, `VACUUM` preserving `insert_seq`, tainted
   transaction refusing follow-up calls after error, `SQLITE_BUSY` mapping to `store.ErrConflict`
   when a second connection holds an `IMMEDIATE` lock past six `BusyTimeout`s, and a read that
   succeeds while the lock is held past one.
4. **Multi-engine test:** Two engines on one SQLite file sharing a fake harness run 20 pipelines
   (6 under `-race`; agent, gate, retry stages) concurrently; every run completes, no turn key is
   started twice, one stage run per attempt.
5. **Kill-and-restart test:** Child-process `SIGKILL` tests mirroring `store/pgstore/restart_test.go`
   at the 5 crash points (after dispatch commit before harness, after harness accepts before
   recorded, while running with known turn, while running with lost turn, and mid-transaction
   before commit verifying nothing persisted).
6. **CLI & MCP end-to-end tests:**
   - `internal/storedsn` unit tests covering `sqlite:`, `sqlite://`, empty path, `:memory:`, and
     PostgreSQL URLs / libpq strings.
   - `cli` end-to-end test building `cmd/sekaisen` and running `runs` and `status` against a
     SQLite file written by a dispatching engine (matching memstore/golden output), plus refusal
     of `--schema` / `--owner` with `sqlite:`.
   - `cmd/sekaisen-mcp` end-to-end test building the binary and completing a turn over stdio
     against a SQLite file opened by a dispatching engine, plus flag validation (`--schema` /
     `--owner` refused for `sqlite:`, `--harness` required).

## Boundaries

- **Always:** Run `gofmt`, `go vet`, `golangci-lint`, `go test -race ./...`, `conformance`,
  changed-line coverage check (≥80%), and `govulncheck ./...` before finishing. Keep
  `store/pgstore`, `docs/format.md`, `schema/format-1.json`, and `conformance/cases/` unchanged.
  Write conventional commits with no AI/tool attribution.
- **Ask first:** Changing `store.Store` / `store.Tx` signatures, changing PostgreSQL CLI/MCP
  behavior or flags, adding any runtime dependency beyond `modernc.org/sqlite`, or modifying
  `CONSTRAINTS.md` thresholds.
- **Never:** Weaken `CONSTRAINTS.md`, add `//nolint` without a specific linter and reason, leave
  unimplemented stubs, or weaken/skip existing Postgres or golden tests.

## Success Criteria

- `storetest.Run` passes against `sqlitestore` (file-backed and `:memory:`) with `-race`.
- All SQLite lifecycle, value, concurrency, multi-engine, and 5-point `SIGKILL` restart tests
  pass with `-race` and zero Docker dependency.
- `sekaisen runs`, `sekaisen status`, and `sekaisen-mcp` work end-to-end against both
  PostgreSQL (unchanged) and `sqlite:<path>`, with existing golden tests and conformance 13/13
  passing unchanged.
- `go.mod` keeps `go 1.26.0`; `modernc.org/sqlite` is the only new direct dependency.
- `CONSTRAINTS.md` bar holds: `gofmt`, `go vet`, `golangci-lint`, `go test -race ./...`,
  changed-line coverage ≥ 80%, and `govulncheck ./...` all pass.

## Out of Scope (Deferred)

- **Postgres ↔ SQLite data migration tool** — separate operator utility once both stores exist.
  Since taken up by [copy-store](SPEC-copy-store.md).
- **Live event streaming on SQLite** — SQLite has no `LISTEN`/`NOTIFY`; a future event-stream
  design will choose between polling and an in-process bus. Since taken up by
  [status --follow](SPEC-status-follow.md), which polls.
- **Importing legacy TypeScript SQLite databases** — TypeScript schema (`src/store/migrations.ts`)
  differs in column names and lacks `harness`/`version`/`reserved_until`; deferred to an
  explicit import command if ever needed.
- **Distributed/replicated SQLite** (Litestream, rqlite, libSQL) — multi-host deployments use
  `store/pgstore`.
- **Removing PostgreSQL support** — both stores coexist.

## Decisions

1. **Pure-Go `modernc.org/sqlite` ([confirmed in review](https://github.com/d3vn0mi/sekaisen/pull/14#pullrequestreview-6317190880)).** Keeps `CGO_ENABLED=0` cross-compilation
   and zero external toolchain requirements.
2. **Explicit `sqlite:` / `sqlite://` prefix on `--store` rather than auto-detecting file paths.**
   Auto-detection would treat malformed PostgreSQL DSNs (which may hold credentials) as SQLite
   file paths and break existing `ErrUnreadable` guarantees in `cli` and `sekaisen-mcp`.
3. **`insert_seq INTEGER PRIMARY KEY AUTOINCREMENT` with `id TEXT NOT NULL UNIQUE` on
   `stage_runs`.** Avoids SQLite's `VACUUM` renumbering of implicit `rowid`s while keeping
   `insert_seq` monotonic and immutable.
4. **No agent boundary under `sekaisen-mcp` on SQLite
   ([accepted in review](https://github.com/d3vn0mi/sekaisen/pull/14#pullrequestreview-6317190880)).**
   PostgreSQL enforces table-level grants so an agent-facing role cannot write `gates`, `limits`,
   `definitions` or `meta`, and cannot `DELETE`. The SQLite file has no grants: under SQLite, an
   agent with a shell or file-write tool has full write access to all engine state, including gates
   and limits. Hosts that need the boundary use PostgreSQL.
5. **CLI `--help` usage text ([reviewed](https://github.com/d3vn0mi/sekaisen/pull/14#pullrequestreview-6317190880)).** Update `--store <dsn>` to
   `--store <dsn|sqlite:path>` in `cli/cli.go`, `cli/runs.go`, `cli/status.go`, and
   `goStoreUsage` in `cli/golden_test.go`, so SQLite is discoverable in `--help` while keeping
   all TypeScript golden comparisons intact.
6. **CLI error prefix for SQLite ([reviewed](https://github.com/d3vn0mi/sekaisen/pull/14#pullrequestreview-6317190880)).** Use `<path>: error store <msg>`,
   matching the TypeScript reference (a SQLite file path carries no credentials). PostgreSQL
   keeps `<schema>: error store <msg>`.
