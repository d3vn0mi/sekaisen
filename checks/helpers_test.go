package checks

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
)

const reviewLoop = "../testdata/fixtures/defs/review-loop/pipeline.yaml"

func ptr[T any](v T) *T { return &v }

// to is the `next: id` form.
func to(id string) format.Next { return format.Next{Stage: id} }

// branches is the list form of a next.
func branches(bs ...format.Branch) format.Next {
	if bs == nil {
		bs = []format.Branch{}
	}
	return format.Next{Branches: bs}
}

// when is a conditional branch, always one unconditional.
func when(guard, target string) format.Branch { return format.Branch{If: &guard, To: target} }
func always(target string) format.Branch      { return format.Branch{To: target} }

// outs builds an outcome map from name, next pairs.
func outs(kv ...any) format.Map[format.Outcome] {
	var m format.Map[format.Outcome]
	for i := 0; i+1 < len(kv); i += 2 {
		m.Set(kv[i].(string), format.Outcome{Next: kv[i+1].(format.Next)})
	}
	return m
}

// agent is an agent stage reading the brief, with the outcomes given as
// name, next pairs.
func agent(brief string, kv ...any) *format.AgentStage {
	return &format.AgentStage{
		Agent: "drafter", Session: "run", Brief: brief,
		Turns: format.Turns{Max: 1}, Outcomes: outs(kv...),
	}
}

func end(status string) *format.EndStage { return &format.EndStage{Status: format.EndStatus(status)} }

func gate(prompt *string, kv ...any) *format.GateStage {
	return &format.GateStage{Who: "operator", Prompt: prompt, Timeout: 2 * time.Minute,
		OnTimeout: format.OnTimeout{Remind: time.Minute}, Outcomes: outs(kv...)}
}

// stages builds a stage map from id, stage pairs.
func stages(kv ...any) format.Map[format.Stage] {
	var m format.Map[format.Stage]
	for i := 0; i+1 < len(kv); i += 2 {
		m.Set(kv[i].(string), kv[i+1].(format.Stage))
	}
	return m
}

// loaded wraps the stages in a definition that starts at the first stage and
// has the brief briefs/a.md, empty; each option changes it.
func loaded(st format.Map[format.Stage], opts ...func(*format.Loaded)) *format.Loaded {
	start := ""
	if keys := st.Keys(); len(keys) > 0 {
		start = keys[0]
	}
	l := &format.Loaded{
		File: "/x/pipeline.yaml", Dir: "/x", Hash: "h",
		Def: &format.Definition{
			Format: 1, ID: "t", Version: 1,
			Providers: format.Providers{Policy: format.PolicyFleet},
			Start:     start, Stages: st,
		},
		Briefs: map[string]string{"briefs/a.md": ""},
	}
	for _, o := range opts {
		o(l)
	}
	return l
}

func withBriefs(kv ...string) func(*format.Loaded) {
	return func(l *format.Loaded) {
		for i := 0; i+1 < len(kv); i += 2 {
			l.Briefs[kv[i]] = kv[i+1]
		}
	}
}

func withStart(id string) func(*format.Loaded) {
	return func(l *format.Loaded) { l.Def.Start = id }
}

func withOnCancel(id string) func(*format.Loaded) {
	return func(l *format.Loaded) { l.Def.OnCancel = &id }
}

func withSupervisor(id string) func(*format.Loaded) {
	return func(l *format.Loaded) {
		l.Def.Supervisor = &format.Supervisor{Stage: id, Max: format.DefaultSupervisorMax}
	}
}

// loadYAML loads a pipeline file written in the test. Every brief it names
// exists: the text given for it as path, text pairs, else empty. A file the
// loader has a problem with fails the test.
func loadYAML(t *testing.T, src string, briefs ...string) *format.Loaded {
	t.Helper()
	text := map[string]string{}
	for i := 0; i+1 < len(briefs); i += 2 {
		text[briefs[i]] = briefs[i+1]
	}
	l, err := format.LoadBytes("/x/pipeline.yaml", []byte(strings.TrimSpace(src)+"\n"), func(rel string) ([]byte, error) {
		return []byte(text[rel]), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Problems) > 0 {
		t.Fatalf("load problems: %q", l.Problems)
	}
	return l
}

func withProblems(p ...string) func(*format.Loaded) {
	return func(l *format.Loaded) { l.Problems = p }
}

// run runs the checks with an empty registry unless one is given.
func run(t *testing.T, l *format.Loaded, reg ...*host.Registry) []diag.Finding {
	t.Helper()
	o := Options{Registry: host.NewRegistry()}
	if len(reg) > 0 {
		o.Registry = reg[0]
	}
	fs, err := Run(context.Background(), l, o)
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

func only(fs []diag.Finding, check string) []diag.Finding {
	out := []diag.Finding{}
	for _, f := range fs {
		if f.Check == check {
			out = append(out, f)
		}
	}
	return out
}

func contains(fs []diag.Finding, want diag.Finding) bool {
	for _, f := range fs {
		if f == want {
			return true
		}
	}
	return false
}

func show(fs []diag.Finding) string {
	s := ""
	for _, f := range fs {
		s += fmt.Sprintf("\n  %s/%s stage=%q %s", f.Check, f.Severity, f.Stage, f.Message)
	}
	return s
}

func wantContains(t *testing.T, fs []diag.Finding, want ...diag.Finding) {
	t.Helper()
	for _, w := range want {
		if !contains(fs, w) {
			t.Errorf("missing %+v in%s", w, show(fs))
		}
	}
}

func wantEqual(t *testing.T, fs []diag.Finding, want ...diag.Finding) {
	t.Helper()
	if len(fs) != len(want) || !slices.Equal(fs, want) {
		t.Fatalf("got%s\nwant%s", show(fs), show(want))
	}
}

func refErr(stage, msg string) diag.Finding {
	return diag.Finding{Check: "references", Severity: diag.Error, Stage: stage, Message: msg}
}

func refWarn(stage, msg string) diag.Finding {
	return diag.Finding{Check: "references", Severity: diag.Warning, Stage: stage, Message: msg}
}

func graphErr(stage, msg string) diag.Finding {
	return diag.Finding{Check: "graph", Severity: diag.Error, Stage: stage, Message: msg}
}
