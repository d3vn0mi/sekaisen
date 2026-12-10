package checks

import (
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
)

// reach is every stage reachable from roots along adj.
func reach(roots []string, adj map[string][]string) map[string]bool {
	seen := map[string]bool{}
	queue := append([]string(nil), roots...)
	for len(queue) > 0 {
		s := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if seen[s] {
			continue
		}
		seen[s] = true
		queue = append(queue, adj[s]...)
	}
	return seen
}

// graphFindings checks the structure of the stage graph. Guards are ignored:
// any declared edge counts, and a stage that can fail without its own
// on_exhausted leads to the supervisor, or for the supervisor itself and in
// a pipeline without one to the first failed end, an edge the file does not
// write out. It reports, in three passes: agent and gate stages without an
// exit or a next, or whose branch list ends with a guard; stages not
// reachable from start or on_cancel; and reachable stages from which no end
// can be reached.
func graphFindings(l *format.Loaded) []diag.Finding {
	d := l.Def
	var out []diag.Finding
	report := func(stage, message string) {
		out = append(out, diag.Finding{Check: "graph", Severity: diag.Error, Stage: stage, Message: message})
	}
	exists := func(id string) bool {
		_, ok := d.Stages.Get(id)
		return ok
	}

	// resume marks a $resume edge: it returns only to a stage the run has
	// already reached, so it makes no stage reachable from start.
	type link struct {
		from, to string
		resume   bool
	}
	var links []link
	for _, e := range Edges(d) {
		if exists(e.To) {
			links = append(links, link{e.From, e.To, e.Resume})
		}
	}
	if failed, ok := format.FailedEnd(d); ok {
		for id, stage := range d.Stages.All() {
			// A stage that defaults to the supervisor has its Default edge.
			if format.CanFail(stage) && format.OnExhausted(stage) == nil && (d.Supervisor == nil || id == d.Supervisor.Stage) {
				links = append(links, link{id, failed, false})
			}
		}
	}

	for id, stage := range d.Stages.All() {
		var outcomes *format.Map[format.Outcome]
		switch s := stage.(type) {
		case *format.AgentStage:
			outcomes = &s.Outcomes
		case *format.GateStage:
			outcomes = &s.Outcomes
		default:
			continue
		}
		if outcomes.Len() == 0 {
			report(id, "stage "+id+" has no exit")
		}
		for name, o := range outcomes.All() {
			b := o.Next.Branches
			switch {
			case b == nil && o.Next.Stage == "", b != nil && len(b) == 0:
				report(id, "stage "+id+" outcome "+name+" has no next")
			case len(b) > 0 && b[len(b)-1].If != nil:
				report(id, "stage "+id+" outcome "+name+": the last branch must be unconditional")
			}
		}
	}

	forward := map[string][]string{}
	backward := map[string][]string{}
	for _, k := range links {
		if !k.resume {
			forward[k.from] = append(forward[k.from], k.to)
		}
		backward[k.to] = append(backward[k.to], k.from)
	}
	var roots []string
	if exists(d.Start) {
		roots = append(roots, d.Start)
	}
	if d.OnCancel != nil && exists(*d.OnCancel) {
		roots = append(roots, *d.OnCancel)
	}
	reachable := reach(roots, forward)
	ids := d.Stages.Keys()
	for _, id := range ids {
		if !reachable[id] {
			report(id, "stage "+id+" is not reachable from start")
		}
	}
	var ends []string
	for id, stage := range d.Stages.All() {
		if _, ok := stage.(*format.EndStage); ok {
			ends = append(ends, id)
		}
	}
	canEnd := reach(ends, backward)
	for _, id := range ids {
		if reachable[id] && !canEnd[id] {
			report(id, "no end is reachable from stage "+id)
		}
	}
	return out
}
