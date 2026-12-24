package simulate

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
)

// Script is what each simulated turn, gate and host function answers.
// Entries are used in order; once a list runs out, an agent turn completes
// with its stage's first outcome and the smallest fields that outcome
// accepts, an operator gate is resolved with its first outcome, a check
// returns its stage's first outcome, an action succeeds and a fact holds.
type Script struct {
	// Inputs are the run's inputs, decoded; an empty object when absent.
	Inputs any
	// Stages holds, by stage id in file order, one entry per turn the
	// harness starts (agent) or per opening (gate).
	Stages *format.Map[[]Visit]
	// Checks holds, by check name, the outcome of each call.
	Checks *format.Map[[]string]
	// Actions holds, by action name, whether each call succeeds.
	Actions *format.Map[[]bool]
	// Facts holds, by fact name, the answer of each poll.
	Facts *format.Map[[]bool]
	// Cancel cancels the run this long after it starts, if it has not ended
	// by then; nil when the script does not cancel.
	Cancel *time.Duration
}

// The kinds of Visit.
const (
	KindOutcome  = "outcome"
	KindProgress = "progress"
	KindEnding   = "ending"
	KindResolve  = "resolve"
	KindAsks     = "asks"
)

// Visit is one entry of a stage. It takes effect After the turn starts or
// the gate opens.
type Visit struct {
	// Kind is KindOutcome, KindProgress, KindEnding, KindResolve or
	// KindAsks.
	Kind string
	// Outcome is the outcome to complete with (KindOutcome) or to resolve
	// the gate with (KindResolve).
	Outcome string
	// Fields are the completion's fields (KindOutcome); empty when absent.
	Fields *format.Object
	// Note is the checkpoint a progress entry saves (KindProgress).
	Note string
	// Ending is how the turn ends (KindEnding): no_result, lost, timeout,
	// usage_limited or turn_error; a gate's only ending is timeout.
	Ending string
	After  time.Duration
	// Resets is how long after the turn's end a usage limit lifts; only
	// with usage_limited, nil when not given.
	Resets *time.Duration
	// Question is what the turn asks a person (KindAsks).
	Question string
	// Answer is how the simulator answers the question (KindAsks); nil
	// when it never does.
	Answer *ScriptAnswer
}

// ScriptAnswer is the simulator's answer to a turn's question: Text, After
// the question was asked.
type ScriptAnswer struct {
	Text  string
	After time.Duration
}

// ScriptError is a script that cannot be used; Problems lists every
// reason, in file order.
type ScriptError struct{ Problems []string }

func (e *ScriptError) Error() string { return strings.Join(e.Problems, "\n") }

// simEndings are the endings a simulated agent turn can have.
var simEndings = []string{"no_result", "lost", "timeout", "usage_limited", "turn_error"}

var (
	topKeys   = []string{"stages", "facts", "checks", "actions", "inputs", "cancel"}
	visitKeys = []string{"outcome", "ending", "progress", "resolve", "asks", "fields", "after", "resets", "answer"}
	kindKeys  = []string{KindOutcome, KindEnding, KindProgress, KindResolve, KindAsks}
)

// ParseScript reads a YAML script and checks it against def: every stage,
// outcome, ending, host name and duration it names must exist, the fields
// of each outcome must be valid for it, and its inputs must satisfy the
// definition's. A script with problems is a *ScriptError listing every one;
// any other error means a check could not be made (a schema the validator
// refuses, a validation that cannot finish).
func ParseScript(data []byte, def *format.Definition) (*Script, error) {
	raw, err := format.DecodeYAML(data)
	if err != nil {
		return nil, &ScriptError{Problems: []string{"yaml: " + strings.TrimPrefix(err.Error(), "yaml: ")}}
	}
	if raw == nil {
		raw = format.NewObject()
	}
	top, ok := raw.(*format.Object)
	if !ok {
		return nil, &ScriptError{Problems: []string{"a script must be a mapping"}}
	}
	p := &parser{def: def}
	for _, key := range top.Keys() {
		if !slices.Contains(topKeys, key) {
			p.problem("unknown key " + key)
		}
	}
	s := &Script{}
	if s.Stages, err = p.stages(section(top, "stages")); err != nil {
		return nil, err
	}
	s.Actions = readLists(p, section(top, "actions"), "actions", hostNames(def, "action"), "no action stage runs ",
		func(v any, _ string) (bool, string) {
			switch v {
			case "ok":
				return true, ""
			case "fail":
				return false, ""
			}
			return false, jsonText(v) + " is neither ok nor fail"
		})
	s.Checks = readLists(p, section(top, "checks"), "checks", hostNames(def, "check"), "no check stage runs ",
		func(v any, name string) (string, string) { return checkOutcome(def, name, v) })
	s.Facts = readLists(p, section(top, "facts"), "facts", hostNames(def, "fact"), "no gate polls ",
		func(v any, _ string) (bool, string) {
			if b, ok := v.(bool); ok {
				return b, ""
			}
			return false, jsonText(v) + " is not true or false"
		})
	s.Inputs = format.NewObject()
	if v, ok := top.Get("inputs"); ok {
		s.Inputs = v
	}
	s.Cancel = p.cancel(section(top, "cancel"))
	if err := p.inputs(s.Inputs); err != nil {
		return nil, err
	}
	if len(p.problems) > 0 {
		return nil, &ScriptError{Problems: p.problems}
	}
	return s, nil
}

// section is a top-level section's value; nil when absent or null.
func section(top *format.Object, key string) any {
	v, _ := top.Get(key)
	return v
}

type parser struct {
	def      *format.Definition
	problems []string
}

func (p *parser) problem(text string) { p.problems = append(p.problems, text) }

func (p *parser) inputs(v any) error {
	var errs []string
	if p.def.Inputs != nil {
		var err error
		if errs, err = format.ValidateJSON(p.def.Inputs, v, ""); err != nil {
			return err
		}
	} else if _, ok := v.(*format.Object); !ok {
		errs = []string{"must be a mapping"}
	}
	if len(errs) > 0 {
		p.problem("inputs: " + strings.Join(errs[:min(len(errs), 10)], "; "))
	}
	return nil
}

// cancel is the script's cancel: { after }, or nil when it has none or it
// is malformed.
func (p *parser) cancel(raw any) *time.Duration {
	if raw == nil {
		return nil
	}
	o, ok := raw.(*format.Object)
	if !ok {
		p.problem("cancel must be a mapping with after")
		return nil
	}
	for _, k := range o.Keys() {
		if k != "after" {
			p.problem("cancel: unknown key " + k)
			return nil
		}
	}
	after, ok := o.Get("after")
	if !ok {
		p.problem("cancel: after is required")
		return nil
	}
	d, err := duration(after)
	if err != nil {
		p.problem("cancel: after: " + err.Error())
		return nil
	}
	return &d
}

func (p *parser) stages(raw any) (*format.Map[[]Visit], error) {
	out := &format.Map[[]Visit]{}
	if raw == nil {
		return out, nil
	}
	o, ok := raw.(*format.Object)
	if !ok {
		p.problem("stages must be a mapping of stage ids to lists")
		return out, nil
	}
	for id, list := range o.All() {
		where := "stages." + id
		stage, ok := p.def.Stages.Get(id)
		if !ok {
			p.problem(where + ": no stage named " + id)
			continue
		}
		switch s := stage.(type) {
		case *format.ActionStage:
			p.problem(where + ": " + id + " is an action stage; script its action under actions")
			continue
		case *format.CheckStage:
			p.problem(where + ": " + id + " is a check stage; script its check under checks")
			continue
		case *format.GateStage:
			if s.Poll != nil {
				p.problem(where + ": gate " + id + " polls " + s.Poll.Fact + "; script the fact under facts")
				continue
			}
		case *format.AgentStage:
		default:
			p.problem(where + ": a " + stage.Type() + " stage is not scripted")
			continue
		}
		entries, ok := list.([]any)
		if !ok {
			p.problem(where + ": must be a list of visits")
			continue
		}
		visits := []Visit{}
		for i, entry := range entries {
			v, bad, err := readVisit(entry, id, stage)
			if err != nil {
				return nil, err
			}
			if bad != "" {
				p.problem(where + "[" + itoa(i) + "]: " + bad)
				continue
			}
			visits = append(visits, v)
		}
		out.Set(id, visits)
	}
	return out, nil
}

// readLists reads a mapping of host names to lists: a name must be one of
// known (else the problem is unknown + name), and item reads each entry or
// says why it cannot.
func readLists[T any](p *parser, raw any, section string, known map[string]bool, unknown string,
	item func(v any, name string) (T, string),
) *format.Map[[]T] {
	out := &format.Map[[]T]{}
	if raw == nil {
		return out
	}
	o, ok := raw.(*format.Object)
	if !ok {
		p.problem(section + " must be a mapping of names to lists")
		return out
	}
	for name, list := range o.All() {
		where := section + "." + name
		if !known[name] {
			p.problem(where + ": " + unknown + name)
			continue
		}
		entries, ok := list.([]any)
		if !ok {
			p.problem(where + ": must be a list")
			continue
		}
		values := []T{}
		for i, v := range entries {
			value, bad := item(v, name)
			if bad != "" {
				p.problem(where + "[" + itoa(i) + "]: " + bad)
				continue
			}
			values = append(values, value)
		}
		out.Set(name, values)
	}
	return out
}

// hostNames are the host names of kind (check, action or fact) the
// definition's stages call.
func hostNames(def *format.Definition, kind string) map[string]bool {
	names := map[string]bool{}
	for _, stage := range def.Stages.All() {
		switch s := stage.(type) {
		case *format.CheckStage:
			if kind == "check" {
				names[s.Check] = true
			}
		case *format.ActionStage:
			if kind == "action" {
				names[s.Action] = true
			}
		case *format.GateStage:
			if kind == "fact" && s.Poll != nil {
				names[s.Poll.Fact] = true
			}
		}
	}
	return names
}

// checkOutcome is v when every check stage running name declares it as an
// outcome, else the problem.
func checkOutcome(def *format.Definition, name string, v any) (string, string) {
	for id, stage := range def.Stages.All() {
		s, ok := stage.(*format.CheckStage)
		if !ok || s.Check != name {
			continue
		}
		outcome, isString := v.(string)
		if _, declared := s.Outcomes.Get(outcome); !isString || !declared {
			return "", jsonText(v) + " is not an outcome of check stage " + id + " (declared: " + strings.Join(s.Outcomes.Keys(), ", ") + ")"
		}
	}
	outcome, _ := v.(string)
	return outcome, ""
}

// duration reads a script duration; a value that is not a string is quoted
// as JSON writes it.
func duration(v any) (time.Duration, error) {
	if s, ok := v.(string); ok {
		return format.ParseDuration(s)
	}
	return 0, &durationError{text: jsonText(v)}
}

type durationError struct{ text string }

func (e *durationError) Error() string { return "invalid duration: " + e.text }

// jsonText is v as JSON.stringify writes it in a message.
func jsonText(v any) string {
	b, err := format.EncodeJSON(v)
	if err != nil {
		return "undefined"
	}
	return string(b)
}

func itoa(i int) string { return strconv.Itoa(i) }
