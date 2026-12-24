package simulate

import (
	"slices"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fields"
	"github.com/d3vn0mi/sekaisen/internal/jstext"
)

// readVisit reads one visit of an agent or operator gate stage, or says
// why it is malformed.
func readVisit(raw any, id string, stage format.Stage) (Visit, string, error) {
	entry, ok := raw.(*format.Object)
	if !ok {
		return Visit{}, "a visit must be a mapping", nil
	}
	for _, k := range entry.Keys() {
		if !slices.Contains(visitKeys, k) {
			return Visit{}, "unknown key " + k, nil
		}
	}
	kinds := 0
	for _, k := range kindKeys {
		if entry.Has(k) {
			kinds++
		}
	}
	if kinds != 1 {
		return Visit{}, "a visit has exactly one of outcome, ending, progress or resolve", nil
	}
	var after time.Duration
	if v, ok := entry.Get("after"); ok {
		d, err := duration(v)
		if err != nil {
			return Visit{}, "after: " + err.Error(), nil
		}
		after = d
	}
	ending, endingGiven := entry.Get("ending")
	if entry.Has("resets") && ending != "usage_limited" {
		return Visit{}, "resets goes only with ending: usage_limited", nil
	}
	if entry.Has("fields") && !entry.Has(KindOutcome) {
		return Visit{}, "fields go only with outcome", nil
	}
	if entry.Has("answer") && !entry.Has(KindAsks) {
		return Visit{}, "answer goes only with asks", nil
	}
	outcomes := outcomesOf(stage)
	declared := outcomes.Keys()
	unknownOutcome := func(name any) string {
		return "unknown outcome " + jsonText(name) + "; declared: " + strings.Join(declared, ", ")
	}

	if _, gate := stage.(*format.GateStage); gate {
		if v, ok := entry.Get(KindResolve); ok {
			name, isString := v.(string)
			if !isString || !slices.Contains(declared, name) {
				return Visit{}, unknownOutcome(v), nil
			}
			return Visit{Kind: KindResolve, Outcome: name, After: after}, "", nil
		}
		if endingGiven {
			if ending == "timeout" {
				return Visit{Kind: KindEnding, Ending: "timeout", After: after}, "", nil
			}
			return Visit{}, "a gate's only ending is timeout", nil
		}
		return Visit{}, id + " is a gate; use resolve, or ending: timeout", nil
	}

	if entry.Has(KindResolve) {
		return Visit{}, id + " is an agent stage; use outcome, progress or ending", nil
	}
	if v, ok := entry.Get(KindAsks); ok {
		question, isString := v.(string)
		if !isString || jstext.Trim(question) == "" {
			return Visit{}, "asks takes a question, a non-empty string", nil
		}
		a, bad := readAnswer(entry)
		if bad != "" {
			return Visit{}, bad, nil
		}
		return Visit{Kind: KindAsks, Question: question, Answer: a, After: after}, "", nil
	}
	if v, ok := entry.Get(KindProgress); ok {
		note, isString := v.(string)
		if !isString || jstext.Trim(note) == "" {
			return Visit{}, "progress takes a note, a non-empty string", nil
		}
		return Visit{Kind: KindProgress, Note: note, After: after}, "", nil
	}
	if endingGiven {
		name, isString := ending.(string)
		if !isString || !slices.Contains(simEndings, name) {
			return Visit{}, "unknown ending " + jsonText(ending) + "; one of " + strings.Join(simEndings, ", "), nil
		}
		v := Visit{Kind: KindEnding, Ending: name, After: after}
		if r, ok := entry.Get("resets"); ok {
			d, err := duration(r)
			if err != nil {
				return Visit{}, "resets: " + err.Error(), nil
			}
			v.Resets = &d
		}
		return v, "", nil
	}
	o, _ := entry.Get(KindOutcome)
	name, isString := o.(string)
	if !isString || !slices.Contains(declared, name) {
		return Visit{}, unknownOutcome(o), nil
	}
	var value any = format.NewObject()
	if f, ok := entry.Get("fields"); ok {
		value = f
	}
	declaredOutcome, _ := outcomes.Get(name)
	invalid, err := fields.CheckFields(name, declaredOutcome.Fields, value, nil)
	if err != nil {
		return Visit{}, "", err
	}
	if invalid != "" {
		return Visit{}, invalid, nil
	}
	return Visit{Kind: KindOutcome, Outcome: name, Fields: value.(*format.Object), After: after}, "", nil
}

// outcomesOf is an agent or gate stage's outcomes.
func outcomesOf(stage format.Stage) *format.Map[format.Outcome] {
	switch s := stage.(type) {
	case *format.AgentStage:
		return &s.Outcomes
	case *format.GateStage:
		return &s.Outcomes
	}
	return &format.Map[format.Outcome]{}
}

// readAnswer is an asks entry's answer: { text, after }, nil when the entry
// has none, or the problem.
func readAnswer(entry *format.Object) (*ScriptAnswer, string) {
	raw, ok := entry.Get("answer")
	if !ok {
		return nil, ""
	}
	o, isObject := raw.(*format.Object)
	if !isObject {
		return nil, "answer must be a mapping with text and after"
	}
	for _, k := range o.Keys() {
		if k != "text" && k != "after" {
			return nil, "answer: unknown key " + k
		}
	}
	v, _ := o.Get("text")
	text, isString := v.(string)
	if !isString || jstext.Trim(text) == "" {
		return nil, "answer: text is required, a non-empty string"
	}
	a := &ScriptAnswer{Text: text}
	if v, ok := o.Get("after"); ok {
		d, err := duration(v)
		if err != nil {
			return nil, "answer: after: " + err.Error()
		}
		a.After = d
	}
	return a, ""
}
