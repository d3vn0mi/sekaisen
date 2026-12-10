package simulate

import (
	"encoding/json"
	"time"

	"github.com/d3vn0mi/sekaisen/checks"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

// Result is what a simulation found.
type Result struct {
	Status store.RunStatus
	// ReachedEnd is true when the run ended on one of the definition's end
	// stages.
	ReachedEnd bool
	// Log is every transition of the run, numbered from 1.
	Log []LogLine
	// Coverage holds the edge ids in definition order; on_cancel is left
	// out.
	Coverage Coverage
	// Problems is what kept the simulation from running as scripted:
	// stalled (nothing is due and the run has not ended), max_steps,
	// completion_refused, progress_refused.
	Problems []string
	// Notes are scripted entries that never took effect because the run
	// moved past them first: worth knowing, not a problem.
	Notes []string
	// Elapsed is the virtual time from the start of the run to the end of
	// the simulation.
	Elapsed time.Duration
}

// LogLine is one transition of a simulated run, in the shape the
// conformance suite compares: no times and no ids but Seq. RunStage is the
// stage id, or "run" for a transition of the run itself.
type LogLine struct {
	Seq      int
	RunStage string
	From     string // empty for a first transition
	To       string
	Event    string
	Outcome  string // empty when the transition has none
	Actor    string
}

// Coverage splits the definition's edges, by key (<stage>.<outcome> or
// <stage>.<outcome>[<branch>], with ">" and the stage it leads to after a
// $resume edge's; see checks.Edge.Key), into those the run followed and
// the rest.
type Coverage struct{ Taken, Untaken []string }

// JSON writes the line as the conformance suite compares it: keys seq,
// run_stage, from, to, event, outcome, actor in that order, from null when
// empty and outcome left out when empty. Strings are written as
// JSON.stringify writes them; through encoding/json they get HTML-escaped.
func (l LogLine) JSON() ([]byte, error) { return format.EncodeJSON(l.object()) }

// MarshalJSON writes the line as JSON does.
func (l LogLine) MarshalJSON() ([]byte, error) { return l.JSON() }

func (l LogLine) object() *format.Object {
	o := format.NewObject()
	o.Set("seq", l.Seq)
	o.Set("run_stage", l.RunStage)
	o.Set("from", nullable(l.From))
	o.Set("to", l.To)
	o.Set("event", l.Event)
	if l.Outcome != "" {
		o.Set("outcome", l.Outcome)
	}
	o.Set("actor", l.Actor)
	return o
}

// JSON writes the result with the reference's keys in its order: status,
// reachedEnd, log, coverage (taken, untaken), problems, notes, elapsedMs.
func (r *Result) JSON() ([]byte, error) {
	log := make([]any, len(r.Log))
	for i, l := range r.Log {
		log[i] = l.object()
	}
	cov := format.NewObject()
	cov.Set("taken", list(r.Coverage.Taken))
	cov.Set("untaken", list(r.Coverage.Untaken))
	o := format.NewObject()
	o.Set("status", string(r.Status))
	o.Set("reachedEnd", r.ReachedEnd)
	o.Set("log", log)
	o.Set("coverage", cov)
	o.Set("problems", list(r.Problems))
	o.Set("notes", list(r.Notes))
	o.Set("elapsedMs", r.Elapsed.Milliseconds())
	return format.EncodeJSON(o)
}

// MarshalJSON writes the result as JSON does.
func (r *Result) MarshalJSON() ([]byte, error) { return r.JSON() }

var (
	_ json.Marshaler = LogLine{}
	_ json.Marshaler = (*Result)(nil)
)

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// list is s as a JSON array, never null.
func list(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

// logLine is a transition as the log shows it.
func logLine(seq int, t store.Transition, stage string) LogLine {
	if stage == "" {
		stage = "run"
	}
	return LogLine{Seq: seq, RunStage: stage, From: t.From, To: t.To, Event: t.Event, Outcome: t.Outcome, Actor: t.Actor}
}

// edgeOf is the key of the declared edge a transition of stage followed,
// if it followed one. A move to the supervisor past the run's hand-off
// budget follows none: it went where no edge of the definition leads.
func edgeOf(t store.Transition, stage string) (string, bool) {
	var detail *format.Object
	if len(t.Detail) > 0 {
		if v, err := format.DecodeJSON(t.Detail); err == nil {
			detail, _ = v.(*format.Object)
		}
	}
	if limit, _ := detail.Get("handoff_limit"); limit == true {
		return "", false
	}
	var label string
	switch t.Event {
	case "stage_completed":
		// An action completes with no outcome; its one edge is next.
		label = t.Outcome
		if label == "" {
			label = "next"
		}
	case "gate_resolved", "gate_passed":
		label = t.Outcome
	case "wait_elapsed":
		label = "next"
	case "gate_timeout":
		label = "on_timeout"
	default:
		if exhausted, _ := detail.Get("exhausted"); exhausted == true {
			label = "on_exhausted"
		}
	}
	if label == "" {
		return "", false
	}
	id := stage + "." + label
	if b, ok := detail.Get("branch"); ok {
		if n, isNumber := b.(float64); isNumber {
			id += "[" + jsonText(n) + "]"
		}
	}
	if resume, _ := detail.Get("resume"); resume == true {
		if next, ok := detail.Get("next"); ok {
			if to, isString := next.(string); isString {
				id += ">" + to
			}
		}
	}
	return id, true
}

// edgeIDs are the key of every edge of def but its on_cancel, in
// definition order.
func edgeIDs(def *format.Definition) []string {
	var ids []string
	for _, e := range checks.Edges(def) {
		if e.From != "*" {
			ids = append(ids, e.Key())
		}
	}
	return ids
}

// CoverageOf splits def's edges into those the transitions followed and the
// rest, each list in definition order and never nil; stageOf names each
// transition's stage, empty for the run's own. It is the coverage Simulate
// reports, for a log read from any store: a run's status shows it too.
func CoverageOf(def *format.Definition, ts []store.Transition, stageOf func(store.Transition) string) Coverage {
	seen := map[string]bool{}
	for _, t := range ts {
		if stage := stageOf(t); stage != "" {
			if id, ok := edgeOf(t, stage); ok {
				seen[id] = true
			}
		}
	}
	c := Coverage{Taken: []string{}, Untaken: []string{}}
	for _, id := range edgeIDs(def) {
		if seen[id] {
			c.Taken = append(c.Taken, id)
		} else {
			c.Untaken = append(c.Untaken, id)
		}
	}
	return c
}
