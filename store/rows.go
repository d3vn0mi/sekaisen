package store

import (
	"encoding/json"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
)

// RunStatus is the status of a run.
type RunStatus string

// The run statuses.
const (
	RunWorking       RunStatus = "working"
	RunInputRequired RunStatus = "input_required" // the live stage is an operator gate
	RunCompleted     RunStatus = "completed"
	RunFailed        RunStatus = "failed"
	RunCanceled      RunStatus = "canceled"
)

// StageRunState is the state of a stage run. The states are the A2A task
// states.
type StageRunState string

// The stage-run states. Completed, failed, canceled and rejected are final.
const (
	StateSubmitted     StageRunState = "submitted"
	StateWorking       StageRunState = "working"
	StateInputRequired StageRunState = "input_required"
	StateCompleted     StageRunState = "completed"
	StateFailed        StageRunState = "failed"
	StateCanceled      StageRunState = "canceled"
	StateRejected      StageRunState = "rejected"
)

// Ending is how the engine classified the end of a stage run that did not
// complete: one of the retryable endings, or a usage-limit pause.
type Ending string

// The endings.
const (
	EndingNoResult     Ending = Ending(format.RetryNoResult)
	EndingLost         Ending = Ending(format.RetryLost)
	EndingTimeout      Ending = Ending(format.RetryTimeout)
	EndingTurnError    Ending = Ending(format.RetryTurnError)
	EndingUsageLimited Ending = "usage_limited"
)

// Definition is one version of a pipeline the engine has seen. A run is
// pinned to it by loading Source again with format.LoadBytes over Briefs
// and checking the hash.
type Definition struct {
	PipelineID string
	Hash       string
	Version    int
	// Source is the pipeline file's bytes.
	Source []byte
	// Briefs holds each brief file's bytes as read, which need not be
	// UTF-8, by the path the definition names it. The hash is taken over
	// these bytes, so they are kept exactly.
	Briefs   map[string][]byte
	LoadedAt time.Time
}

// Run is one run of a pipeline.
type Run struct {
	ID         string
	PipelineID string
	DefHash    string
	Inputs     json.RawMessage
	Status     RunStatus
	// CurrentStage is the stage the run is in.
	CurrentStage string
	Priority     int
	CreatedAt    time.Time
	UpdatedAt    time.Time
	EndedAt      time.Time
	// Version is the row's compare-and-set version: 1 on insert, bumped by
	// every update.
	Version int64
}

// Runtime is the provider and model of a stage run's last turn, as the
// harness reported them.
type Runtime struct {
	Provider string
	Model    string
}

// StageRun is one attempt of one visit to a stage.
type StageRun struct {
	ID    string
	RunID string
	Stage string
	// Attempt counts the rows of (run, stage) across every visit and retry,
	// from 1.
	Attempt int
	// Visit is how many times the run had entered the stage when the row was
	// created, from 1; a retry keeps it.
	Visit int
	// RetryIndex is 0 for the first attempt of a visit, plus one per retry.
	RetryIndex int
	// IdempotencyKey is <run>:<stage>:<attempt>, or <run>:cancel for the
	// definition's cancel action. The store sets it on insert.
	IdempotencyKey string
	// InsertSeq is the order the store inserted the row in, increasing
	// across the store. The store sets it on insert; it breaks ties in every
	// listing.
	InsertSeq int64

	State   StageRunState
	Outcome string
	// Ending is set for an attempt that ended without completing.
	Ending Ending
	Fields json.RawMessage

	// TokenHash is the SHA-256 hex of the attempt's completion token. It
	// stays once the attempt ends, so a late call is recognised as late.
	TokenHash    string
	AdapterRunID string
	SessionKey   string
	TurnsUsed    int
	// DispatchSeq counts the turns dispatched on the row.
	DispatchSeq int
	// DispatchedAt is when the turn in flight was recorded as started; zero
	// when no turn is in flight or its end has been read.
	DispatchedAt time.Time
	// ObservedAt is when the tick last read the turn in flight; zero when it
	// never has.
	ObservedAt time.Time
	// StartError is the error of the last failed start of a turn; empty once
	// a turn starts.
	StartError string
	Runtime    *Runtime

	CreatedAt  time.Time
	StartedAt  time.Time
	EndedAt    time.Time
	DeadlineAt time.Time
	// HeldSince is when a provider or policy pause began holding the
	// submitted row.
	HeldSince time.Time
	// WakeAt is when the tick next runs the row itself; zero for agent
	// stages and once the row has ended.
	WakeAt time.Time
	// ReservedUntil is when the lease of the engine sending a reserved
	// row's turn ends, by that engine's clock; zero when no engine holds it.
	ReservedUntil time.Time

	ProgressNote string
	ProgressAt   time.Time
	// ProgressSeq is the dispatch sequence the last progress note was written
	// under.
	ProgressSeq int

	WaitReason string

	// AbortRunID is a harness turn the engine decided to abort and has not
	// heard back about.
	AbortRunID    string
	AbortAttempts int
	AbortNextAt   time.Time

	// Version is the row's compare-and-set version: 1 on insert, bumped by
	// every update.
	Version int64
}

// Transition is one row of the append-only transition log.
type Transition struct {
	// ID is assigned by the store, increasing across the store.
	ID         int64
	RunID      string
	StageRunID string // empty for a change of the run itself
	From       string
	To         string
	Event      string
	Outcome    string
	Actor      string
	At         time.Time
	Detail     json.RawMessage
}

// Gate is a gate that is waiting or resolved.
type Gate struct {
	StageRunID string
	// Kind is operator or poll.
	Kind       string
	WaitingOn  string
	RemindAt   time.Time
	ResolvedBy string
	ResolvedAt time.Time
	Prompt     *string
	Outcomes   []string
	// PollAt is a poll gate's next poll.
	PollAt time.Time
	// PollFailures counts the polls in a row whose fact failed.
	PollFailures int
	PollError    string
}

// Limit is a scheduler pause, such as a provider paused until its usage
// limit resets.
type Limit struct {
	Scope       string
	Key         string
	PausedUntil time.Time
	Reason      string
	SetAt       time.Time
}

// RunFilter selects runs for ListRuns. An empty field does not filter.
type RunFilter struct {
	Status     []RunStatus
	PipelineID string
	// Recent orders by UpdatedAt descending, CreatedAt descending, ID
	// descending instead of the queue order (Priority descending, CreatedAt,
	// ID).
	Recent bool
	// Limit is the most rows returned; below 1 is an error.
	Limit int
}

// StageRunFilter selects stage runs for ListStageRuns. An empty field does
// not filter. Rows come oldest first (CreatedAt, then InsertSeq), except
// that WakeBy orders by WakeAt first, else AbortDueBy by AbortNextAt first,
// else InFlight by ObservedAt first with never-observed rows before any.
type StageRunFilter struct {
	RunID  string
	States []StageRunState
	// InFlight keeps rows with a dispatched turn (DispatchedAt set).
	InFlight bool
	// NoWake keeps rows without a wake time: agent stages.
	NoWake bool
	// WakeBy keeps rows whose WakeAt is set and at or before it.
	WakeBy time.Time
	// AbortDueBy keeps rows with an abort pending (AbortRunID set) whose
	// AbortNextAt is set and at or before it.
	AbortDueBy time.Time
	// Limit is the most rows returned; below 1 is an error.
	Limit int
}

// AttemptKey names one attempt of a visit to a stage.
type AttemptKey struct {
	RunID      string
	Stage      string
	Visit      int
	RetryIndex int
}

// InsertOptions says how InsertStageRun keys a new row.
type InsertOptions struct {
	// CancelAction keys the row <run>:cancel instead of by attempt: the one
	// run of the definition's cancel action, so it runs once per run.
	CancelAction bool
}
