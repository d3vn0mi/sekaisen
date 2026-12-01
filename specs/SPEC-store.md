# Spec: store — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 2. Ports `src/store/types.ts` and the behaviour
of `src/store/sqlite.ts` as an in-memory store; the PostgreSQL store (step 3) implements the same
interface.

## Objective

Everything the engine knows lives behind one transactional interface: definitions, runs, stage
runs, the append-only transition log, gates and limits. Step 2 ships the interface, the row types,
an in-memory store and a contract suite that every store passes. The interface is shaped now for
the PostgreSQL store, where several engine processes share one database, so step 3 adds a store
without changing a signature.

## Interface

```go
// InTx runs fn once in one transaction: commit when fn returns nil, roll back when it returns an
// error or panics (the panic is re-raised). fn gets the transaction's own ctx. A transaction cannot
// be opened inside another: InTx with a ctx that already carries one returns ErrNested.
type Store interface {
	InTx(ctx context.Context, fn func(ctx context.Context, tx Tx) error) error
	Close() error
}

type Tx interface {
	PutDefinition(ctx context.Context, d Definition) error // a hash already stored is left as it is
	Definition(ctx context.Context, pipelineID, hash string) (Definition, bool, error)

	InsertRun(ctx context.Context, r Run) (Run, error) // Version 1
	Run(ctx context.Context, id string) (Run, bool, error)
	ListRuns(ctx context.Context, f RunFilter) ([]Run, error)
	UpdateRun(ctx context.Context, r *Run) (bool, error) // compare-and-set on r.Version

	// InsertStageRun sets IdempotencyKey (<run>:<stage>:<attempt>, or <run>:cancel with
	// o.CancelAction), Version 1 and InsertSeq; an id or a key already used is ErrDuplicate.
	// InsertRun refuses an id already used the same way.
	InsertStageRun(ctx context.Context, sr StageRun, o InsertOptions) (StageRun, error)
	StageRun(ctx context.Context, id string) (StageRun, bool, error)
	ClaimStageRun(ctx context.Context, id string) (StageRun, bool, error) // false while another tx holds it
	LiveStageRun(ctx context.Context, runID string) (StageRun, bool, error)
	FindStageRun(ctx context.Context, k AttemptKey) (StageRun, bool, error) // run, stage, visit, retry index
	StageRunByTokenHash(ctx context.Context, hash string) (StageRun, bool, error)
	ListStageRuns(ctx context.Context, f StageRunFilter) ([]StageRun, error)
	ListDispatchable(ctx context.Context, limit, offset int) ([]StageRun, error)
	ListWorking(ctx context.Context) ([]StageRun, error)     // unbounded
	ListLaneHolders(ctx context.Context) ([]StageRun, error) // unbounded
	InFlightTurnIDs(ctx context.Context) ([]string, error)   // unbounded
	UpdateStageRun(ctx context.Context, sr *StageRun) (bool, error) // compare-and-set on sr.Version

	AppendTransition(ctx context.Context, t Transition) (int64, error) // no update, no delete
	Transitions(ctx context.Context, runID string, limit int) ([]Transition, error) // the last limit (0: all), oldest first
	LastTransition(ctx context.Context, stageRunID, event string) (Transition, bool, error)
	CountTransitions(ctx context.Context, stageRunID, event string) (int, error)

	// LockDispatch takes the store's dispatch lock, held to the end of the transaction, so one
	// dispatch pass at a time reads capacity and reserves turns (see SPEC-scheduler.md).
	LockDispatch(ctx context.Context) error
	// ListReserved lists submitted stage runs with a recorded dispatch, no turn and a wait reason
	// that is not a pause; unbounded, ordered CreatedAt, InsertSeq.
	ListReserved(ctx context.Context) ([]StageRun, error)

	PutGate(ctx context.Context, g Gate) error
	Gate(ctx context.Context, stageRunID string) (Gate, bool, error)
	Limits(ctx context.Context, now time.Time) ([]Limit, error) // PausedUntil after now only
	PutLimit(ctx context.Context, l Limit) error                // never shortens: the later end wins
	ClearLimit(ctx context.Context, scope, key string) error

	LatestCompleted(ctx context.Context, runID, stage string) (StageRun, bool, error) // highest attempt
	MaxAttempt(ctx context.Context, runID, stage string) (int, error)
	MaxVisit(ctx context.Context, runID, stage string) (int, error)
	CountOutcome(ctx context.Context, runID, stage, outcome string) (int, error) // completed rows
	CountAttempts(ctx context.Context, runID, stage string) (int, error)         // every row
}

type RunFilter struct { Status []RunStatus; PipelineID string; Recent bool; Limit int }
type StageRunFilter struct {
	RunID string; States []StageRunState
	InFlight, NoWake bool          // a dispatched turn; no wake time (agent stages)
	WakeBy, AbortDueBy time.Time   // zero: no filter
	Limit int
}
type AttemptKey struct { RunID, Stage string; Visit, RetryIndex int }
type InsertOptions struct{ CancelAction bool }

var ErrNested, ErrDuplicate, ErrImmutable, ErrConflict, ErrTxDone error
```

`ErrImmutable` is an update that changes an identity column (`ID`, `RunID`, `Stage`, `Attempt`,
`Visit`, `RetryIndex`, `IdempotencyKey`, `CreatedAt`, `InsertSeq`, or a run's `PipelineID`,
`DefHash`, `CreatedAt`). `ErrConflict` is not returned by a `Tx` method: the engine returns it from
a body that lost a compare-and-set it cannot continue past, and a store returns it when it detects
a race itself. `ErrImmutable` is checked before the version, so it is returned whatever the version.
`ErrTxDone` is any `Tx` call after its `InTx` returned. An error from a `Tx` method ends the
transaction: the body returns it, and a store may refuse every later call of that transaction.
Run ids and stage-run ids longer than 1,024 bytes are refused at insert, naming the length.
Limit keys are not bounded: the engine's keys carry clipped provider and model names (up to about
3,000 bytes, as in the reference). The contract has no foreign keys: an insert
that names a missing run or stage run is the caller's error, and a store may refuse it or not.

## Row types

The columns of [Storage](../docs/design.md#storage), as Go values. Every field the TypeScript row
has is kept, under its Go name. Absent values: a zero `time.Time`, an empty string (`AdapterRunID`,
`TokenHash`, `SessionKey`, `Outcome`, `WaitReason`, `StartError`, `AbortRunID`, `ResolvedBy`,
`PollError`, a transition's `StageRunID`, `From` and `Outcome`), `0` for `ProgressSeq`, and nil for
JSON and pointers. A store maps each to NULL.

- `Definition`: `PipelineID`, `Hash`, `Version`, `Source []byte` (the pipeline file), `Briefs
  map[string][]byte` (each brief file's raw bytes, which need not be UTF-8), `LoadedAt`. The engine
  pins a run by loading `Source` again with `format.LoadBytes` over `Briefs` and checking the hash
  (see Decisions). The PostgreSQL store keeps briefs as `bytea`.
- `Run`: `ID`, `PipelineID`, `DefHash`, `Inputs json.RawMessage`, `Status`, `CurrentStage`,
  `Priority`, `CreatedAt`, `UpdatedAt`, `EndedAt`, `Version int64`.
- `StageRun`: identity (`ID`, `RunID`, `Stage`, `Attempt`, `Visit`, `RetryIndex`,
  `IdempotencyKey`, `InsertSeq`), lifecycle (`State`, `Outcome`, `Ending`, `Fields
  json.RawMessage`), turns (`TokenHash`, `AdapterRunID`, `SessionKey`, `TurnsUsed`,
  `DispatchSeq`, `DispatchedAt`, `ObservedAt`, `StartError`, `Runtime *Runtime`), time
  (`CreatedAt`, `StartedAt`, `EndedAt`, `DeadlineAt`, `HeldSince`, `WakeAt`), progress
  (`ProgressNote`, `ProgressAt`, `ProgressSeq`), `WaitReason`, abort (`AbortRunID`,
  `AbortAttempts`, `AbortNextAt`), `Version int64`.
- `Transition`: `ID int64` (assigned, increasing across the store), `RunID`, `StageRunID`, `From`,
  `To`, `Event`, `Outcome`, `Actor`, `At`, `Detail json.RawMessage`.
- `Gate`: `StageRunID`, `Kind` (`operator` | `poll`), `WaitingOn`, `RemindAt`, `ResolvedBy`,
  `ResolvedAt`, `Prompt *string`, `Outcomes []string`, `PollAt`, `PollFailures`, `PollError`.
- `Limit`: `Scope`, `Key`, `PausedUntil`, `Reason`, `SetAt`.
- `RunStatus`, `StageRunState` and `Ending` are string types with the values of
  [the lifecycle](../docs/format.md#the-stage-run-lifecycle); `Ending` adds `usage_limited` to
  `format.RetryEnding`.

**Values are bytes.** Inputs, fields and details are JSON written by `format.EncodeJSON` and kept
byte for byte, because their key order is visible: placeholders insert objects as JSON and the
validator reports members in order. The PostgreSQL store keeps them in `json` or `text` columns,
never `jsonb`, which reorders keys.

**Times** are UTC with millisecond resolution, as the engine hands them over; a store returns
exactly what it was given.

## Order

Every listing is ordered completely, so two stores give the same rows in the same order. Ties go
to `InsertSeq` (the order rows were inserted, as SQLite's `rowid`). Strings compare by bytes
(`COLLATE "C"` in PostgreSQL).

| Listing | Order |
|---|---|
| `ListStageRuns`, `ListWorking`, `ListLaneHolders`, `ListReserved`, `InFlightTurnIDs` | `CreatedAt`, `InsertSeq` |
| `ListStageRuns` with `InFlight` | `ObservedAt` with never-observed first (NULLS FIRST), then as above |
| `ListStageRuns` with `WakeBy` / `AbortDueBy` | `WakeAt` / `AbortNextAt`, then as above |
| `ListDispatchable` | run `Priority` descending, `CreatedAt`, stage run `ID` |
| `LiveStageRun`, `FindStageRun` | newest: `CreatedAt` descending, `InsertSeq` descending |
| `ListRuns` queue / recent | `Priority` desc, `CreatedAt`, `ID` / `UpdatedAt` desc, `CreatedAt` desc, `ID` desc |
| `Limits` | `Scope`, `Key` |
| `Transitions` | `ID` |

The filters keep the TypeScript meanings (`types.ts` comments): `ListDispatchable` is submitted
stage runs without a wake time of working runs; `ListLaneHolders` is non-working stage runs
completed with a turn in flight or with an abort pending; `InFlightTurnIDs` is working stage runs
with a dispatched turn and no wake time. A `Limit` below 1 is an error.

## Concurrency and the PostgreSQL fit

- **Compare-and-set.** `UpdateRun` and `UpdateStageRun` write the whole row when its stored
  `Version` equals the given one, bump `Version` (also in the caller's row) and return true;
  otherwise they change nothing and return false. Every write bumps the version, so a row read in
  the same transaction is the only safe base: the engine re-reads before it writes and keeps its
  logical guards (state, attempt, dispatch sequence) itself. In PostgreSQL this is `UPDATE … WHERE
  id = $1 AND version = $2`, which under READ COMMITTED loses a race as zero rows, not as an error,
  so a body runs exactly once and needs no retry loop.
- **Claims.** `ClaimStageRun` is `StageRun` plus a row lock held to the end of the transaction. In
  memory it always succeeds; in PostgreSQL it is `SELECT … FOR UPDATE SKIP LOCKED`, and a row
  another engine holds reads as not found, so the caller skips it this tick.
- **Events after commit.** The engine queues its events in the body and emits them only once `InTx`
  has returned nil. The PostgreSQL store sends a `NOTIFY` from `AppendTransition`, inside the
  transaction, which PostgreSQL delivers only on commit. Neither needs anything more from the
  interface.
- **Limits** in PostgreSQL: `ON CONFLICT … DO UPDATE SET paused_until = GREATEST(…)`, with the
  reason and set time taken only from the later pause.

## The in-memory store

`memstore.New() *memstore.Store`. One mutex serialises transactions. A body sees its own writes;
an error or a panic leaves the store exactly as it was (an undo log, tested). Rows are copied on
every read and write, including the `[]byte`, map and slice fields, so no caller can change stored
state by holding a row. A ctx already done makes `InTx` return its error without running the body.
It is what `simulate`, the conformance runner and the unit tests use.

## Success Criteria

- `store/storetest.Run(t, open)` is a contract suite any store passes, run in step 2 against
  `memstore` and in step 3 against PostgreSQL. It ports the intent of
  `test/unit/store/sqlite.test.ts` and adds: every order in the table above, ties and never-observed
  rows included; compare-and-set wins and losses; rollback on error and on panic; `ErrNested`,
  `ErrDuplicate` (a run or stage-run id used twice, a second cancel action of a run) and
  `ErrImmutable`; `PutLimit` keeping the later
  end; `Limits` excluding a pause that ends exactly at `now`; JSON bytes and millisecond times
  returned unchanged; no method that updates or deletes a transition.
- The race detector is clean with transactions from several goroutines.
- `store` imports only `format` from the module; `memstore` imports only `store`.

## Out of Scope (Deferred)

The PostgreSQL store and its schema (step 3). Run owners and workspaces, the event stream on
`NOTIFY`, and public store reads on the engine (all after parity).

## Decisions

- A pinned definition is kept as the pipeline file's bytes and its briefs, loaded again with
  `format.LoadBytes` and checked against the hash. The loader hands over the source bytes; no
  second decoder of the definition exists.
