// Package store is everything the engine knows, behind one transactional
// API: definitions, runs, stage runs, the append-only transition log, gates
// and limits.
//
// Absent values in the rows are zero values: a zero time.Time, an empty
// string, 0, and nil for JSON values, slices and pointers. A store maps each
// of them to NULL and back, and an empty argument never matches an absent
// column.
//
// JSON values (a run's Inputs, a stage run's Fields, a transition's Detail)
// are the bytes the engine wrote with format.EncodeJSON, kept byte for byte,
// because their key order is visible. Times are UTC at millisecond
// resolution, and a store returns exactly the time it was given.
//
// Every listing is ordered completely, so two stores give the same rows in
// the same order. Ties go to InsertSeq, the order rows were inserted in, and
// strings compare by bytes.
//
// A row changes only by compare-and-set: UpdateRun and UpdateStageRun write
// the whole row when its stored Version equals the given one. Every write
// bumps the version, so a row read in the same transaction is the only safe
// base for an update.
package store

import (
	"context"
	"errors"
	"time"
)

// Store runs transactions.
type Store interface {
	// InTx runs fn once in one transaction: it commits when fn returns nil
	// and rolls back when fn returns an error or panics (the panic is
	// re-raised). fn gets the transaction's own ctx. A transaction cannot be
	// opened inside another: InTx with a ctx that already carries one
	// returns ErrNested without running fn.
	InTx(ctx context.Context, fn func(ctx context.Context, tx Tx) error) error
	Close() error
}

// Tx is one transaction. A method that finds nothing returns false (or a
// zero count) and a nil error. There is no way to update or delete a
// transition: the log only grows. A Tx is valid only inside the body InTx
// runs it in: once InTx has returned, every method returns ErrTxDone. An
// error from a method ends the transaction: the body returns it, and a store
// may refuse every later call of that transaction.
type Tx interface {
	// PutDefinition records a definition version; a (pipeline, hash) already
	// stored is left as it is.
	PutDefinition(ctx context.Context, d Definition) error
	Definition(ctx context.Context, pipelineID, hash string) (Definition, bool, error)

	// InsertRun stores a new run with Version 1 and returns it. A run id
	// already used is ErrDuplicate; one longer than MaxIDBytes is refused
	// with an error naming its length.
	InsertRun(ctx context.Context, r Run) (Run, error)
	Run(ctx context.Context, id string) (Run, bool, error)
	// ListRuns lists runs in queue order (Priority descending, CreatedAt,
	// ID), or with f.Recent in UpdatedAt descending, CreatedAt descending,
	// ID descending.
	ListRuns(ctx context.Context, f RunFilter) ([]Run, error)
	// UpdateRun writes the whole row when the stored Version equals
	// r.Version, bumps the version (in r too) and returns true. Otherwise,
	// or when no run has r.ID, it changes nothing and returns false. A
	// change of PipelineID, DefHash or CreatedAt is ErrImmutable, whatever
	// the version.
	UpdateRun(ctx context.Context, r *Run) (bool, error)

	// InsertStageRun stores a new stage run and returns it, with
	// IdempotencyKey (<run>:<stage>:<attempt>, or <run>:cancel with
	// o.CancelAction), Version 1 and InsertSeq set by the store. An id or a
	// key already used is ErrDuplicate. An id or a run id longer than
	// MaxIDBytes is refused with an error naming its length.
	InsertStageRun(ctx context.Context, sr StageRun, o InsertOptions) (StageRun, error)
	StageRun(ctx context.Context, id string) (StageRun, bool, error)
	// ClaimStageRun is StageRun plus a row lock held to the end of the
	// transaction. A row another transaction holds reads as not found, so
	// the caller skips it.
	ClaimStageRun(ctx context.Context, id string) (StageRun, bool, error)
	// LiveStageRun is the run's newest (CreatedAt, then InsertSeq) stage run
	// that is submitted, working or input_required.
	LiveStageRun(ctx context.Context, runID string) (StageRun, bool, error)
	// FindStageRun is the newest stage run of one visit's retry index.
	FindStageRun(ctx context.Context, k AttemptKey) (StageRun, bool, error)
	// StageRunByTokenHash is the first inserted stage run with the hash.
	StageRunByTokenHash(ctx context.Context, hash string) (StageRun, bool, error)
	ListStageRuns(ctx context.Context, f StageRunFilter) ([]StageRun, error)
	// ListDispatchable lists the submitted stage runs without a wake time
	// (agent stages) of working runs in admission order: run Priority
	// descending, CreatedAt, ID. It skips offset rows, for the next page.
	ListDispatchable(ctx context.Context, limit, offset int) ([]StageRun, error)
	// ListWorking lists every working stage run without a wake time, and
	// every input_required one with a harness turn in flight (DispatchedAt
	// and AdapterRunID set: a turn waiting on a person, never an operator
	// gate), oldest first. It is unbounded, so a count of the turns taking a
	// lane is never short.
	ListWorking(ctx context.Context) ([]StageRun, error)
	// ListLaneHolders lists every stage run that is not working but may
	// still hold a harness turn: completed with a turn in flight
	// (DispatchedAt and AdapterRunID set), or with an abort pending
	// (AbortRunID set). Oldest first and unbounded.
	ListLaneHolders(ctx context.Context) ([]StageRun, error)
	// ListReserved lists every submitted stage run whose dispatch is
	// recorded and whose turn is not: DispatchSeq above zero, no
	// AdapterRunID and no wait reason. A turn may be starting for it.
	// Recording a dispatch clears the wait reason, so a row refused or
	// paused since is not listed. Oldest first (CreatedAt, InsertSeq) and
	// unbounded.
	ListReserved(ctx context.Context) ([]StageRun, error)
	// LockDispatch takes the store's dispatch lock, held to the end of the
	// transaction, so one dispatch pass at a time reads capacity and
	// reserves turns. Calling it again in the same transaction is allowed.
	// A store whose transactions are serialised already may do nothing.
	LockDispatch(ctx context.Context) error
	// InFlightTurnIDs lists the ids of every working or input_required
	// stage run with a harness turn in flight (DispatchedAt and AdapterRunID
	// set) and no wake time, oldest first. Unbounded, so a restart sees all of them.
	InFlightTurnIDs(ctx context.Context) ([]string, error)
	// UpdateStageRun writes the whole row when the stored Version equals
	// sr.Version, bumps the version (in sr too) and returns true. Otherwise,
	// or when no stage run has sr.ID, it changes nothing and returns false.
	// A change of RunID, Stage, Attempt, Visit, RetryIndex, IdempotencyKey,
	// CreatedAt or InsertSeq is ErrImmutable, whatever the version.
	UpdateStageRun(ctx context.Context, sr *StageRun) (bool, error)

	// AppendTransition stores a transition and returns its new ID; t.ID is
	// ignored.
	AppendTransition(ctx context.Context, t Transition) (int64, error)
	// Transitions lists the run's last limit transitions (0: all), oldest
	// first. A negative limit is an error.
	Transitions(ctx context.Context, runID string, limit int) ([]Transition, error)
	// LastTransition is the newest transition of the stage run with the
	// event.
	LastTransition(ctx context.Context, stageRunID, event string) (Transition, bool, error)
	CountTransitions(ctx context.Context, stageRunID, event string) (int, error)

	// PutGate stores the stage run's gate, replacing the one there is.
	PutGate(ctx context.Context, g Gate) error
	Gate(ctx context.Context, stageRunID string) (Gate, bool, error)
	// Limits lists the limits with PausedUntil after now, by Scope then Key.
	Limits(ctx context.Context, now time.Time) ([]Limit, error)
	// PutLimit stores a limit but never shortens a pause: the later
	// PausedUntil wins, and Reason and SetAt come from that pause. On a tie
	// the stored limit stays.
	PutLimit(ctx context.Context, l Limit) error
	ClearLimit(ctx context.Context, scope, key string) error

	// LatestCompleted is the completed stage run of the stage with the
	// highest attempt (then the last inserted).
	LatestCompleted(ctx context.Context, runID, stage string) (StageRun, bool, error)
	// MaxAttempt is the highest attempt of the stage in the run; 0 when none.
	MaxAttempt(ctx context.Context, runID, stage string) (int, error)
	// MaxVisit is the highest visit of the stage in the run; 0 when none.
	MaxVisit(ctx context.Context, runID, stage string) (int, error)
	// CountOutcome counts the completed stage runs of the stage that ended
	// with the outcome.
	CountOutcome(ctx context.Context, runID, stage, outcome string) (int, error)
	// CountAttempts counts every stage run ever created for the stage in the
	// run, across every visit.
	CountAttempts(ctx context.Context, runID, stage string) (int, error)
}

// MaxIDBytes is the longest run id or stage-run id, in bytes, a store
// accepts at insert. Every key a store derives from them stays well inside
// what a database index entry holds, so a row that was accepted is never
// refused later for its size. An id the engine makes is about 30 bytes.
const MaxIDBytes = 1024

var (
	// ErrNested is InTx called with a ctx that already carries a
	// transaction.
	ErrNested = errors.New("store: a transaction is already open in this context")
	// ErrDuplicate is an insert that reuses a run id, a stage-run id or an
	// idempotency key.
	ErrDuplicate = errors.New("store: duplicate key")
	// ErrImmutable is an update that changes an identity column.
	ErrImmutable = errors.New("store: an identity column cannot change")
	// ErrConflict is a transaction that lost a race. No Tx method returns
	// it: the engine returns it from a body that lost a compare-and-set it
	// cannot continue past, and a store returns it when it detects a race
	// itself.
	ErrConflict = errors.New("store: conflicting transaction")
	// ErrTxDone is a Tx method called after the InTx that opened the
	// transaction returned, whether it committed or rolled back.
	ErrTxDone = errors.New("store: the transaction has already ended")
)
