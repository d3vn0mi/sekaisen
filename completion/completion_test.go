package completion

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

const goldenFile = "../testdata/ts-golden/completion-tools.json"

func readGolden(t *testing.T) *format.Object {
	t.Helper()
	b, err := os.ReadFile(goldenFile)
	if err != nil {
		t.Fatal(err)
	}
	v, err := format.DecodeJSON(b)
	if err != nil {
		t.Fatal(err)
	}
	return v.(*format.Object)
}

func member(t *testing.T, o *format.Object, key string) any {
	t.Helper()
	v, ok := o.Get(key)
	if !ok {
		t.Fatalf("golden has no %q", key)
	}
	return v
}

// encoded is v as compact JSON, as the reference writes it.
func encoded(t *testing.T, v any) string {
	t.Helper()
	b, err := format.EncodeJSON(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func toolNamed(t *testing.T, tools []Tool, name string) Tool {
	t.Helper()
	for _, tl := range tools {
		if tl.Name == name {
			return tl
		}
	}
	t.Fatalf("no tool %q", name)
	return Tool{}
}

// TestToolsMatchGolden pins the listing to the reference's: names and
// descriptions equal, the input schema equal to the golden's, compared as
// the compact JSON text of the golden's value (format.EncodeJSON of what
// format.DecodeJSON reads, so key order counts).
func TestToolsMatchGolden(t *testing.T) {
	g := readGolden(t)
	want := member(t, g, "tools").([]any)
	tools := Tools(nil)
	if len(tools) != len(want) {
		t.Fatalf("%d tools, golden has %d", len(tools), len(want))
	}
	for i, w := range want {
		o := w.(*format.Object)
		tl := tools[i]
		if tl.Name != member(t, o, "name") {
			t.Errorf("tool %d name = %q, want %q", i, tl.Name, member(t, o, "name"))
		}
		if tl.Description != member(t, o, "description") {
			t.Errorf("%s description = %q, want %q", tl.Name, tl.Description, member(t, o, "description"))
		}
		if got, want := string(tl.InputSchema), encoded(t, member(t, o, "inputSchema")); got != want {
			t.Errorf("%s input schema = %s, want %s", tl.Name, got, want)
		}
		if !json.Valid(tl.InputSchema) {
			t.Errorf("%s input schema is not JSON", tl.Name)
		}
	}
}

// stub is an engine that records the call it gets and answers as told.
type stub struct {
	res  engine.Result
	err  error
	comp *engine.CompleteParams
	prog *engine.ProgressParams
}

func (s *stub) Complete(_ context.Context, p engine.CompleteParams) (engine.Result, error) {
	s.comp = &p
	return s.res, s.err
}

func (s *stub) Progress(_ context.Context, p engine.ProgressParams) (engine.Result, error) {
	s.prog = &p
	return s.res, s.err
}

// TestGoldenCases replays every case of the reference: the answer for each
// shape of argument, and the call the engine receives.
func TestGoldenCases(t *testing.T) {
	cases := member(t, readGolden(t), "cases").([]any)
	if len(cases) < 25 {
		t.Fatalf("golden has %d cases", len(cases))
	}
	for _, c := range cases {
		o := c.(*format.Object)
		name := member(t, o, "name").(string)
		t.Run(name, func(t *testing.T) {
			tool := member(t, o, "tool").(string)
			wantText := member(t, o, "text").(string)
			wantErr := member(t, o, "isError").(bool)
			call, _ := member(t, o, "call").(*format.Object)
			s := &stub{res: engine.Result{OK: true, Next: "check", Applied: "now"}}
			switch {
			case strings.HasSuffix(name, "-already"):
				s.res.Applied = "already"
			case strings.HasSuffix(name, "-refused"):
				s.res = engine.Result{Error: wantText}
			case strings.HasSuffix(name, "-engine-error"):
				s.err = errors.New(strings.TrimPrefix(wantText, "the pipeline engine failed: "))
			}
			var caller Caller
			if cl, ok := member(t, o, "caller").(*format.Object); ok {
				caller.Agent = member(t, cl, "agent").(string)
			}
			got := toolNamed(t, toolsOver(s), tool).Handle(context.Background(),
				json.RawMessage(encoded(t, member(t, o, "args"))), caller)
			if got.Text != wantText || got.IsError != wantErr {
				t.Fatalf("answer = %+v, want %q error=%v", got, wantText, wantErr)
			}
			if call == nil {
				if s.comp != nil || s.prog != nil {
					t.Fatalf("the engine was called: %+v %+v", s.comp, s.prog)
				}
				return
			}
			checkCall(t, call, s)
		})
	}
}

// checkCall compares the call the engine got with the reference's.
func checkCall(t *testing.T, call *format.Object, s *stub) {
	t.Helper()
	str := func(key string) string {
		v, _ := call.Get(key)
		s, _ := v.(string)
		return s
	}
	if s.prog != nil {
		want := engine.ProgressParams{Token: str("token"), Note: str("note"), CallerAgent: str("callerAgent")}
		if *s.prog != want {
			t.Fatalf("progress call = %+v, want %+v", *s.prog, want)
		}
		return
	}
	p := s.comp
	if p == nil {
		t.Fatal("the engine was not called")
	}
	if p.Token != str("token") || p.Outcome != str("outcome") || p.CallerAgent != str("callerAgent") {
		t.Fatalf("complete call = %+v, want %v", *p, call)
	}
	if fv, given := call.Get("fields"); given {
		if string(p.Fields) != encoded(t, fv) {
			t.Fatalf("fields = %s, want %s", p.Fields, encoded(t, fv))
		}
	} else if p.Fields != nil {
		t.Fatalf("fields = %s, want none", p.Fields)
	}
	if av, given := call.Get("artifacts"); given {
		if got, want := encoded(t, p.Artifacts), encoded(t, av); got != want || p.Artifacts == nil {
			t.Fatalf("artifacts = %s, want %s", got, want)
		}
	} else if p.Artifacts != nil {
		t.Fatalf("artifacts = %q, want none", p.Artifacts)
	}
}

func TestArgumentsThatAreNotJSON(t *testing.T) {
	for _, tool := range Tools(nil) {
		for _, args := range []string{"", "{", "nope", "[]", "null", `{"token":"a"} x`} {
			got := tool.Handle(context.Background(), json.RawMessage(args), Caller{})
			if !got.IsError || got.Text != "arguments must be an object" {
				t.Errorf("%s(%q) = %+v", tool.Name, args, got)
			}
		}
	}
}

// A duplicate key keeps its last value, as JSON.parse reads it.
func TestDuplicateKeyLastWins(t *testing.T) {
	s := &stub{res: engine.Result{OK: true}}
	toolNamed(t, toolsOver(s), "stage_progress").Handle(context.Background(),
		json.RawMessage(`{"token":"a","note":"x","token":"b"}`), Caller{})
	if s.prog == nil || s.prog.Token != "b" {
		t.Fatalf("call = %+v", s.prog)
	}
}

// --- over real engines ---------------------------------------------------------

const pipeline = "format: 1\nid: draft\nversion: 1\ninputs: { type: object }\nstart: draft\nstages:\n" +
	"  draft:\n    type: agent\n    agent: drafter\n    brief: briefs/draft.md\n" +
	"    outcomes:\n      drafted: { fields: { pr: string }, next: done }\n" +
	"  done: { type: end, status: completed }\n"

type definitions map[string]*format.Loaded

func (d definitions) Current(id string) (*format.Loaded, bool) { l, ok := d[id]; return l, ok }

type rig struct {
	dispatching *engine.Engine
	completing  *engine.Engine
	harness     *fakeharness.Harness
	run         string
	token       string
}

// newRig starts a run, dispatches its draft turn and reads the token its
// brief carries; a second engine on the same store only completes.
func newRig(t *testing.T) *rig {
	t.Helper()
	loaded, err := format.LoadBytes("/p/pipeline.yaml", []byte(pipeline), func(rel string) ([]byte, error) {
		if rel == "briefs/draft.md" {
			return []byte("Draft it.\n"), nil
		}
		return nil, fs.ErrNotExist
	})
	if err != nil || len(loaded.Problems) > 0 {
		t.Fatalf("load: %v %q", err, loaded.Problems)
	}
	st := memstore.New()
	h := fakeharness.New()
	d, err := engine.New(engine.Options{
		Store: st, Harness: h, Definitions: definitions{"draft": loaded},
		TokenSecret: bytes.Repeat([]byte{1}, 32),
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := engine.New(engine.Options{Store: st, CompletionOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	run, err := d.StartRun(ctx, "draft", map[string]any{}, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	calls := h.Calls()
	if len(calls) != 1 {
		t.Fatalf("%d turns started", len(calls))
	}
	tok, ok := brief.TokenFromMessage(calls[0].Message)
	if !ok {
		t.Fatal("no token in the brief")
	}
	return &rig{dispatching: d, completing: c, harness: h, run: run, token: tok}
}

func call(t *testing.T, e *engine.Engine, tool string, caller Caller, args string) Result {
	t.Helper()
	return toolNamed(t, Tools(e), tool).Handle(context.Background(), json.RawMessage(args), caller)
}

func TestCompleteThroughEngines(t *testing.T) {
	for _, name := range []string{"dispatching", "completion-only"} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			e := r.dispatching
			if name != "dispatching" {
				e = r.completing
			}
			args := `{"token":"` + r.token + `","outcome":"drafted","fields":{"pr":"x"},"artifacts":["a"]}`
			want := "Recorded outcome drafted. Your part of this stage is done; you can end your turn."
			if got := call(t, e, "stage_complete", Caller{Agent: "drafter"}, args); got != (Result{Text: want}) {
				t.Fatalf("complete = %+v", got)
			}
			want = "Already recorded: outcome drafted. Your part of this stage is done; you can end your turn."
			if got := call(t, e, "stage_complete", Caller{Agent: "drafter"}, args); got != (Result{Text: want}) {
				t.Fatalf("repeat = %+v", got)
			}
			st, err := r.dispatching.Status(context.Background(), r.run)
			if err != nil || st.Run.Status != "completed" {
				t.Fatalf("status = %+v, %v", st, err)
			}
		})
	}
}

func TestProgressThroughEngines(t *testing.T) {
	for _, name := range []string{"dispatching", "completion-only"} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			e := r.dispatching
			if name != "dispatching" {
				e = r.completing
			}
			args := `{"token":"` + r.token + `","note":"half done"}`
			got := call(t, e, "stage_progress", Caller{}, args)
			if got != (Result{Text: "Checkpoint saved. A later turn starts from this note."}) {
				t.Fatalf("progress = %+v", got)
			}
		})
	}
}

func TestRefusalsAreToolErrors(t *testing.T) {
	r := newRig(t)
	args := `{"token":"` + r.token + `","outcome":"drafted","fields":{"pr":"x"}}`
	got := call(t, r.completing, "stage_complete", Caller{Agent: "someone-else"}, args)
	if !got.IsError || got.Text == "" || strings.HasPrefix(got.Text, "the pipeline engine failed") {
		t.Fatalf("another agent's call = %+v", got)
	}
	got = call(t, r.completing, "stage_complete", Caller{}, `{"token":"nope","outcome":"drafted"}`)
	if !got.IsError || strings.HasPrefix(got.Text, "the pipeline engine failed") {
		t.Fatalf("a bad token = %+v", got)
	}
	got = call(t, r.completing, "stage_progress", Caller{}, `{"token":"`+r.token+`","note":"  "}`)
	if got != (Result{Text: "note is required: say what is done and what is next", IsError: true}) {
		t.Fatalf("a blank note = %+v", got)
	}
}

// An engine that cannot carry the call out is a tool error, not a failed call.
func TestEngineFailureIsWrapped(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for tool, args := range map[string]string{
		"stage_complete": `{"token":"` + r.token + `","outcome":"drafted","fields":{"pr":"x"}}`,
		"stage_progress": `{"token":"` + r.token + `","note":"n"}`,
	} {
		got := toolNamed(t, Tools(r.completing), tool).Handle(ctx, json.RawMessage(args), Caller{})
		if !got.IsError || !strings.HasPrefix(got.Text, "the pipeline engine failed: ") {
			t.Errorf("%s = %+v", tool, got)
		}
	}
}
