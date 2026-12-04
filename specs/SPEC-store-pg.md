# Spec: store-pg — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 3. Implements the interface of
[`SPEC-store.md`](SPEC-store.md) on PostgreSQL; the TypeScript reference has no counterpart (its store
is SQLite), so the contract suite, not a golden, is what it is checked against.

## Objective

A persistent store several engine processes can share. Everything `store` promises holds as it
does in memory: complete orders, compare-and-set, byte-exact values, millisecond times, rollback on
error or panic. In addition, a row another engine has claimed is skipped rather than waited for,
every transition wakes listeners on commit, and an engine killed at any point and started again
finishes its runs without starting any turn twice.

## Interface

```go
package pgstore // github.com/d3vn0mi/sekaisen/store/pgstore

// Open checks the server, creates or migrates the schema, and returns the store. The pool stays
// the host's: Close does not close it. Open refuses a database whose encoding is not UTF8, a schema or table owned by a role
// the current user is not a member of, a
// server older than PostgreSQL 15, a schema written by a newer sekaisen, and a schema bound to
// another harness.
func Open(ctx context.Context, pool *pgxpool.Pool, o Options) (*Store, error)

type Options struct {
	// Schema holds sekaisen's tables; default "sekaisen". It must match [a-z_][a-z0-9_]{0,50} and
	// not start with pg_:
	// with the "_transitions" suffix the channel name fits PostgreSQL's 63 bytes.
	Schema string
	// Harness names the harness instance the engines on this schema dispatch through, such as
	// "openclaw@host-a". Required; 1 to 64 characters of [A-Za-z0-9_.@:-]. The first Open
	// records it; a later Open with another name is refused.
	Harness string
	// Owner is the role that owns the schema; required by Attach, ignored by Open. A role that
	// only commits completions needs USAGE on the schema, SELECT on its tables, and INSERT and
	// UPDATE on stage_runs, runs and transitions; nothing else.
	Owner string
}

// Channel is the NOTIFY channel of the schema: "<schema>_transitions".
// Attach opens an existing schema for a process that only commits completions or reads: it never
// creates or migrates, refuses a schema version other than its own and another harness name, and
// checks the schema's owner against o.Owner instead of the current role, and waits for a
// migration in progress (a shared lock on Open's key) (build step 5).
func Attach(ctx context.Context, pool *pgxpool.Pool, o Options) (*Store, error)

// Inspect opens an existing schema read-only, for an operator's tool: it checks what Attach checks
// except the harness name, checks the owner against o.Owner when it is set and otherwise as Open
// does, and every transaction of the returned store is REPEATABLE READ READ ONLY, so one InTx reads
// one snapshot and any write fails (SQLSTATE 25006). The role needs USAGE on the schema and SELECT on
// its tables; nothing else (build step 6, `SPEC-cli.md`).
func Inspect(ctx context.Context, pool *pgxpool.Pool, o Options) (*Store, error)

func (s *Store) Channel() string

func (s *Store) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error
func (s *Store) Close() error // later InTx calls return an error; idempotent
```

`*Store` satisfies `store.Store`. `pgstore` imports `store` and `format` from the module, and
`pgx/v5`.

## Schema

- **Every statement names its tables with the schema** (a quoted identifier), never through
  `search_path`, so a pooled connection is never changed for the host's other users.
- **Tables:** `meta` (schema version, engine version, harness name), `definitions` (`source bytea`), `briefs` (one
  row per brief: definition, `name bytea`, `bytes bytea`), `runs`, `stage_runs`, `transitions`, `gates`,
  `limits`. Columns follow the row types of `SPEC-store.md`, one column per field.
- **Values:** inputs, fields, details, and a gate's outcomes are `json` columns,
  which PostgreSQL keeps byte for byte; never `jsonb`. The UTF8 check at `Open` is what makes
  `json` safe for non-ASCII text. Briefs and sources are `bytea`, since a brief need not be UTF-8.
- **Times** are `timestamptz`. A zero `time.Time` is NULL; in a column the engine always sets
  (created, loaded, set, at) it is refused, as a malformed row. Every time read is returned in UTC,
  whatever the session's `TimeZone`.
- **Strings:** a string the engine or the validated definition produces (ids, pipeline and stage
  names, states, events, outcomes, endings, hashes, idempotency keys) is a `text` column; one that
  orders a listing is `COLLATE "C"`. Every other string, text a harness, an agent, a host function
  or a caller supplies (adapter run ids, session keys, start, poll and abort errors, wait reasons,
  progress notes, actors, gate waiting-on, resolved-by and prompt, the runtime's provider and model,
  limit keys and reasons), is a
  `bytea` column: PostgreSQL `text` refuses NUL bytes and the lone surrogates the JavaScript-
  compatible decoder keeps in a Go string (WTF-8), and a refused write would fail the same
  dispatch or completion on every tick. `bytea` orders by bytes, as the Order table requires. A
  host's `NewID` must return UTF-8 without NUL; another id is refused at insert.
- **Ids.** `insert_seq` and a transition's `id` come from identity columns. They increase in the
  order rows are inserted, may have gaps (a rolled-back insert spends a number), and are **not**
  in commit order across concurrent transactions. Within one run's history read after commit,
  `Transitions` is complete and ordered by `id`. A reader that follows the log by "id greater than
  the last I saw" can miss a late commit; the event stream that will need this is deferred, and
  documents its own rule.
- **No foreign keys**, as the contract allows: a store shared by several engines must not
  serialise inserts on parent rows.
- **Indexes** serve each listing in the order table of `SPEC-store.md` and each lookup (`token_hash`,
  `idempotency_key` unique, run and stage, `wake_at`, `abort_next_at`, `observed_at`).

## Migrations

Embedded SQL files, `migrations/0001_*.sql` onwards (`0002` adds `stage_runs.reserved_until`,
build step 4; to upgrade, stop every engine on the schema, then start the new version: an
engine already running keeps the rules it started with, so a rolling upgrade can run two turns in
one session, and a downgrade needs a manual `schema_version` edit), applied in order; a shipped file is never
edited. `Open` takes `pg_advisory_xact_lock` on a key derived from the schema name, then creates
the schema if missing, reads `meta.schema_version`, refuses a newer one, applies the missing files
and records the version and the engine version, all in one transaction. In the same transaction
it records the harness name on a new schema, or compares it with the recorded one and refuses a
different name with an error naming both. Several `Open` calls at
once, from one process or several, end with the schema applied once.

## Transactions and errors

- `InTx` begins a `READ COMMITTED` transaction explicitly, so a server default of `SERIALIZABLE`
  changes nothing. It carries the transaction in ctx: `InTx` with such a ctx returns `ErrNested`.
  Commit, rollback, panic and `ErrTxDone` behave as `SPEC-store.md` says.
- **Compare-and-set** reads the stored identity columns first, so `ErrImmutable` is returned
  before the version is looked at, then runs `UPDATE … WHERE id = $1 AND version = $2`; zero rows is
  `false`. An update of a row another open transaction holds waits for it and then loses as zero
  rows; it is never an error.
- **Claims:** `ClaimStageRun` is `SELECT … FOR UPDATE SKIP LOCKED`; a held row reads as not
  found.
- **Limits:** `limits` is keyed by `(scope, sha256(key))`, so a key of any length fits an index,
  and keeps `key` as a plain `bytea` column for the listing order. `PutLimit` is `INSERT … ON
  CONFLICT (scope, key_hash) DO UPDATE`, keeping the later
  `paused_until` and taking the reason and set time from whichever pause ends later (a `CASE` on
  `excluded`, not `GREATEST` alone). `Limits` returns pauses with `paused_until > now`.
- **NOTIFY:** `AppendTransition` runs `pg_notify(<channel>, '<id>:<run id>')` in the same
  transaction, so the notification is delivered on commit and never after a rollback. The id makes
  each payload unique, so PostgreSQL does not merge two of one transaction. With run ids bounded at
  1,024 bytes (`SPEC-store.md`) a payload always fits PostgreSQL's 8,000-byte limit. The channel
  is database-wide: any role connected to the database can listen to it and send a forged payload,
  so a payload is only a wake-up hint, and a listener re-reads the store before acting.
- **Pool modes:** JSON goes to pgx as text, and the contract suite runs on pools in every
  `DefaultQueryExecMode`, so a host behind a transaction-mode pooler works; a mode the store cannot
  serve exactly is refused by `Open`, naming it.
- **Error mapping:**

  | PostgreSQL | Returned |
  |---|---|
  | `23505` unique violation (a run or stage-run id, an idempotency key, a second cancel action) | `ErrDuplicate` |
  | `40P01` deadlock, `40001` serialization failure | `ErrConflict` from `InTx`, after rollback |
  | `pgx.ErrTxClosed`, any call after `InTx` returned | `ErrTxDone` |
  | ctx done | ctx's error |
  | anything else | wrapped, with the operation named |

## Programs, schemas and harnesses

One PostgreSQL database can serve several programs: each program (a host embedding the engine) uses
its own schema, and a schema belongs to one harness instance.

- **Within a schema**, any number of engine processes run together, all dispatching through the
  harness instance the schema is bound to and the same `TokenSecret`:
  - a stage run is dispatched by one engine per tick: the claim skips rows another engine holds;
  - every state change is a compare-and-set, so a race is lost as a no-op and read again;
  - a dispatch recorded but not yet answered (`DispatchSeq > 0`, no `AdapterRunID`) may be resent
    by another engine under the **same turn key**; the adapter contract already requires that a
    harness never starts one key twice (`adapter.StartTurn.IdempotencyKey`), so the resend joins
    the first turn, and whichever engine records it second finds it recorded and stops;
  - start-up reconciliation reads turns another live engine also watches; through one harness the
    answers agree (running, ended, unknown), and the writes are compare-and-set.
- **One secret per schema.** Engines on one schema must be configured with the same token
  secret. With different secrets, or the random one an engine uses when none is configured, a
  resend by a second engine derives another token, logs `token_rederived` and sends under a new
  turn key, so a second turn starts. Hosts running more than one engine per schema configure the
  secret; the PR's notes say so.
- **Across schemas** no row is shared: each program's runs, migrations and schema version are its
  own, so one program upgrades sekaisen without the others, and a database role can be granted one
  schema only. Two things are database-wide: the NOTIFY channel (see above) and the advisory-lock
  key `Open` takes, which any role can hold and so delay another program's `Open`; a host bounds
  `Open` with its ctx.
- **Why the binding:** an engine reconciling through a harness that never saw a turn reads it as
  unknown and ends it `lost`, and would dispatch another program's stages through the wrong
  runtime. Two programs on one schema with different harnesses would do exactly that, so `Open`
  refuses the second harness name. The name identifies an instance, not a kind: two gateways of
  the same runtime are two harnesses.

## Tests

PostgreSQL runs in a throwaway container (testcontainers-go), one per test package, started in
`TestMain`; each test gets its own schema (`Options.Schema`). Without Docker the package skips with
the reason, as `CONSTRAINTS.md` allows; CI sets `SEKAISEN_PG_REQUIRED=1`, which turns the missing
Docker into a failure. CI runs the newest PostgreSQL release on both Go legs and PostgreSQL 15 on
one; both image tags are pinned and raised by PR.

1. **The contract:** `storetest.Run` against `pgstore`, unchanged. It runs first in the build, so
   anything the in-memory store's serialised transactions hid shows before PostgreSQL-only code is
   written. A contract test that only held because memstore serialises everything is fixed in
   `storetest`, with the reason in the commit.
   `storetest` gains one test, held by both stores: a NUL byte and a lone surrogate's WTF-8 form
   in every caller-supplied string field come back byte for byte.
2. **PostgreSQL-only behaviour**, each with two real transactions where it needs them:
   a claim held by an open transaction reads as not found and is found after it ends; two
   compare-and-sets on one row, exactly one wins; a deadlock between two transactions ends one of
   them with `ErrConflict`; one NOTIFY per transition on a separate listening connection after
   commit, none after rollback, payloads `<id>:<run id>`; JSON returned
   byte for byte with whitespace, duplicate keys, key order and non-ASCII text; non-UTF-8 brief
   bytes; times in UTC from a session whose `TimeZone` is `Asia/Tokyo`; `PutLimit` keeping the
   later end with its reason; concurrent `Open` of a new schema; a newer schema refused; a database
   created with `SQL_ASCII` refused; an `Open` with another harness name refused, naming both, and
   an empty or malformed name refused.
3. **Several engines, one database.** Two engines on one schema with one shared fake harness run
   20 runs of a pipeline with agent, gate and retry stages, both ticking at once. Every run
   completes; the harness started no key twice; each attempt has one stage run; the race detector
   is clean. Alongside them, a third engine on a second schema of the same database, with its own
   harness, runs 5 runs at the same time; neither harness sees a turn of the other's schema.
4. **Kill and restart** (the step's gate). The test re-runs its own binary as a child engine on the
   test's schema. The child's fake harness keeps the keys it accepts in a table of the test schema,
   so they outlive it. At each kill point the child writes a marker row and blocks; the parent
   waits for the marker (no sleep), kills the child with SIGKILL, starts an engine in-process on
   the same schema with a harness that adopts the recorded keys, and runs to the end.

   | Kill point | After the restart |
   |---|---|
   | After the dispatch's first transaction commits, before the harness sees the turn | The same turn key is sent again and starts the turn once |
   | After the harness accepts the turn, before the engine records it | The resend gets the accepted turn back; the harness starts nothing new |
   | After the turn is recorded, while it runs | Reconciliation reads it as running and keeps it; the completion ends it |
   | Same, but the new harness does not know the turn | Reconciliation ends the attempt `lost` (`engine:reconcile`); the retry is a new attempt under a new key |
   | Inside a transaction, after `AppendTransition`, before commit (a wrapping store blocks there) | Nothing of that transaction is in the store, and no NOTIFY was delivered for it |

   Each case asserts: the run completes; no turn key was started twice; one stage run per
   attempt; the transition log is the one a run without the kill writes, apart from the
   `engine:reconcile` rows of the lost case.

## Success Criteria

- The contract suite, the PostgreSQL-only tests, the several-engines test and the five kill points pass
  against PostgreSQL 15 and the newest release, with `-race`.
- Claims use `FOR UPDATE SKIP LOCKED`; every transition sends a `NOTIFY` (`SPEC-go-port.md`, step 3).
- `go.mod` keeps `go 1.26.0`. New dependencies: `github.com/jackc/pgx/v5` (the PostgreSQL driver)
  and `github.com/testcontainers/testcontainers-go` with its `postgres` module (tests only),
  named in the PR with why.
- No engine signature changes. If the several-engines or kill tests find an engine defect, it is fixed
  in `engine` in this step, with a test there as well.
- `CONSTRAINTS.md`'s numbers hold; package coverage for `store/pgstore` is recorded.

## Out of Scope (Deferred)

The event stream on `NOTIFY` and its ordering rule (note: PostgreSQL serialises the commits of
transactions that sent a `NOTIFY` database-wide, which every program on the database shares; fine
at this scale); run owners and workspaces, which would let
programs with different harnesses share one schema; a pipeline whose stages run on different
harnesses (a routing adapter, not a store change); connection settings (timeouts, pool size), which stay the host's through the pool it
passes. (A read-only open, deferred here, is `Inspect`, added in build step 6.)

## Decisions

- A schema per program, bound to one harness instance, rather than owner columns in one shared
  schema: programs upgrade independently, a fault in one cannot touch another's runs, grants are
  per schema, and no engine query changes.
- The host owns the pool. A host already holding a PostgreSQL pool shares it, and sekaisen never
  decides connection limits.
- Schema-qualified SQL instead of `search_path`, for the same reason.
- `timestamptz`, not integer milliseconds as in the SQLite store, so an operator can read the
  tables with plain SQL; the round trip is exact for the millisecond times the engine writes.
- PostgreSQL 15 is the floor: every feature used (`SKIP LOCKED`, identity columns, `ON CONFLICT`)
  is older, and 14 reached end of life in November 2026, so 15 is the oldest supported release.
