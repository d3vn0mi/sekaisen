package checks

import (
	"slices"
	"strconv"

	"github.com/d3vn0mi/sekaisen/format"
)

// NoBranch is the Branch of an edge that is a plain target, not one branch
// of a list.
const NoBranch = -1

// Edge is one declared transition between stages.
type Edge struct {
	// From is the stage the edge leaves; "*" for the definition's on_cancel.
	From string
	// Outcome is the outcome name, or on_timeout, on_exhausted, next or
	// on_cancel.
	Outcome string
	// Synthetic is true for a label the format itself adds (a timeout,
	// exhaustion, cancel, an action's or wait's next), false for a declared
	// outcome.
	Synthetic bool
	// Branch is the edge's position within a branch list, or NoBranch.
	Branch int
	To     string
	// Guard is the source of a conditional branch's guard; nil when the
	// edge has none.
	Guard *string
	// Resume is true for an edge a $resume target leads to: one to each
	// stage that can hand off to the supervisor, all with the same ID.
	Resume bool
	// Default is true for the on_exhausted edge the format adds from a
	// stage that can fail and names no on_exhausted to the pipeline's
	// supervisor.
	Default bool
}

// ID is the edge's stable name, `<stage>.<outcome>` or
// `<stage>.<outcome>[<branch>]`. Hosts store it, so its form never changes.
func (e Edge) ID() string {
	id := e.From + "." + e.Outcome
	if e.Branch != NoBranch {
		id += "[" + strconv.Itoa(e.Branch) + "]"
	}
	return id
}

// Key names the edge among a definition's edges: its ID, except for a
// Resume edge, which shares its ID with every other edge its $resume
// leads to and so adds ">" and the stage it leads to
// (`<stage>.<outcome>[<branch>]><to>`); no stage id holds ">". Coverage
// and a run's diagram name edges by it.
func (e Edge) Key() string {
	if e.Resume {
		return e.ID() + ">" + e.To
	}
	return e.ID()
}

func nextEdges(edges []Edge, from, outcome string, next format.Next) []Edge {
	if next.Branches == nil {
		if next.Stage == "" {
			return edges
		}
		return append(edges, Edge{From: from, Outcome: outcome, Branch: NoBranch, To: next.Stage})
	}
	for i, b := range next.Branches {
		edges = append(edges, Edge{From: from, Outcome: outcome, Branch: i, To: b.To, Guard: b.If})
	}
	return edges
}

// stageEdges lists the transitions one stage declares, in the order the
// file writes them, with their targets as written: $supervisor and $resume
// are not expanded. An empty target is left out.
func stageEdges(id string, stage format.Stage) []Edge {
	var edges []Edge
	target := func(outcome string, to *string, synthetic bool) {
		if to != nil && *to != "" {
			edges = append(edges, Edge{From: id, Outcome: outcome, Synthetic: synthetic, Branch: NoBranch, To: *to})
		}
	}
	switch s := stage.(type) {
	case *format.AgentStage:
		for name, o := range s.Outcomes.All() {
			edges = nextEdges(edges, id, name, o.Next)
		}
		target("on_exhausted", s.OnExhausted, true)
	case *format.GateStage:
		for name, o := range s.Outcomes.All() {
			edges = nextEdges(edges, id, name, o.Next)
		}
		target("on_timeout", &s.OnTimeout.Next, true)
	case *format.CheckStage:
		for name, to := range s.Outcomes.All() {
			target(name, &to, false)
		}
	case *format.ActionStage:
		target("next", &s.Next, true)
		target("on_exhausted", s.OnExhausted, true)
	case *format.WaitStage:
		target("next", &s.Next, true)
	}
	return edges
}

// declaredEdges is Edges with every target as the file writes it and no
// default edge: what the references check reads.
func declaredEdges(d *format.Definition) []Edge {
	var edges []Edge
	for id, stage := range d.Stages.All() {
		edges = append(edges, stageEdges(id, stage)...)
	}
	return appendOnCancel(edges, d)
}

// appendOnCancel adds the definition's on_cancel, an edge from the
// pseudo-stage "*", when it names a target.
func appendOnCancel(edges []Edge, d *format.Definition) []Edge {
	if d.OnCancel != nil && *d.OnCancel != "" {
		edges = append(edges, Edge{From: "*", Outcome: "on_cancel", Synthetic: true, Branch: NoBranch, To: *d.OnCancel})
	}
	return edges
}

// handoffStages lists, in definition order, the stages that can hand off to
// the supervisor: by a $supervisor target or one that names the supervisor
// stage, since every entry into it is a hand-off, or by the default failure
// rule. The supervisor is never one. Nil for a definition without a
// supervisor.
func handoffStages(d *format.Definition) []string {
	if d.Supervisor == nil {
		return nil
	}
	sup := d.Supervisor.Stage
	out := []string{}
	for id, stage := range d.Stages.All() {
		if id == sup {
			continue
		}
		if format.DefaultsToSupervisor(d, id) || slices.ContainsFunc(stageEdges(id, stage), func(e Edge) bool {
			return format.IsSupervisorTarget(e.To) || e.To == sup
		}) {
			out = append(out, id)
		}
	}
	return out
}

// Edges lists every transition a definition declares, in stage order and,
// within a stage, in the order the file writes them. An empty target is
// left out: it is reported as a missing next, not as an edge. The
// definition's on_cancel is an edge from the pseudo-stage "*", listed last.
//
// In a definition with a supervisor, $supervisor leads to the supervisor
// stage, and $resume to every stage handoffStages lists, in that order,
// each a Resume edge. A stage that defaults to the supervisor gets a
// Default edge to it where its on_exhausted would be. Without a supervisor
// both names stay as written, so they lead to no stage.
func Edges(d *format.Definition) []Edge {
	if d.Supervisor == nil {
		return declaredEdges(d)
	}
	sup := d.Supervisor.Stage
	handoff := handoffStages(d)
	var edges []Edge
	for id, stage := range d.Stages.All() {
		for _, e := range stageEdges(id, stage) {
			switch {
			case format.IsSupervisorTarget(e.To):
				e.To = sup
				edges = append(edges, e)
			case format.IsResumeTarget(e.To):
				for _, h := range handoff {
					r := e
					r.To, r.Resume = h, true
					edges = append(edges, r)
				}
			default:
				edges = append(edges, e)
			}
		}
		if format.DefaultsToSupervisor(d, id) {
			edges = append(edges, Edge{From: id, Outcome: "on_exhausted", Synthetic: true, Branch: NoBranch, To: sup, Default: true})
		}
	}
	return appendOnCancel(edges, d)
}
