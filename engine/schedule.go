package engine

import (
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/scheduler"
	"github.com/d3vn0mi/sekaisen/store"
)

// Scheduler decides which submitted agent stage runs may start a turn now;
// see scheduler.Scheduler.
type Scheduler = scheduler.Scheduler

// AdmitInput is what a scheduler decides on; see scheduler.AdmitInput.
type AdmitInput = scheduler.AdmitInput

// Slot is an agent stage run with the agent and session its turns run
// under; see scheduler.Slot.
type Slot = scheduler.Slot

// Candidate is a stage run that may start a turn, with its run's priority;
// see scheduler.Candidate.
type Candidate = scheduler.Candidate

// Verdict is a scheduler's answer for one candidate; see scheduler.Verdict.
type Verdict = scheduler.Verdict

// HoldsLane reports whether a stage run holds a harness lane; see
// scheduler.HoldsLane.
func HoldsLane(sr store.StageRun, now time.Time, caps adapter.Capabilities) bool {
	return scheduler.HoldsLane(sr, now, caps)
}
