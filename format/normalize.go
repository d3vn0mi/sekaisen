package format

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/format/internal/raw"
)

// stageKind ties a stage type, as a file writes it, to the stage's
// definition in the schema and to the Go type the loader builds.
type stageKind struct {
	def   string // the name under $defs in the schema
	zero  Stage  // a nil pointer of the Go type
	build func(n *normalizer, where string, o *Object) Stage
}

// stageKinds holds every stage type of the format. The schema's stage union
// and this table must list the same types; a test holds them together.
var stageKinds = map[string]stageKind{
	"agent":  {"agentStage", (*AgentStage)(nil), (*normalizer).agent},
	"gate":   {"gateStage", (*GateStage)(nil), (*normalizer).gate},
	"check":  {"checkStage", (*CheckStage)(nil), (*normalizer).check},
	"action": {"actionStage", (*ActionStage)(nil), (*normalizer).action},
	"wait":   {"waitStage", (*WaitStage)(nil), (*normalizer).wait},
	"end":    {"endStage", (*EndStage)(nil), (*normalizer).end},
}

// defaultRetryOn is what a retry given without `on` retries: for an agent, a
// turn lost to a restart; for an action, a call that failed or ran past the
// call timeout.
var defaultRetryOn = map[string][]RetryEnding{
	"agent":  {RetryLost},
	"action": {RetryTurnError, RetryTimeout},
}

// The field shorthand's types, besides "string[]".
var shorthandTypes = []string{"string", "integer", "number", "boolean", "object", "array"}

// splitExtensions separates a file's x- keys from the document proper.
func splitExtensions(parsed *Object) (doc, ext *Object) {
	doc, ext = NewObject(), NewObject()
	for k, v := range parsed.All() {
		if strings.HasPrefix(k, "x-") {
			ext.Set(k, v)
		} else {
			doc.Set(k, v)
		}
	}
	return doc, ext
}

// emptyDefinition is the definition of a file that does not parse or fails
// the schema: it keeps only the id, when the document has a string one.
func emptyDefinition(parsed any) *Definition {
	d := &Definition{Format: 1, Providers: Providers{Policy: PolicyFleet}, Extensions: NewObject()}
	if o, ok := parsed.(*Object); ok {
		if id, ok := o.at("id").(string); ok {
			d.ID = id
		}
	}
	return d
}

// normalize builds the definition of a document that passed the schema,
// with its x- keys in ext. checkSchema says why a JSON Schema the file gives
// (the inputs, an outcome's fields) cannot be used, or returns nil. The
// problems come in file order; a field schema with a problem is left out of
// its outcome.
func normalize(doc, ext *Object, checkSchema func(*Schema) error) (*Definition, []string) {
	n := &normalizer{checkSchema: checkSchema}
	var top raw.Format1Json
	n.decode(doc, "", &top, "inputs", "providers", "stages", "supervisor")

	d := &Definition{Format: 1, ID: string(top.ID), Version: top.Version, Start: top.Start, Extensions: ext}
	d.Supervisor = n.supervisor(doc.at("supervisor"))
	if inputs, ok := doc.at("inputs").(*Object); ok {
		d.Inputs = inputs
		if err := n.checkSchema(inputs); err != nil {
			n.problem("/inputs: %s", err)
		}
	}
	if top.Defaults != nil {
		d.Defaults = &Defaults{
			Deadline: n.durationPtr(top.Defaults.Deadline),
			Retry:    retrySpec(top.Defaults.Retry),
			Priority: top.Defaults.Priority,
		}
		n.defaults = *d.Defaults
	}
	if stages, ok := doc.at("stages").(*Object); ok {
		for id, v := range stages.All() {
			o, ok := v.(*Object)
			if !ok {
				continue
			}
			d.Stages.Set(id, n.stage("/stages/"+id, o))
		}
	}
	d.Providers = providersOf(doc.at("providers"))
	d.Title = top.Title
	d.OnCancel = top.OnCancel
	return d, n.problems
}

type normalizer struct {
	checkSchema func(*Schema) error
	defaults    Defaults
	problems    []string
}

func (n *normalizer) problem(format string, args ...any) {
	n.problems = append(n.problems, fmt.Sprintf(format, args...))
}

// decode fills out, one of the generated document shapes, from o without
// the keys in skip, which the caller reads from o itself to keep their
// order. The shapes only see values the schema already accepted, so what
// fails here is a number too large for a Go int.
func (n *normalizer) decode(o *Object, where string, out any, skip ...string) {
	shape := NewObject()
	for k, v := range o.All() {
		if !slices.Contains(skip, k) {
			shape.Set(k, v)
		}
	}
	b, err := appendValue(nil, shape)
	if err == nil {
		err = json.Unmarshal(b, out)
	}
	if err == nil {
		return
	}
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		at := where
		if te.Field != "" {
			at += "/" + strings.ReplaceAll(te.Field, ".", "/")
		}
		if strings.HasPrefix(te.Value, "number") {
			n.problem("%s: number %s is out of range", at, strings.TrimPrefix(te.Value, "number "))
			return
		}
		n.problem("%s: cannot be read as %s", at, te.Type)
		return
	}
	n.problem("%s: %s", where, err)
}

func (n *normalizer) stage(where string, o *Object) Stage {
	t, _ := o.at("type").(string)
	kind, ok := stageKinds[t]
	if !ok {
		// The schema admits no other type; like the reference, read the
		// rest as an end stage.
		kind = stageKinds["end"]
	}
	return kind.build(n, where, o)
}

func (n *normalizer) agent(where string, o *Object) Stage {
	var r raw.AgentStage
	n.decode(o, where, &r, "outcomes")
	s := &AgentStage{
		Agent:   string(r.Agent),
		Session: SessionRun,
		Brief:   r.Brief,
		Turns:   Turns{Max: 1},
		Retry:   n.retry(r.Retry, "agent"),
	}
	if r.Session != nil {
		s.Session = Session(*r.Session)
	}
	if r.Turns != nil {
		if r.Turns.Max != nil {
			s.Turns.Max = *r.Turns.Max
		}
		s.Turns.Cap = n.durationPtr(r.Turns.Cap)
	}
	s.Outcomes = n.outcomes(where, o.at("outcomes"))
	s.Deadline = n.durationPtr(r.Deadline)
	if s.Deadline == nil {
		s.Deadline = n.defaults.Deadline
	}
	if r.Requires != nil {
		s.Requires = &Requires{Tools: slices.Clone(r.Requires.Tools)}
	}
	s.Deploys = r.Deploys
	s.OnExhausted = r.OnExhausted
	return s
}

func (n *normalizer) gate(where string, o *Object) Stage {
	var r raw.GateStage
	n.decode(o, where, &r, "on_timeout", "outcomes")
	s := &GateStage{Timeout: n.duration(string(r.Timeout))}
	s.OnTimeout = OnTimeout{Remind: s.Timeout}
	if ot, ok := o.at("on_timeout").(*Object); ok {
		if next, ok := ot.at("next").(string); ok {
			s.OnTimeout = OnTimeout{Next: next}
		} else if remind, ok := ot.at("remind").(string); ok {
			s.OnTimeout = OnTimeout{Remind: n.duration(remind)}
		}
	}
	s.Outcomes = n.outcomes(where, o.at("outcomes"))
	if r.Who == string(WhoOperator) {
		s.Who = WhoOperator
	}
	if r.Poll != nil {
		s.Poll = &Poll{Fact: r.Poll.Fact, Every: n.duration(string(r.Poll.Every))}
	}
	s.Prompt = r.Prompt
	return s
}

func (n *normalizer) check(where string, o *Object) Stage {
	var r raw.CheckStage
	n.decode(o, where, &r, "outcomes")
	s := &CheckStage{Check: r.Check}
	if outcomes, ok := o.at("outcomes").(*Object); ok {
		for name, v := range outcomes.All() {
			next, _ := v.(string)
			s.Outcomes.Set(name, next)
		}
	}
	return s
}

func (n *normalizer) action(where string, o *Object) Stage {
	var r raw.ActionStage
	n.decode(o, where, &r)
	return &ActionStage{
		Action:      r.Action,
		Next:        string(r.Next),
		Retry:       n.retry(r.Retry, "action"),
		OnExhausted: r.OnExhausted,
	}
}

func (n *normalizer) wait(where string, o *Object) Stage {
	var r raw.WaitStage
	n.decode(o, where, &r)
	s := &WaitStage{Next: string(r.Next), For: n.durationPtr(r.For)}
	if r.Until != nil {
		s.Until = *r.Until
	}
	return s
}

func (n *normalizer) end(where string, o *Object) Stage {
	var r raw.EndStage
	n.decode(o, where, &r)
	return &EndStage{Status: EndStatus(r.Status)}
}

// supervisor reads the supervisor key, which the schema has admitted as an
// identifier or as { stage, max? }; nil when the file gives none.
func (n *normalizer) supervisor(v any) *Supervisor {
	switch v := v.(type) {
	case string:
		return &Supervisor{Stage: v, Max: DefaultSupervisorMax}
	case *Object:
		var r struct {
			Stage string `json:"stage"`
			Max   *int   `json:"max"`
		}
		n.decode(v, "/supervisor", &r)
		s := &Supervisor{Stage: r.Stage, Max: DefaultSupervisorMax}
		if r.Max != nil {
			s.Max = *r.Max
		}
		return s
	}
	return nil
}

// retry is the stage's own retry, else the defaults' one, else the type's
// default policy: one retry of a lost turn for an agent, none otherwise.
// A retry without `on` takes the type's default `on`.
func (n *normalizer) retry(r *raw.Retry, kind string) RetryPolicy {
	given := retrySpec(r)
	if given == nil {
		given = n.defaults.Retry
	}
	if given == nil {
		if kind == "agent" {
			return RetryPolicy{Max: 1, On: []RetryEnding{RetryLost}}
		}
		return RetryPolicy{Max: 0, On: []RetryEnding{}}
	}
	on := given.On
	if on == nil {
		on = defaultRetryOn[kind]
	}
	return RetryPolicy{Max: given.Max, On: slices.Clone(on)}
}

func retrySpec(r *raw.Retry) *RetrySpec {
	if r == nil {
		return nil
	}
	s := &RetrySpec{Max: r.Max}
	if r.On != nil {
		s.On = make([]RetryEnding, len(r.On))
		for i, e := range r.On {
			s.On[i] = RetryEnding(e)
		}
	}
	return s
}

func (n *normalizer) outcomes(where string, v any) Map[Outcome] {
	var out Map[Outcome]
	outcomes, ok := v.(*Object)
	if !ok {
		return out
	}
	for name, v := range outcomes.All() {
		o, _ := v.(*Object)
		oc := Outcome{Next: nextOf(o.at("next"))}
		if fields, ok := o.Get("fields"); ok {
			schema, err := n.fields(fields, where+"/outcomes/"+name+"/fields", name)
			if err != nil {
				n.problems = append(n.problems, err.Error())
			} else {
				oc.Fields = schema
			}
		}
		out.Set(name, oc)
	}
	return out
}

func nextOf(v any) Next {
	if s, ok := v.(string); ok {
		return Next{Stage: s}
	}
	list, _ := v.([]any)
	branches := make([]Branch, 0, len(list))
	for _, item := range list {
		o, _ := item.(*Object)
		var b Branch
		if guard, ok := o.at("if").(string); ok {
			b.If = &guard
		}
		b.To, _ = o.at("to").(string)
		branches = append(branches, b)
	}
	return Next{Branches: branches}
}

// fields turns an outcome's fields into a schema. They are the `name: type`
// shorthand when every value is a string; anything else is a full JSON
// Schema, which must describe an object.
func (n *normalizer) fields(v any, where, outcome string) (*Schema, error) {
	o, ok := v.(*Object)
	if !ok {
		return nil, fmt.Errorf("%s: fields must be an object", where)
	}
	shorthand := true
	for _, spec := range o.All() {
		if _, ok := spec.(string); !ok {
			shorthand = false
			break
		}
	}
	if shorthand {
		schema, err := fieldsShorthandToSchema(o)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		return schema, nil
	}
	if t, _ := o.at("type").(string); t != "object" {
		return nil, fmt.Errorf("outcome %s: fields schema must be an object schema", outcome)
	}
	if err := n.checkSchema(o); err != nil {
		return nil, fmt.Errorf("%s: %w", where, err)
	}
	return o, nil
}

// fieldsShorthandToSchema turns `{issue: integer, note: string?}` into a
// closed object schema; a trailing `?` marks a field optional.
func fieldsShorthandToSchema(fields *Object) (*Schema, error) {
	properties := NewObject()
	required := []any{}
	for name, v := range fields.All() {
		spec, _ := v.(string)
		base, optional := strings.CutSuffix(spec, "?")
		switch {
		case base == "string[]":
			items := NewObject()
			items.Set("type", "string")
			p := NewObject()
			p.Set("type", "array")
			p.Set("items", items)
			properties.Set(name, p)
		case slices.Contains(shorthandTypes, base):
			p := NewObject()
			p.Set("type", base)
			properties.Set(name, p)
		default:
			return nil, fmt.Errorf(`unsupported field type "%s" for field %s`, spec, name)
		}
		if !optional {
			required = append(required, name)
		}
	}
	s := NewObject()
	s.Set("type", "object")
	s.Set("properties", properties)
	s.Set("required", required)
	s.Set("additionalProperties", false)
	return s, nil
}

func providersOf(v any) Providers {
	switch v := v.(type) {
	case string:
		return Providers{Policy: ProviderPolicy(v)}
	case *Object:
		list, _ := v.at("allow").([]any)
		allow := make([]string, 0, len(list))
		for _, item := range list {
			s, _ := item.(string)
			allow = append(allow, s)
		}
		return Providers{Policy: PolicyAllow, Allow: allow}
	}
	return Providers{Policy: PolicyFleet}
}

var reDuration = regexp.MustCompile(`^([0-9]+)([smhd])$`)

var durationUnits = map[string]time.Duration{
	"s": time.Second,
	"m": time.Minute,
	"h": time.Hour,
	"d": 24 * time.Hour,
}

// ParseDuration reads "90s", "30m", "24h" or "2d". A duration longer than a
// time.Duration holds (about 292 years) is an error, as is anything else.
func ParseDuration(text string) (time.Duration, error) {
	m := reDuration.FindStringSubmatch(text)
	if m == nil {
		return 0, invalidDuration(text)
	}
	count, err := strconv.ParseInt(m[1], 10, 64)
	unit := durationUnits[m[2]]
	if err != nil || count > math.MaxInt64/int64(unit) {
		return 0, invalidDuration(text)
	}
	return time.Duration(count) * unit, nil
}

func invalidDuration(text string) error {
	return fmt.Errorf("invalid duration: %s", appendString(nil, text))
}

func (n *normalizer) duration(text string) time.Duration {
	d, err := ParseDuration(text)
	if err != nil {
		n.problems = append(n.problems, err.Error())
	}
	return d
}

func (n *normalizer) durationPtr(text *raw.Duration) *time.Duration {
	if text == nil {
		return nil
	}
	d, err := ParseDuration(string(*text))
	if err != nil {
		n.problems = append(n.problems, err.Error())
		return nil
	}
	return &d
}
