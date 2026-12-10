package simulate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
)

// ExploreMaxSteps is the ticks one path may take when ExploreOptions.MaxSteps
// is zero: a sound definition's paths need far fewer.
const ExploreMaxSteps = 200

// ExploreOptions bound a search.
type ExploreOptions struct {
	// MaxDepth is the decisions a path may branch at; past them every
	// decision takes its default.
	MaxDepth int
	// MaxPaths is the most paths simulated before the search stops.
	MaxPaths int
	// MaxSteps is the most ticks one path runs before it counts as a step
	// limit; ExploreMaxSteps when zero.
	MaxSteps int

	// noPrune turns pruning off: every decision is branched at, and a run
	// whose defaults bring it back to a state it left goes on to its step
	// limit. Only to show that pruning loses nothing.
	noPrune bool
	// inspect, when set, sees each path's simulation (its store and run
	// id) once the path has run.
	inspect func(*simulation)
}

// The kinds of ExploreProblem.
const (
	// ProblemNoEnd is a run that stopped short of an end stage: it stalled,
	// or failed outside one.
	ProblemNoEnd = "no_end"
	// ProblemPolicy is a deploying stage entered before any operator answer.
	ProblemPolicy = "policy"
	// ProblemStepLimit is a run that would never end: it ran out of steps,
	// or came back to a state it had left with only defaults ahead.
	ProblemStepLimit = "step_limit"
)

// ExploreProblem is one problem a path showed.
type ExploreProblem struct {
	// Path is the choice made at each decision of the run, as
	// <stage>:<choice>.
	Path    []string
	Problem string
	// Stage is, for a policy problem, the deploying stage entered.
	// Otherwise it is the first stage, in definition order, of the loop the
	// run was going round, or the last stage it entered when it was not
	// looping, or empty when it entered none.
	Stage string
}

// ExploreResult is what a search found.
type ExploreResult struct {
	// Paths is the number of paths simulated.
	Paths int
	// Truncated is true when MaxPaths stopped the search with paths left to
	// try.
	Truncated bool
	Problems  []ExploreProblem
	// Coverage is the edges taken on any path, and those taken on none.
	Coverage Coverage
}

// JSON writes the result with the keys paths, truncated, problems (each
// path, problem, stage) and coverage (taken, untaken), in that order. Every
// list is an array, never null.
func (r *ExploreResult) JSON() ([]byte, error) {
	problems := make([]any, len(r.Problems))
	for i, p := range r.Problems {
		o := format.NewObject()
		o.Set("path", list(p.Path))
		o.Set("problem", p.Problem)
		o.Set("stage", p.Stage)
		problems[i] = o
	}
	cov := format.NewObject()
	cov.Set("taken", list(r.Coverage.Taken))
	cov.Set("untaken", list(r.Coverage.Untaken))
	o := format.NewObject()
	o.Set("paths", r.Paths)
	o.Set("truncated", r.Truncated)
	o.Set("problems", problems)
	o.Set("coverage", cov)
	return format.EncodeJSON(o)
}

// choice is one way a decision can go. An outcome keeps its name
// (draft:drafted); an engine ending, a gate's timeout and a failed action
// are marked with ~ (draft:~lost, review:~timeout, publish:~fail).
type choice struct {
	label  string
	answer Answer
	// operator is true for an operator's answer to a gate.
	operator bool
}

// pathStep is a decision a run met: what it could do, what it did, and its
// state.
type pathStep struct {
	choices []choice
	chosen  int
	state   string
}

// explorer is one search: the definition and what is built once for it.
type explorer struct {
	ctx    context.Context
	loaded *format.Loaded
	def    *format.Definition
	terms  []guard.Term
	// deploys are the stages that deploy, in definition order.
	deploys  []string
	prune    bool
	maxSteps int
	inspect  func(*simulation)
	inputs   any
	// choices holds the choices of each decision kind and stage, built once.
	choices map[string][]choice
}

// Explore explores a definition's paths, depth first: at each decision
// every declared outcome, every engine ending an agent turn can have, a
// gate's timeout when it leads somewhere, and an action's failure. Each
// path is a fresh simulation answering its decisions from a prefix of
// choices, then by default (the first outcome, minimal fields). Problems
// are reported with their path; coverage is merged over every path.
//
// A negative option is an error, as is a minimal value that cannot be
// made (inputs: <message> or <stage>:<outcome>: <message>), a generated
// answer the engine refused, and anything Simulate fails with.
func Explore(ctx context.Context, l *format.Loaded, o ExploreOptions) (*ExploreResult, error) {
	e, err := newExplorer(ctx, l, o)
	if err != nil {
		return nil, err
	}
	def := l.Def
	// The shallowest depth each state was branched at.
	branched := map[string]int{}
	taken := map[string]bool{}
	problems := []ExploreProblem{}
	stack := [][]int{{}}
	paths := 0
	truncated := false
	for len(stack) > 0 {
		prefix := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if paths >= o.MaxPaths {
			truncated = true
			break
		}
		steps, r, err := e.runPath(prefix)
		if err != nil {
			return nil, err
		}
		paths++
		for _, id := range r.Coverage.Taken {
			taken[id] = true
		}
		path := make([]string, len(steps))
		for i, s := range steps {
			path[i] = s.choices[s.chosen].label
		}
		for _, p := range problemsOf(def, r) {
			problems = append(problems, ExploreProblem{Path: path, Problem: p.problem, Stage: p.stage})
		}
		// Branch at every decision this run took by default, shallowest
		// first.
		var children [][]int
		last := min(len(steps), o.MaxDepth)
		for depth := len(prefix); depth < last; depth++ {
			step := steps[depth]
			if e.prune {
				if seen, ok := branched[step.state]; ok && seen <= depth {
					break
				}
				branched[step.state] = depth
			}
			for c := range step.choices {
				if c == step.chosen {
					continue
				}
				child := make([]int, depth+1)
				for i, s := range steps[:depth] {
					child[i] = s.chosen
				}
				child[depth] = c
				children = append(children, child)
			}
		}
		slices.Reverse(children)
		stack = append(stack, children...)
	}
	cov := Coverage{Taken: []string{}, Untaken: []string{}}
	for _, id := range edgeIDs(def) {
		if taken[id] {
			cov.Taken = append(cov.Taken, id)
		} else {
			cov.Untaken = append(cov.Untaken, id)
		}
	}
	return &ExploreResult{Paths: paths, Truncated: truncated, Problems: problems, Coverage: cov}, nil
}

// newExplorer checks the options and builds what a search of l needs
// once: its guard terms, its deploying stages and the minimal inputs.
func newExplorer(ctx context.Context, l *format.Loaded, o ExploreOptions) (*explorer, error) {
	switch {
	case l == nil || l.Def == nil:
		return nil, errors.New("explore: no definition")
	case o.MaxDepth < 0:
		return nil, fmt.Errorf("explore: ExploreOptions.MaxDepth must not be negative (%d)", o.MaxDepth)
	case o.MaxPaths < 0:
		return nil, fmt.Errorf("explore: ExploreOptions.MaxPaths must not be negative (%d)", o.MaxPaths)
	case o.MaxSteps < 0:
		return nil, fmt.Errorf("explore: ExploreOptions.MaxSteps must not be negative (%d)", o.MaxSteps)
	}
	def := l.Def
	e := &explorer{
		ctx: ctx, loaded: l, def: def,
		terms:    guardTerms(def),
		prune:    !o.noPrune,
		maxSteps: o.MaxSteps,
		inspect:  o.inspect,
		inputs:   format.NewObject(),
		choices:  map[string][]choice{},
	}
	if e.maxSteps == 0 {
		e.maxSteps = ExploreMaxSteps
	}
	for id, stage := range def.Stages.All() {
		if a, ok := stage.(*format.AgentStage); ok && a.Deploys != nil && *a.Deploys {
			e.deploys = append(e.deploys, id)
		}
	}
	if def.Inputs != nil {
		v, err := minimal(ctx, "inputs", def.Inputs)
		if err != nil {
			return nil, err
		}
		e.inputs = v
	}
	return e, nil
}

// runPath simulates one path: prefix[i] answers decision i, defaults
// answer the rest.
func (e *explorer) runPath(prefix []int) ([]pathStep, *Result, error) {
	var steps []pathStep
	defaultStates := map[string]bool{}
	answered := false
	// Deploying stages entered before any operator answer.
	ungated := map[string]bool{}
	decide := func(d Decision) (Answer, bool, error) {
		choices, err := e.choicesOf(d)
		if err != nil {
			return Answer{}, false, err
		}
		depth := len(steps)
		chosen := 0
		if depth < len(prefix) {
			chosen = prefix[depth]
		}
		if chosen >= len(choices) {
			return Answer{}, false, nil
		}
		c := choices[chosen]
		if !answered {
			for _, id := range e.deploys {
				if d.Guard.Attempts(id) > 0 {
					ungated[id] = true
				}
			}
		}
		state, err := e.stateOf(d, answered, ungated)
		if err != nil {
			return Answer{}, false, err
		}
		steps = append(steps, pathStep{choices: choices, chosen: chosen, state: state})
		if c.operator {
			answered = true
		}
		if e.prune && depth >= len(prefix) {
			// Defaults from a state already left come back to it for ever.
			if defaultStates[state] {
				d.Stop()
			}
			defaultStates[state] = true
		}
		return c.answer, true, nil
	}
	script := &Script{
		Inputs:  e.inputs,
		Stages:  &format.Map[[]Visit]{},
		Checks:  &format.Map[[]string]{},
		Actions: &format.Map[[]bool]{},
		Facts:   &format.Map[[]bool]{},
	}
	r, sim, err := simulate(e.ctx, e.loaded, script, Options{MaxSteps: e.maxSteps, Decide: decide})
	if err != nil {
		return nil, nil, err
	}
	if e.inspect != nil {
		e.inspect(sim)
	}
	for _, p := range r.Problems {
		if strings.HasPrefix(p, "completion_refused") {
			return nil, nil, errors.New("explore: a generated answer was refused: " + p)
		}
	}
	return steps, r, nil
}

type foundProblem struct{ problem, stage string }

// problemsOf is the problems one simulated path shows, each with its
// stage: a policy problem per ungated deploy, then a step limit or no end.
func problemsOf(def *format.Definition, r *Result) []foundProblem {
	var out []foundProblem
	for _, stage := range deployedUngated(def, r) {
		out = append(out, foundProblem{ProblemPolicy, stage})
	}
	stage := stuckAt(def, r)
	limited := slices.ContainsFunc(r.Problems, func(p string) bool {
		return strings.HasPrefix(p, "max_steps:") || strings.HasPrefix(p, "stopped:")
	})
	switch {
	case limited:
		out = append(out, foundProblem{ProblemStepLimit, stage})
	case !r.ReachedEnd:
		out = append(out, foundProblem{ProblemNoEnd, stage})
	}
	return out
}

// stuckAt is where a run that did not end is stuck: the stage of the loop
// it was going round that comes first in the definition, or the last stage
// it entered when it was not looping. It depends on the loop alone, not on
// when the loop was noticed.
func stuckAt(def *format.Definition, r *Result) string {
	// Stages in the order they were entered; a retry is not a new entry.
	var entered []string
	for _, line := range r.Log {
		if line.Event != "stage_submitted" || line.RunStage == "run" {
			continue
		}
		if len(entered) == 0 || entered[len(entered)-1] != line.RunStage {
			entered = append(entered, line.RunStage)
		}
	}
	if len(entered) == 0 {
		return ""
	}
	last := entered[len(entered)-1]
	// One round of the loop: everything entered since the last stage's
	// previous entry.
	before := len(entered) - 2
	for before >= 0 && entered[before] != last {
		before--
	}
	if before < 0 {
		return last
	}
	loop := map[string]bool{}
	for _, id := range entered[before+1:] {
		loop[id] = true
	}
	for _, id := range def.Stages.Keys() {
		if loop[id] {
			return id
		}
	}
	return last
}

// deployedUngated is every deploying stage entered before any operator
// answered a gate, once each, in the order first entered.
func deployedUngated(def *format.Definition, r *Result) []string {
	var found []string
	answered := false
	for _, line := range r.Log {
		stage, _ := def.Stages.Get(line.RunStage)
		if g, ok := stage.(*format.GateStage); ok && line.Event == "gate_resolved" && g.Who == format.WhoOperator {
			answered = true
		}
		if a, ok := stage.(*format.AgentStage); ok && line.Event == "stage_submitted" &&
			a.Deploys != nil && *a.Deploys && !answered && !slices.Contains(found, line.RunStage) {
			found = append(found, line.RunStage)
		}
	}
	return found
}

// stateOf is everything that decides how the run goes on from a decision,
// and what it will be reported for: where it is, its retry and turn, the
// value of every term a guard reads, whether an operator has answered, and
// which deploying stages it already entered without one. With a supervisor
// it is also how many hand-offs the run has made, which decides whether the
// next one enters the supervisor, and where $resume leads. Two decisions
// with the same key must have the same future; the key has to name
// everything the engine chooses a route by, or pruning hides paths.
func (e *explorer) stateOf(d Decision, answered bool, ungated map[string]bool) (string, error) {
	values := make([]any, len(e.terms))
	for i, t := range e.terms {
		switch t.Kind {
		case guard.KindCount:
			values[i] = d.Guard.Count(t.Stage, t.Name)
		case guard.KindAttempts:
			values[i] = d.Guard.Attempts(t.Stage)
		default:
			v, ok := d.Guard.Field(t.Stage, t.Name)
			if !ok {
				absent := format.NewObject()
				absent.Set("undefined", true)
				v = absent
			}
			values[i] = v
		}
	}
	gone := []any{}
	for _, id := range e.deploys {
		if ungated[id] {
			gone = append(gone, id)
		}
	}
	state := []any{d.Kind, d.Stage, d.RetryIndex, d.TurnsUsed, values, answered, gone}
	if sup := e.def.Supervisor; sup != nil {
		if view, ok := d.Guard.(*guardView); ok {
			n, resume := view.handoffs(sup.Stage)
			state = append(state, n, resume)
		}
	}
	key, err := format.EncodeJSON(state)
	return string(key), err
}

// guardTerms is every count, attempts and field term the guards of the
// definition's agent and gate branches read, once each, in first-seen
// order. A guard that does not parse adds none: it fails the run where it
// is met.
func guardTerms(def *format.Definition) []guard.Term {
	terms := []guard.Term{}
	for _, stage := range def.Stages.All() {
		var outcomes *format.Map[format.Outcome]
		switch s := stage.(type) {
		case *format.AgentStage:
			outcomes = &s.Outcomes
		case *format.GateStage:
			outcomes = &s.Outcomes
		default:
			continue
		}
		for _, o := range outcomes.All() {
			for _, b := range o.Next.Branches {
				if b.If == nil {
					continue
				}
				n, err := guard.Parse(*b.If)
				if err != nil {
					continue
				}
				for _, t := range guard.References(n).Terms {
					if !slices.Contains(terms, t) {
						terms = append(terms, t)
					}
				}
			}
		}
	}
	return terms
}

// choicesOf is the ways a decision can go, default first, built the first
// time its kind meets its stage.
func (e *explorer) choicesOf(d Decision) ([]choice, error) {
	key := d.Kind + ":" + d.Stage
	if c, ok := e.choices[key]; ok {
		return c, nil
	}
	c, err := e.buildChoices(d.Kind, d.Stage)
	if err != nil {
		return nil, err
	}
	e.choices[key] = c
	return c, nil
}

// endings are the engine endings an agent turn can have, in the order they
// are tried; timeout only under a deadline.
func endings(a *format.AgentStage) []string {
	if a.Deadline == nil {
		return []string{"no_result", "turn_error", "lost", "usage_limited"}
	}
	return []string{"no_result", "turn_error", "timeout", "lost", "usage_limited"}
}

func (e *explorer) buildChoices(kind, id string) ([]choice, error) {
	stage, _ := e.def.Stages.Get(id)
	label := func(l string) string { return id + ":" + l }
	gate, isGate := stage.(*format.GateStage)
	timesOut := isGate && gate.OnTimeout.Next != ""
	var out []choice
	switch kind {
	case DecisionTurn:
		agent, ok := stage.(*format.AgentStage)
		if !ok {
			return nil, nil
		}
		for name, o := range agent.Outcomes.All() {
			fields := format.NewObject()
			if o.Fields != nil {
				v, err := minimal(e.ctx, id+":"+name, o.Fields)
				if err != nil {
					return nil, err
				}
				obj, ok := v.(*format.Object)
				if !ok {
					return nil, fmt.Errorf("%s:%s: the minimal fields are not an object", id, name)
				}
				fields = obj
			}
			out = append(out, choice{label: label(name), answer: Answer{
				Kind: KindOutcome, Visit: Visit{Kind: KindOutcome, Outcome: name, Fields: fields},
			}})
		}
		for _, ending := range endings(agent) {
			out = append(out, choice{label: label("~" + ending), answer: Answer{
				Kind: KindEnding, Visit: Visit{Kind: KindEnding, Ending: ending},
			}})
		}
	case DecisionGate:
		if !isGate {
			return nil, nil
		}
		for _, name := range gate.Outcomes.Keys() {
			out = append(out, choice{label: label(name), operator: true, answer: Answer{
				Kind: KindResolve, Visit: Visit{Kind: KindResolve, Outcome: name},
			}})
		}
		if timesOut {
			out = append(out, choice{label: label("~timeout"), answer: Answer{
				Kind: KindEnding, Visit: Visit{Kind: KindEnding, Ending: "timeout"},
			}})
		}
	case DecisionPoll:
		if !isGate || gate.Outcomes.Len() == 0 {
			return nil, nil
		}
		out = append(out, choice{label: label(gate.Outcomes.Keys()[0]), answer: Answer{Kind: AnswerPoll, Holds: true}})
		if timesOut {
			out = append(out, choice{label: label("~timeout"), answer: Answer{Kind: AnswerPoll, Holds: false}})
		}
	case DecisionCheck:
		check, ok := stage.(*format.CheckStage)
		if !ok {
			return nil, nil
		}
		for _, name := range check.Outcomes.Keys() {
			out = append(out, choice{label: label(name), answer: Answer{Kind: AnswerCheck, Outcome: name}})
		}
	case DecisionAction:
		out = []choice{
			{label: label("ok"), answer: Answer{Kind: AnswerAction, OK: true}},
			{label: label("~fail"), answer: Answer{Kind: AnswerAction, OK: false}},
		}
	}
	return out, nil
}

// minimal is the minimal value of a schema; an error names what it is for.
func minimal(ctx context.Context, what string, schema *format.Schema) (any, error) {
	v, err := minimalFields(ctx, schema)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return v, nil
}
