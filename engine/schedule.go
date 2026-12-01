package engine

import (
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/store"
)

// Scheduler decides which submitted agent stage runs may start a turn
// now. Admit is pure: everything it decides on is in its input, and it
// writes nothing. The engine applies usage-limit pauses and deadlines
// before it asks, so no scheduler can admit past a pause. Pauses are the
// engine's alone: no refusal a scheduler gives holds a deadline.
type Scheduler interface {
	// Admit returns one verdict per candidate, in the candidates' order.
	Admit(in AdmitInput) []Verdict
}

// AdmitInput is what a scheduler decides on.
type AdmitInput struct {
	Now          time.Time
	Capabilities adapter.Capabilities
	// Working are the agent stage runs working now.
	Working []Slot
	// Holding are the other agent stage runs that may still hold a harness
	// lane (see HoldsLane): completed with a turn in flight, or with an
	// abort pending.
	Holding []Slot
	// Candidates are the submitted agent stage runs that may start a turn,
	// in admission order: run priority (higher first), then creation, then
	// id. None is held by a pause and none is past its deadline.
	Candidates []Candidate
}

// Slot is an agent stage run with the agent and session its turns run
// under.
type Slot struct {
	StageRun   store.StageRun
	Agent      string
	SessionKey string
}

// Candidate is a stage run that may start a turn, with its run's priority.
type Candidate struct {
	Slot
	Priority int
}

// Verdict is a scheduler's answer for one candidate. A refused candidate
// waits, and Reason is the wait reason the engine records for it, such as
// wip:<agent> or lane_full. The wait is an ordinary one, its deadline
// still running down, even when Reason reads like a pause's.
type Verdict struct {
	StageRunID string
	Admit      bool
	Reason     string
}

// DefaultScheduler admits every candidate, in order.
func DefaultScheduler() Scheduler { return admitAll{} }

type admitAll struct{}

func (admitAll) Admit(in AdmitInput) []Verdict {
	out := make([]Verdict, len(in.Candidates))
	for i, c := range in.Candidates {
		out[i] = Verdict{StageRunID: c.StageRun.ID, Admit: true}
	}
	return out
}

// HoldsLane reports whether a stage run holds a harness lane: it is
// working, or an abort of its turn is pending, or its agent completed it
// while its turn may still run (dispatched less than the harness's turn
// cap ago).
func HoldsLane(sr store.StageRun, now time.Time, caps adapter.Capabilities) bool {
	if sr.State == store.StateWorking || sr.AbortRunID != "" {
		return true
	}
	return sr.State == store.StateCompleted &&
		!sr.DispatchedAt.IsZero() &&
		sr.AdapterRunID != "" &&
		now.Before(sr.DispatchedAt.Add(caps.TurnCap))
}
