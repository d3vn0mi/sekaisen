package simulate

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
)

// problems is what ParseScript reports for a script against def; none
// when it parses.
func problems(t *testing.T, def *format.Definition, yaml string) []string {
	t.Helper()
	_, err := ParseScript([]byte(yaml), def)
	if err == nil {
		return nil
	}
	var se *ScriptError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want a *ScriptError", err)
	}
	return se.Problems
}

func TestParseScript(t *testing.T) {
	def := fixLoop(t).Def
	s, err := ParseScript([]byte(`
inputs: { topic: rust }
stages:
  draft: [ { outcome: drafted, fields: { summary: x }, after: 90s }, { ending: lost }, { ending: usage_limited, resets: 0s } ]
  review: [ { resolve: reject }, { ending: timeout, after: 1h } ]
checks: {}
facts: {}
actions: { demo.publish: [ fail, ok ] }
cancel: { after: 10m }
`), def)
	if err != nil {
		t.Fatal(err)
	}
	inputs, _ := s.Inputs.(*format.Object)
	if topic, _ := inputs.Get("topic"); topic != "rust" {
		t.Errorf("inputs: %v", s.Inputs)
	}
	draft, _ := s.Stages.Get("draft")
	zero := time.Duration(0)
	if len(draft) != 3 || draft[0].Kind != KindOutcome || draft[0].Outcome != "drafted" || draft[0].After != 90*time.Second ||
		jsonText(draft[0].Fields) != `{"summary":"x"}` || draft[1].Ending != "lost" || draft[1].Fields != nil ||
		draft[2].Resets == nil || *draft[2].Resets != zero {
		t.Errorf("draft: %+v", draft)
	}
	review, _ := s.Stages.Get("review")
	equal(t, "review", review, []Visit{{Kind: KindResolve, Outcome: "reject"}, {Kind: KindEnding, Ending: "timeout", After: time.Hour}})
	actions, _ := s.Actions.Get("demo.publish")
	equal(t, "actions", actions, []bool{false, true})
	equal(t, "checks", s.Checks.Len(), 0)
	equal(t, "facts", s.Facts.Len(), 0)
	if s.Cancel == nil || *s.Cancel != 10*time.Minute {
		t.Errorf("cancel: %v", s.Cancel)
	}

	empty, err := ParseScript([]byte("inputs: { topic: rust }\nstages:\ncancel:\n"), def)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Stages.Len() != 0 || empty.Cancel != nil {
		t.Errorf("null sections: %+v", empty)
	}
	draftFields, _ := ParseScript([]byte("inputs: { topic: rust }\nstages: { draft: [ { outcome: drafted } ] }"), def)
	if v, _ := draftFields.Stages.Get("draft"); jsonText(v[0].Fields) != "{}" {
		t.Errorf("absent fields: %+v", v)
	}
}

func TestParseScriptProblems(t *testing.T) {
	def := fixLoop(t).Def
	got := problems(t, def, `
inputs: { topic: rust }
stages:
  nope: [ { outcome: x } ]
  draft:
    - { outcome: maybe }
    - { outcome: drafted, fields: { summary: 3 } }
    - { ending: exploded }
    - { outcome: drafted, ending: lost }
    - { outcome: drafted, after: soon }
    - { resolve: approve }
    - { ending: lost, resets: 1h }
    - { outcome: drafted, colour: red }
    - just a string
    - { progress: 3 }
    - { progress: "  " }
    - { progress: noted, fields: {} }
  review: [ { resolve: maybe }, { outcome: approve }, { ending: lost }, { progress: noted } ]
  publish: [ { outcome: next } ]
actions: { demo.publish: [ maybe ], demo.other: [ ok ] }
checks: { demo.ready: [ yes ] }
facts: { demo.done: [ true ] }
extra: 1
`)
	want := []string{
		"unknown key extra",
		"stages.nope: no stage named nope",
		`stages.draft[0]: unknown outcome "maybe"; declared: drafted, blocked`,
		"stages.draft[1]: fields for outcome drafted are invalid: /summary: must be string. Declared fields: summary: string?",
		`stages.draft[2]: unknown ending "exploded"; one of no_result, lost, timeout, usage_limited, turn_error`,
		"stages.draft[3]: a visit has exactly one of outcome, ending, progress or resolve",
		`stages.draft[4]: after: invalid duration: "soon"`,
		"stages.draft[5]: draft is an agent stage; use outcome, progress or ending",
		"stages.draft[6]: resets goes only with ending: usage_limited",
		"stages.draft[7]: unknown key colour",
		"stages.draft[8]: a visit must be a mapping",
		"stages.draft[9]: progress takes a note, a non-empty string",
		"stages.draft[10]: progress takes a note, a non-empty string",
		"stages.draft[11]: fields go only with outcome",
		`stages.review[0]: unknown outcome "maybe"; declared: approve, reject`,
		"stages.review[1]: review is a gate; use resolve, or ending: timeout",
		"stages.review[2]: a gate's only ending is timeout",
		"stages.review[3]: review is a gate; use resolve, or ending: timeout",
		"stages.publish: publish is an action stage; script its action under actions",
		`actions.demo.publish[0]: "maybe" is neither ok nor fail`,
		"actions.demo.other: no action stage runs demo.other",
		"checks.demo.ready: no check stage runs demo.ready",
		"facts.demo.done: no gate polls demo.done",
	}
	equal(t, "problems", got, want)
	if err := (&ScriptError{Problems: want[:2]}).Error(); err != "unknown key extra\nstages.nope: no stage named nope" {
		t.Errorf("Error() = %q", err)
	}

	// A turn that asks a person.
	equal(t, "asks", problems(t, def, `
inputs: { topic: rust }
stages:
  draft:
    - { asks: "" }
    - { asks: 3 }
    - { outcome: drafted, answer: { text: main } }
    - { asks: "Which?", answer: main }
    - { asks: "Which?", answer: { text: main, colour: red } }
    - { asks: "Which?", answer: { after: 1m } }
    - { asks: "Which?", answer: { text: main, after: soon } }
    - { asks: "Which?", outcome: drafted }
  review: [ { asks: "Which?" } ]
`), []string{
		"stages.draft[0]: asks takes a question, a non-empty string",
		"stages.draft[1]: asks takes a question, a non-empty string",
		"stages.draft[2]: answer goes only with asks",
		"stages.draft[3]: answer must be a mapping with text and after",
		"stages.draft[4]: answer: unknown key colour",
		"stages.draft[5]: answer: text is required, a non-empty string",
		`stages.draft[6]: answer: after: invalid duration: "soon"`,
		"stages.draft[7]: a visit has exactly one of outcome, ending, progress or resolve",
		"stages.review[0]: review is a gate; use resolve, or ending: timeout",
	})
	asked, err := ParseScript([]byte("inputs: { topic: rust }\nstages: { draft: [ { asks: Which, after: 2m, answer: { text: main, after: 3m } }, { asks: Again } ] }"), def)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := asked.Stages.Get("draft")
	if len(v) != 2 || v[0].Kind != KindAsks || v[0].Question != "Which" || v[0].After != 2*time.Minute ||
		v[0].Answer == nil || *v[0].Answer != (ScriptAnswer{Text: "main", After: 3 * time.Minute}) || v[1].Answer != nil {
		t.Errorf("asks: %+v", v)
	}

	// What the CLI prints, one line per problem.
	equal(t, "two problems", problems(t, def, "inputs: { topic: rust }\nstages:\n  nope: [ { outcome: x } ]\n  draft: [ { outcome: maybe } ]\n"),
		[]string{"stages.nope: no stage named nope", `stages.draft[0]: unknown outcome "maybe"; declared: drafted, blocked`})
}

func TestParseScriptHosts(t *testing.T) {
	happy := load(t, "../conformance/cases/happy/pipeline.yaml").Def
	equal(t, "checks", problems(t, happy, "inputs: { topic: t }\nchecks: { demo.ready: [ ready, yes, 3 ] }\nstages: { ready: [] }"), []string{
		"stages.ready: ready is a check stage; script its check under checks",
		`checks.demo.ready[1]: "yes" is not an outcome of check stage ready (declared: ready, not_ready)`,
		`checks.demo.ready[2]: 3 is not an outcome of check stage ready (declared: ready, not_ready)`,
	})
	poll := load(t, "../conformance/cases/poll-gate/pipeline.yaml").Def
	var fact string
	for _, st := range poll.Stages.All() {
		if g, ok := st.(*format.GateStage); ok && g.Poll != nil {
			fact = g.Poll.Fact
		}
	}
	got := problems(t, poll, "inputs: {}\nfacts: { "+fact+": [ true, maybe ] }\nstages: { merged: [] }")
	if len(got) == 0 || !strings.HasSuffix(got[len(got)-1], `[1]: "maybe" is not true or false`) {
		t.Errorf("facts: %q", got)
	}
	s, err := ParseScript([]byte("facts: { "+fact+": [ false, true ] }"), poll)
	if err != nil {
		t.Fatal(err)
	}
	facts, _ := s.Facts.Get(fact)
	equal(t, "facts", facts, []bool{false, true})
	for id, st := range poll.Stages.All() {
		if g, ok := st.(*format.GateStage); ok && g.Poll != nil {
			equal(t, "poll gate", problems(t, poll, "stages: { "+id+": [] }"),
				[]string{"stages." + id + ": gate " + id + " polls " + fact + "; script the fact under facts"})
		}
	}
}

func TestParseScriptSections(t *testing.T) {
	def := fixLoop(t).Def
	for _, c := range []struct {
		script string
		want   []string
	}{
		{"inputs: { topic: rust }\ncancel: { after: 10m }", nil},
		{"inputs: { topic: rust }\ncancel: { after: soon }", []string{`cancel: after: invalid duration: "soon"`}},
		{"inputs: { topic: rust }\ncancel: { after: null }", []string{"cancel: after: invalid duration: null"}},
		{"inputs: { topic: rust }\ncancel: 10m", []string{"cancel must be a mapping with after"}},
		{"inputs: { topic: rust }\ncancel: { after: 1m, by: me }", []string{"cancel: unknown key by"}},
		{"inputs: { topic: rust }\ncancel: {}", []string{"cancel: after is required"}},
		{"inputs: { topic: rust }\nstages: [ draft ]", []string{"stages must be a mapping of stage ids to lists"}},
		{"stages: {}", []string{"inputs: /topic: is required"}},
		{"inputs: null", []string{"inputs: : must be object"}},
		{"[ 1 ]", []string{"a script must be a mapping"}},
	} {
		equal(t, c.script, problems(t, def, c.script), c.want)
	}
	// With no input schema, the inputs must be a mapping.
	noInputs := defFrom(t, longDraft, nil).Def
	equal(t, "no schema", problems(t, noInputs, "inputs: [ 1 ]"), []string{"inputs: must be a mapping"})
	equal(t, "no schema, absent", problems(t, noInputs, ""), []string(nil))

	got := problems(t, def, "stages: [")
	if len(got) != 1 || !strings.HasPrefix(got[0], "yaml: ") || strings.HasPrefix(got[0], "yaml: yaml: ") {
		t.Errorf("yaml: %q", got)
	}
}

func TestParseScriptUncheckable(t *testing.T) {
	// A fields schema the validator refuses is an error, not a problem.
	def := fixLoop(t).Def
	draft, _ := def.Stages.Get("draft")
	agent := *draft.(*format.AgentStage)
	agent.Outcomes = format.Map[format.Outcome]{}
	agent.Outcomes.Set("drafted", format.Outcome{Fields: schema(t, `{"type":"nonsense"}`)})
	changed := *def
	changed.Stages = format.Map[format.Stage]{}
	changed.Stages.Set("draft", &agent)
	_, err := ParseScript([]byte("stages: { draft: [ { outcome: drafted } ] }"), &changed)
	var se *ScriptError
	if err == nil || errors.As(err, &se) {
		t.Errorf("err = %v, want an error that is not a *ScriptError", err)
	}
	// So is an inputs schema the validator refuses.
	changed.Inputs = schema(t, `{"type":"nonsense"}`)
	if _, err := ParseScript([]byte("{}"), &changed); err == nil || errors.As(err, &se) {
		t.Errorf("inputs: err = %v", err)
	}
}
