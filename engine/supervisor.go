package engine

import (
	"encoding/json"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

// The supervisor: where the two $ targets lead, and the per-run budget of
// hand-offs. Every entry into the supervisor, by $supervisor, by an edge
// that names its stage or by the default failure edge, is a hand-off. It
// is recorded in the detail of the transition that makes the move, which
// is written before the supervisor's stage run, so a target is resolved
// first and entered after. Everything is read back from the run's log in
// the same transaction, so a restart sees exactly what was committed.

// hop is a resolved target: the stage a move enters, whether there is one,
// and the keys the transition that makes the move adds to its detail after
// next (nil when none).
type hop struct {
	to    string
	ok    bool
	extra *format.Object
}

// setNext writes the hop into d: next, the stage entered or null, then its
// own keys.
func (h hop) setNext(d *format.Object) {
	if h.ok {
		d.Set("next", h.to)
	} else {
		d.Set("next", nil)
	}
	h.addExtra(d)
}

// addExtra adds the hop's own keys to d.
func (h hop) addExtra(d *format.Object) {
	if h.extra != nil {
		for k, v := range h.extra.All() {
			d.Set(k, v)
		}
	}
}

// resolve is where target leads when the run moves on from the stage run
// from: $supervisor or the supervisor's own stage is a hand-off, $resume
// the stage of the latest hand-off, and anything else itself. ending and
// outcome are what the hand-off records, nil for none. A definition
// without a supervisor resolves nothing, so its log is as it always was;
// a $ target there, or a $resume before any hand-off, names no stage and
// fails the run as unknown_stage when entered.
func (rc *runc) resolve(from store.StageRun, target string, ending, outcome *string) (hop, error) {
	sup := rc.pin.def.Supervisor
	if sup == nil {
		return hop{to: target, ok: true}, nil
	}
	if format.IsSupervisorTarget(target) || target == sup.Stage {
		return rc.handOff(from, ending, outcome, rc.fallback(from.Stage))
	}
	if format.IsResumeTarget(target) {
		stage, err := rc.resumeTarget()
		if err != nil || stage == "" {
			return hop{to: target, ok: true}, err
		}
		return hop{to: stage, ok: true, extra: object("resume", true)}, nil
	}
	return hop{to: target, ok: true}, nil
}

// handOff is a move from the stage run from into the supervisor, recorded
// as handoff, while the run has hand-offs left. Past its budget the move
// goes to fallback instead, recorded as handoff_limit; with no fallback
// there is nowhere to go.
func (rc *runc) handOff(from store.StageRun, ending, outcome *string, fallback string) (hop, error) {
	n, err := rc.handoffs()
	if err != nil {
		return hop{}, err
	}
	sup := rc.pin.def.Supervisor
	if n < sup.Max {
		return hop{to: sup.Stage, ok: true, extra: object("handoff", object(
			"stage", from.Stage, "stage_run", from.ID, "ending", orNull(ending), "outcome", orNull(outcome),
		))}, nil
	}
	return hop{to: fallback, ok: fallback != "", extra: object("handoff_limit", true)}, nil
}

// fallback is where a hand-off from stageID goes past the budget: the
// stage's own on_exhausted when it names a stage other than the
// supervisor, else the first failed end; "" when there is neither.
func (rc *runc) fallback(stageID string) string {
	def := rc.pin.def
	stage, _ := def.Stages.Get(stageID)
	if to := policyOf(stage).onExhausted; to != nil && *to != "" && !isDollar(*to) && *to != def.Supervisor.Stage {
		return *to
	}
	end, _ := format.FailedEnd(def)
	return end
}

// isDollar reports whether target is one of the $ targets.
func isDollar(target string) bool {
	return format.IsSupervisorTarget(target) || format.IsResumeTarget(target)
}

// handoffDetail is the part of a transition's detail the supervisor reads.
type handoffDetail struct {
	Handoff *struct {
		Stage string `json:"stage"`
	} `json:"handoff"`
}

// recordedHandoffs are the stages of the run's hand-offs, oldest first.
func (rc *runc) recordedHandoffs() ([]string, error) {
	ts, err := rc.tx.Transitions(rc.ctx, rc.run.ID, 0)
	if err != nil {
		return nil, err
	}
	var stages []string
	for _, t := range ts {
		var d handoffDetail
		if len(t.Detail) == 0 || json.Unmarshal(t.Detail, &d) != nil || d.Handoff == nil {
			continue
		}
		stages = append(stages, d.Handoff.Stage)
	}
	return stages, nil
}

// resumeTarget is the stage of the run's latest hand-off, the transition
// into the supervisor that carries handoff; "" when the run has none.
func (rc *runc) resumeTarget() (string, error) {
	stages, err := rc.recordedHandoffs()
	if err != nil || len(stages) == 0 {
		return "", err
	}
	return stages[len(stages)-1], nil
}

// handoffs is how many hand-offs the run has made.
func (rc *runc) handoffs() (int, error) {
	stages, err := rc.recordedHandoffs()
	return len(stages), err
}

// defaultsToSupervisor reports whether a stage that is exhausted goes to
// the supervisor: the run has one, the stage is not it, the stage names no
// on_exhausted, and it is a stage type that can fail (an agent, a check,
// an action, a wait with until). A gate keeps its old rule.
func defaultsToSupervisor(def *format.Definition, stageID string) bool {
	if def.Supervisor == nil || stageID == def.Supervisor.Stage {
		return false
	}
	stage, _ := def.Stages.Get(stageID)
	switch s := stage.(type) {
	case *format.AgentStage:
		return s.OnExhausted == nil
	case *format.ActionStage:
		return s.OnExhausted == nil
	case *format.CheckStage:
		return true
	case *format.WaitStage:
		return s.Until != ""
	}
	return false
}

// orNull is s for a detail: its value, or null.
func orNull(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}
