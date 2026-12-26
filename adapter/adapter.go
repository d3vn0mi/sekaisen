// Package adapter defines the seam between the engine and the system that
// runs agent turns. It holds types only and imports nothing from the module.
// Implementations include the in-memory harness of this package's example,
// the scripted harness `sekaisen simulate` runs, and adapter/openclaw. The
// OpenClaw adapter has been checked against a live gateway read-only; no
// live turn has run through it yet. sekaisen stays 0.x until the format and
// this interface are settled.
package adapter

import (
	"context"
	"errors"
	"time"
)

// Capabilities is what a harness can do, read once at start-up and by the
// checks.
type Capabilities struct {
	// TurnCap is the longest a single turn may run.
	TurnCap time.Duration
	// MaxConcurrent is how many turns can run at the same time.
	MaxConcurrent int
	CanAbort      bool
	// SubscriptionProvider is the provider that counts as the subscription
	// for the subscription policy; empty when there is none.
	SubscriptionProvider string
	// AgentTools returns the tools an agent holds. It is nil when the
	// harness cannot tell.
	AgentTools func(ctx context.Context, agent string) ([]string, error)
	// ReportsRuntime is whether an ended turn's Runtime can be trusted to
	// name the provider it ran on. A pipeline whose provider policy is not
	// fleet cannot be held to its policy without it, so it is refused.
	ReportsRuntime bool
	// LanePools, when not empty, share MaxConcurrent out among groups of
	// agents, as a harness over several harnesses does: an agent's turns
	// take at most its pool's lanes at once, as well as at most
	// MaxConcurrent in all. An agent is in the first pool that names it,
	// else in the first pool that names no agent, else in none.
	LanePools []LanePool
}

// LanePool is a share of a harness's lanes.
type LanePool struct {
	// Agents are the agents whose turns take the pool's lanes; none for
	// every agent no other pool names.
	Agents []string
	// MaxConcurrent is how many of their turns can run at the same time.
	MaxConcurrent int
}

// StartTurn asks the harness to run one turn.
type StartTurn struct {
	Agent string
	// SessionKey is chosen by the engine and stable for the stage's session
	// policy: run:<runId>:<agent> for a run session, project:<project>:<agent>
	// for a project session. The adapter maps it to a session of its harness;
	// the same key must reach the same session.
	SessionKey string
	Message    string
	Cap        time.Duration
	// IdempotencyKey is repeated only for a turn the harness may already have
	// accepted; it must not start twice.
	IdempotencyKey string
	// Tools are the completion tools; a harness that grants tools per turn
	// grants these.
	Tools []string
}

// RunState is where a turn stands.
type RunState string

// The states a turn can be in.
const (
	StateRunning RunState = "running"
	StateEnded   RunState = "ended"
	StateUnknown RunState = "unknown"
	// StateInputRequired is a turn waiting on a person; RunOutcome.Question
	// says what it asks. A harness that reports it implements Responder, so
	// the person's answer can reach the turn.
	StateInputRequired RunState = "input_required"
)

// Ending is how an ended turn finished.
type Ending string

// The ways a turn can end.
const (
	EndingOK      Ending = "ok"
	EndingError   Ending = "error"
	EndingTimeout Ending = "timeout"
	EndingKilled  Ending = "killed"
	// EndingLost is a turn the harness itself cut, as by its own restart:
	// the attempt ends lost, as one the harness no longer knows does.
	EndingLost Ending = "lost"
)

// ErrMaybeStarted is what a harness wraps in a StartTurn error when the
// request may have reached the harness without its answer coming back, as
// when the connection dropped after sending. The engine treats the call as
// abandoned rather than answered: the turn may be live under its key.
var ErrMaybeStarted = errors.New("the turn may have started")

// Runtime names the provider and model a turn ran on.
type Runtime struct {
	Provider string
	Model    string
}

// RunOutcome is what a harness reports about a run. Ending, Error and
// Runtime are meaningful only when State is StateEnded, Question only when
// it is StateInputRequired.
type RunOutcome struct {
	State   RunState
	Ending  Ending
	Error   string
	Runtime *Runtime // nil when unknown
	// Question is what a turn waiting on a person asks.
	Question string
}

// ToolCall is one tool call a harness is about to make.
type ToolCall struct {
	Agent string
	Tool  string
}

// Harness is the interface the engine drives. Every call is made with a
// ctx that ends when the engine's call timeout passes, and must return once
// it ends. Go cannot stop a call that does not: the engine stops waiting
// for it, reports it once through its OnError, and the call's goroutine
// runs on until it returns.
type Harness interface {
	Capabilities(ctx context.Context) (Capabilities, error)
	// OpenSession may do nothing.
	OpenSession(ctx context.Context, agent, key string) error
	// StartTurn returns the harness's run id.
	StartTurn(ctx context.Context, p StartTurn) (string, error)
	ReadRunOutcome(ctx context.Context, runID string) (RunOutcome, error)
	// Deliver tells a session something without dispatching a turn
	// (reminders).
	Deliver(ctx context.Context, sessionKey, message string) error
}

// Aborter is implemented by a harness that can abort a turn.
type Aborter interface {
	// AbortTurn reports whether the turn was aborted.
	AbortTurn(ctx context.Context, runID string) (bool, error)
}

// Responder is implemented by a harness that can give a turn waiting on a
// person that person's answer.
type Responder interface {
	// Respond gives the turn runID the answer. It returns an error when the
	// turn is not waiting or the answer did not reach it; the turn then
	// still waits.
	Respond(ctx context.Context, runID, answer string) error
}

// Scheduler is implemented by a harness that offers a host loop, for when
// the engine is not ticking itself.
type Scheduler interface {
	// Schedule runs fn on schedule and returns a function that stops it.
	Schedule(schedule string, fn func()) (stop func(), err error)
}

// ToolGuard is implemented by a harness that can decide each tool call.
type ToolGuard interface {
	// GuardToolCall installs fn, which returns allow, or a deny reason when
	// allow is false.
	GuardToolCall(fn func(call ToolCall) (allow bool, denyReason string))
}
