package checks

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
	"github.com/d3vn0mi/sekaisen/host"
)

// placeholder finds a `{{ name }}` placeholder in a brief or a gate prompt.
// The braces hold no brace; the name is what they hold, trimmed of
// whitespace as JavaScript's trim does (see isJSSpace).
var placeholder = regexp.MustCompile(`\{\{([^{}]*)\}\}`)

// isJSSpace reports whether r is whitespace to JavaScript's \s and trim:
// the WhiteSpace and LineTerminator code points. Go's \s and unicode.IsSpace
// each differ from that set.
func isJSSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// dominators maps each stage reachable from start to the stages that lie on
// every path from start to it, itself excluded. A stage that cannot be
// reached has no entry. Only declared edges count, and the run's cancel
// path is not a path from start.
func dominators(d *format.Definition) map[string]map[string]bool {
	adj := map[string][]string{}
	for _, e := range Edges(d) {
		if _, ok := d.Stages.Get(e.To); e.From == "*" || !ok {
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

// referenceFindings reports, in this order: a missing start and on_cancel;
// for each edge, a missing target and then what its guard gets wrong; then,
// stage by stage, an unregistered check, action or fact, a missing brief,
// and the placeholders of briefs and gate prompts.
func referenceFindings(l *format.Loaded, reg *host.Registry, unregisteredAs diag.Severity) []diag.Finding {
	d := l.Def
	r := &references{d: d, unregisteredAs: unregisteredAs}
	if !r.exists(d.Start) {
		r.report(diag.Error, "", "start: stage "+d.Start+" does not exist")
	}
	if d.OnCancel != nil && !r.exists(*d.OnCancel) {
		r.report(diag.Error, "", "onCancel: target "+*d.OnCancel+" does not exist")
	}

	for _, e := range Edges(d) {
		if e.From == "*" {
			continue
		}
		if !r.exists(e.To) {
			var label string
			switch {
			case e.Outcome == "on_timeout":
				label = "onTimeout"
			case e.Outcome == "on_exhausted":
				label = "onExhausted"
			case e.Branch == NoBranch:
				label = "outcome " + e.Outcome
			default:
				label = "outcome " + e.Outcome + " branch " + strconv.Itoa(e.Branch)
			}
			r.report(diag.Error, e.From, "stage "+e.From+" "+label+": next target "+e.To+" does not exist")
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

// scan checks each distinct placeholder of a text rendered at run time for
// stage id: it must name an input, a value the engine fills in, or a field
// of an existing stage, which should lie on every path to id.
func (r *references) scan(text, label, id string, doms map[string]map[string]bool) {
	seen := map[string]bool{}
	for _, m := range placeholder.FindAllStringSubmatch(text, -1) {
		name := strings.TrimFunc(m[1], isJSSpace)
		if seen[name] {
			continue
		}
		seen[name] = true
		// Names the engine itself fills in at render time.
		if name == "run.id" || name == "stage.outcomes" {
			continue
		}
		head, _, dotted := strings.Cut(name, ".")
		shown := label + ": placeholder {{" + name + "}}"
		if head == "inputs" && dotted {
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
