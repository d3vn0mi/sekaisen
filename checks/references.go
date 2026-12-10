package checks

import (
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
	"github.com/d3vn0mi/sekaisen/host"
)

// dominators maps each stage reachable from start to the stages that lie on
// every path from start to it, itself excluded. A stage that cannot be
// reached has no entry. Only declared edges count, and the run's cancel
// path is not a path from start. A $resume edge does not count either: it
// returns only to a stage the run has already reached.
func dominators(d *format.Definition) map[string]map[string]bool {
	adj := map[string][]string{}
	for _, e := range Edges(d) {
		if _, ok := d.Stages.Get(e.To); e.From == "*" || e.Resume || !ok {
			continue
		}
		adj[e.From] = append(adj[e.From], e.To)
	}
	reach := func(skip string, skipping bool) map[string]bool {
		seen := map[string]bool{}
		if _, ok := d.Stages.Get(d.Start); !ok || (skipping && d.Start == skip) {
			return seen
		}
		stack := []string{d.Start}
		for len(stack) > 0 {
			s := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[s] {
				continue
			}
			seen[s] = true
			for _, n := range adj[s] {
				if !skipping || n != skip {
					stack = append(stack, n)
				}
			}
		}
		return seen
	}
	all := reach("", false)
	doms := make(map[string]map[string]bool, len(all))
	for t := range all {
		doms[t] = map[string]bool{}
	}
	for s := range all {
		without := reach(s, true)
		for t := range all {
			if t != s && !without[t] {
				doms[t][s] = true
			}
		}
	}
	return doms
}

// references checks what a definition names: targets, guards, host
// functions, briefs and placeholders.
type references struct {
	d              *format.Definition
	unregisteredAs diag.Severity
	out            []diag.Finding
}

func (r *references) report(sev diag.Severity, stage, message string) {
	r.out = append(r.out, diag.Finding{Check: "references", Severity: sev, Stage: stage, Message: message})
}

func (r *references) exists(id string) bool {
	_, ok := r.d.Stages.Get(id)
	return ok
}

// referenceFindings reports, in this order: a missing start and on_cancel,
// and a supervisor that names no agent stage or is the start or on_cancel
// stage; for each edge as written, a missing target or a misplaced $supervisor or
// $resume, and then what its guard gets wrong; then, stage by stage, an
// unregistered check, action or fact, a missing brief, and the
// placeholders of briefs and gate prompts.
func referenceFindings(l *format.Loaded, reg *host.Registry, unregisteredAs diag.Severity) []diag.Finding {
	d := l.Def
	r := &references{d: d, unregisteredAs: unregisteredAs}
	if !r.exists(d.Start) {
		r.report(diag.Error, "", "start: stage "+d.Start+" does not exist")
	}
	if d.OnCancel != nil && !r.exists(*d.OnCancel) {
		r.report(diag.Error, "", "onCancel: target "+*d.OnCancel+" does not exist")
	}
	if d.Supervisor != nil {
		st, ok := d.Stages.Get(d.Supervisor.Stage)
		if !ok {
			r.report(diag.Error, "", "supervisor: stage "+d.Supervisor.Stage+" does not exist")
		} else if _, agent := st.(*format.AgentStage); !agent {
			r.report(diag.Error, "", "supervisor: stage "+d.Supervisor.Stage+" is not an agent stage")
		}
		// A run that started there would have no hand-off to read or resume.
		if ok && d.Supervisor.Stage == d.Start {
			r.report(diag.Error, "", "supervisor: stage "+d.Supervisor.Stage+" cannot be the start stage")
		}
		if ok && d.OnCancel != nil && d.Supervisor.Stage == *d.OnCancel {
			r.report(diag.Error, "", "supervisor: stage "+d.Supervisor.Stage+" cannot be the on_cancel stage")
		}
	}

	reach, measured := supervisorReach(d)
	for _, e := range declaredEdges(d) {
		if e.From == "*" {
			continue
		}
		switch {
		case format.IsSupervisorTarget(e.To), format.IsResumeTarget(e.To):
			r.dollar(e, reach, measured)
		case d.Supervisor != nil && e.From == d.Supervisor.Stage && e.To == e.From:
			// Entering the supervisor is a hand-off; from itself it would
			// record the supervisor as the stage $resume goes back to.
			r.report(diag.Error, e.From, "stage "+e.From+" "+edgeLabel(e)+": next target "+e.To+" is the supervisor itself")
		case !r.exists(e.To):
			r.report(diag.Error, e.From, "stage "+e.From+" "+edgeLabel(e)+": next target "+e.To+" does not exist")
		}
		if e.Guard != nil {
			r.guard(e)
		}
	}

	doms := dominators(d)
	for id, stage := range d.Stages.All() {
		switch s := stage.(type) {
		case *format.CheckStage:
			_, ok := reg.Check(s.Check)
			r.registered(ok, "check", s.Check, id)
		case *format.ActionStage:
			_, ok := reg.Action(s.Action)
			r.registered(ok, "action", s.Action, id)
		case *format.GateStage:
			if s.Poll != nil {
				_, ok := reg.Fact(s.Poll.Fact)
				r.registered(ok, "fact", s.Poll.Fact, id)
			}
			if s.Prompt != nil {
				r.scan(*s.Prompt, "gate prompt", id, doms)
			}
		case *format.AgentStage:
			text, ok := l.Briefs[s.Brief]
			if !ok {
				r.report(diag.Error, id, "brief "+s.Brief+" does not exist")
				continue
			}
			r.scan(text, "brief "+s.Brief, id, doms)
		}
	}
	return r.out
}

// edgeLabel names an edge in a message: onTimeout, onExhausted, outcome x,
// or outcome x branch n.
func edgeLabel(e Edge) string {
	switch {
	case e.Outcome == "on_timeout":
		return "onTimeout"
	case e.Outcome == "on_exhausted":
		return "onExhausted"
	case e.Branch == NoBranch:
		return "outcome " + e.Outcome
	}
	return "outcome " + e.Outcome + " branch " + strconv.Itoa(e.Branch)
}

// supervisorReach is the supervisor's reach, where $resume may stand: the
// supervisor and every stage reached from it by edges other than $resume
// without passing a stage that hands off, which is outside the reach
// itself, and which the supervisor dominates: no way from start or
// on_cancel leads there without passing the supervisor, so a run that gets
// there has a hand-off to resume. measured is false when the definition has
// no supervisor or it names no agent stage; nothing is measured against the
// reach then.
func supervisorReach(d *format.Definition) (reach map[string]bool, measured bool) {
	if d.Supervisor == nil {
		return nil, false
	}
	sup := d.Supervisor.Stage
	if st, ok := d.Stages.Get(sup); !ok {
		return nil, false
	} else if _, agent := st.(*format.AgentStage); !agent {
		return nil, false
	}
	handsOff := map[string]bool{}
	for _, id := range handoffStages(d) {
		handsOff[id] = true
	}
	adj := map[string][]string{}
	for _, e := range Edges(d) {
		if !e.Resume {
			adj[e.From] = append(adj[e.From], e.To)
		}
	}
	reach = map[string]bool{}
	stack := []string{sup}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if reach[n] {
			continue
		}
		if _, ok := d.Stages.Get(n); !ok || handsOff[n] {
			continue
		}
		reach[n] = true
		stack = append(stack, adj[n]...)
	}
	// Take out what a run reaches without the supervisor.
	stack = []string{d.Start}
	if d.OnCancel != nil {
		stack = append(stack, *d.OnCancel)
	}
	bypass := map[string]bool{}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n == sup || bypass[n] {
			continue
		}
		bypass[n] = true
		delete(reach, n)
		stack = append(stack, adj[n]...)
	}
	return reach, true
}

// dollar reports a $supervisor or $resume target that cannot stand where
// it is: either one in a definition without a supervisor; $supervisor on an
// edge of the supervisor itself; $resume on an edge that is not an outcome,
// or on a stage outside the supervisor's reach.
func (r *references) dollar(e Edge, reach map[string]bool, measured bool) {
	where := "stage " + e.From + " " + edgeLabel(e) + ": next target " + e.To
	switch {
	case r.d.Supervisor == nil:
		r.report(diag.Error, e.From, where+", but the pipeline has no supervisor")
	case format.IsSupervisorTarget(e.To):
		if e.From == r.d.Supervisor.Stage {
			r.report(diag.Error, e.From, where+" is the supervisor itself")
		}
	case e.Synthetic:
		r.report(diag.Error, e.From, where+" is allowed only on an outcome")
	case measured && !reach[e.From]:
		r.report(diag.Error, e.From, where+" is outside the supervisor's reach")
	}
}

// guard reports a guard that does not parse; else each count of an
// undeclared outcome and each attempts of a stage that is neither an agent
// nor an action, term by term in source order, and then each unknown stage
// the guard names.
func (r *references) guard(e Edge) {
	where := "stage " + e.From + " outcome " + e.Outcome + " branch " + strconv.Itoa(e.Branch)
	ast, err := guard.Parse(*e.Guard)
	if err != nil {
		r.report(diag.Error, e.From, where+": "+err.Error())
		return
	}
	refs := guard.References(ast)
	for _, t := range refs.Terms {
		st, ok := r.d.Stages.Get(t.Stage)
		if !ok {
			continue
		}
		switch t.Kind {
		case guard.KindCount:
			if !declares(st, t.Name) {
				r.report(diag.Error, e.From, where+": guard counts undeclared outcome "+t.Stage+"."+t.Name)
			}
		case guard.KindAttempts:
			switch st.(type) {
			case *format.AgentStage, *format.ActionStage:
			default:
				r.report(diag.Error, e.From, where+": guard attempts names stage "+t.Stage+", which is not an agent or action stage")
			}
		}
	}
	for _, s := range refs.Stages {
		if !r.exists(s) {
			r.report(diag.Error, e.From, where+": guard names unknown stage "+s)
		}
	}
}

// declares reports whether the stage declares the outcome; only agent, gate
// and check stages declare any.
func declares(stage format.Stage, outcome string) bool {
	var ok bool
	switch s := stage.(type) {
	case *format.AgentStage:
		_, ok = s.Outcomes.Get(outcome)
	case *format.GateStage:
		_, ok = s.Outcomes.Get(outcome)
	case *format.CheckStage:
		_, ok = s.Outcomes.Get(outcome)
	}
	return ok
}

// registered reports a check, action or fact the host has not registered,
// with the severity the caller chose.
func (r *references) registered(known bool, kind, name, id string) {
	if known {
		return
	}
	sev := diag.Error
	if r.unregisteredAs == diag.Warning {
		sev = diag.Warning
	}
	r.report(sev, id, kind+" "+name+" is not registered by the host")
}

// handoffValues are the names a handoff placeholder may read.
var handoffValues = map[string]bool{
	"stage": true, "ending": true, "outcome": true, "reason": true, "attempts": true, "fields": true,
}

// scan checks each distinct placeholder of a text rendered at run time for
// stage id: it must name an input, a value the engine fills in (the
// hand-off's only in a pipeline with a supervisor), or a field of an
// existing stage, which should lie on every path to id.
func (r *references) scan(text, label, id string, doms map[string]map[string]bool) {
	seen := map[string]bool{}
	for _, p := range format.Placeholders(text) {
		name := p.Name
		if seen[name] {
			continue
		}
		seen[name] = true
		// Names the engine itself fills in at render time.
		if name == "run.id" || name == "stage.outcomes" {
			continue
		}
		head, rest, dotted := strings.Cut(name, ".")
		shown := label + ": placeholder {{" + name + "}}"
		if head == "inputs" && dotted {
			continue
		}
		// The latest hand-off, which only a pipeline with a supervisor has.
		if head == "handoff" && dotted && r.d.Supervisor != nil {
			if !handoffValues[rest] {
				r.report(diag.Error, id, shown+" is not a hand-off value")
			}
			continue
		}
		if !dotted || !r.exists(head) {
			r.report(diag.Error, id, shown+" names neither inputs nor a stage")
			continue
		}
		if dom, ok := doms[id]; ok && head != id && !dom[head] {
			r.report(diag.Warning, id, shown+" names stage "+head+", which is not on every path to "+id)
		}
	}
}
