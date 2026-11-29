package checks

import (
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

// Edges lists every transition a definition declares, in stage order and,
// within a stage, in the order the file writes them. An empty target is
// left out: it is reported as a missing next, not as an edge. The
// definition's on_cancel is an edge from the pseudo-stage "*", listed last.
func Edges(d *format.Definition) []Edge {
	var edges []Edge
	target := func(from, outcome string, to *string, synthetic bool) {
		if to != nil && *to != "" {
			edges = append(edges, Edge{From: from, Outcome: outcome, Synthetic: synthetic, Branch: NoBranch, To: *to})
		}
	}
	for id, stage := range d.Stages.All() {
		switch s := stage.(type) {
		case *format.AgentStage:
			for name, o := range s.Outcomes.All() {
				edges = nextEdges(edges, id, name, o.Next)
			}
			target(id, "on_exhausted", s.OnExhausted, true)
		case *format.GateStage:
			for name, o := range s.Outcomes.All() {
				edges = nextEdges(edges, id, name, o.Next)
			}
			target(id, "on_timeout", &s.OnTimeout.Next, true)
		case *format.CheckStage:
			for name, to := range s.Outcomes.All() {
				target(id, name, &to, false)
			}
		case *format.ActionStage:
			target(id, "next", &s.Next, true)
			target(id, "on_exhausted", s.OnExhausted, true)
		case *format.WaitStage:
			target(id, "next", &s.Next, true)
		}
	}
	target("*", "on_cancel", d.OnCancel, true)
	return edges
}
