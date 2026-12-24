// Package scheduler decides which submitted agent stage runs start a turn
// next: at most wip(agent) working stage runs per agent per session key,
// never more turns in flight than the harness's MaxConcurrent, in the
// admission order the engine passes (run priority, higher first, then
// first in, first out).
//
// Pauses are not the scheduler's: the engine applies usage-limit pauses and
// deadlines before it asks, so no scheduler can admit past a pause.
package scheduler

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/store"
)

// Scheduler decides which submitted agent stage runs may start a turn
// now. Admit is pure: everything it decides on is in its input, and it
// writes nothing. Pauses are the engine's alone: no refusal a scheduler
// gives holds a deadline.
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
	// Reserved are the agent stage runs whose dispatch is recorded and
	// whose turn is not yet: a turn may be starting for each, so each takes
	// a lane and its session slot. One that is also a candidate, to be sent
	// again, already holds both, so it is admitted whatever else is taken.
	Reserved []Slot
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

// Options configure the admission rules.
type Options struct {
	// WIP is the most working stage runs an agent may have on one session
	// key, by agent name; 1 for an agent not named. Each value is at least
	// 1.
	WIP map[string]int
}

// LaneFull is the wait reason of a stage run refused because the
// harness's lanes are all taken.
const LaneFull = "lane_full"

// WIPReason is the wait reason of a stage run refused because its agent
// already has its work limit of stage runs on the session key.
func WIPReason(agent string) string { return "wip:" + agent }

// New returns the admission rules with the given options.
func New(o Options) (Scheduler, error) {
	for _, agent := range slices.Sorted(maps.Keys(o.WIP)) {
		if o.WIP[agent] < 1 {
			return nil, fmt.Errorf("wip for %s must be a positive integer", agent)
		}
	}
	return rules{wip: maps.Clone(o.WIP)}, nil
}

// Default returns the admission rules with every agent's work limit at 1.
func Default() Scheduler { return rules{} }

type rules struct{ wip map[string]int }

func (r rules) limit(agent string) int {
	if n, ok := r.wip[agent]; ok {
		return n
	}
	return 1
}

type session struct{ agent, key string }

// Admit refuses a candidate with the first reason that applies: its agent
// has its work limit of stage runs on the session key, or the lanes taken
// reach the harness's MaxConcurrent. A refused candidate does not stop
// later ones. Stage runs are counted by id, so one listed twice, or both
// working and reserved, counts once, and a candidate's own entry never
// counts against it. A candidate that is itself reserved is admitted with
// no check at all: it already holds its lane and session slot, so
// admitting it takes nothing more, and refusing it would leave them held
// with no turn ever sent.
func (r rules) Admit(in AdmitInput) []Verdict {
	lanes := map[string]bool{}
	sessions := map[session]map[string]bool{}
	take := func(s Slot) {
		k := session{s.Agent, s.SessionKey}
		if sessions[k] == nil {
			sessions[k] = map[string]bool{}
		}
		sessions[k][s.StageRun.ID] = true
	}
	for _, rows := range [][]Slot{in.Working, in.Holding} {
		for _, s := range rows {
			if HoldsLane(s.StageRun, in.Now, in.Capabilities) {
				lanes[s.StageRun.ID] = true
			}
		}
	}
	reserved := map[string]bool{}
	for _, s := range in.Reserved {
		reserved[s.StageRun.ID] = true
		lanes[s.StageRun.ID] = true
		take(s)
	}
	for _, s := range in.Working {
		take(s)
	}

	out := make([]Verdict, len(in.Candidates))
	for i, c := range in.Candidates {
		id := c.StageRun.ID
		if reserved[id] {
			out[i] = Verdict{StageRunID: id, Admit: true}
			continue
		}
		k := session{c.Agent, c.SessionKey}
		// Its own entry, when it is listed elsewhere, never refuses it.
		inSession, inLanes := len(sessions[k]), len(lanes)
		if sessions[k][id] {
			inSession--
		}
		if lanes[id] {
			inLanes--
		}
		switch {
		case inSession >= r.limit(c.Agent):
			out[i] = Verdict{StageRunID: id, Reason: WIPReason(c.Agent)}
		case inLanes >= in.Capabilities.MaxConcurrent:
			out[i] = Verdict{StageRunID: id, Reason: LaneFull}
		default:
			out[i] = Verdict{StageRunID: id, Admit: true}
			lanes[id] = true
			take(c.Slot)
		}
	}
	return out
}

// HoldsLane reports whether a stage run holds a harness lane: it is
// working, or its turn waits on a person, or an abort of its turn is
// pending, or its agent completed it while its turn may still run
// (dispatched less than the harness's turn cap ago).
func HoldsLane(sr store.StageRun, now time.Time, caps adapter.Capabilities) bool {
	if sr.State == store.StateWorking || sr.AbortRunID != "" {
		return true
	}
	if sr.State == store.StateInputRequired && !sr.DispatchedAt.IsZero() && sr.AdapterRunID != "" {
		return true
	}
	return sr.State == store.StateCompleted &&
		!sr.DispatchedAt.IsZero() &&
		sr.AdapterRunID != "" &&
		now.Before(sr.DispatchedAt.Add(caps.TurnCap))
}
