package cli

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// handTime is when the hand-made rows were written.
var handTime = fixtureStart

// handStore is a memstore holding the rows fill writes.
func handStore(t *testing.T, fill func(ctx context.Context, tx store.Tx) error) *memstore.Store {
	t.Helper()
	st := memstore.New()
	if err := st.InTx(context.Background(), fill); err != nil {
		t.Fatal(err)
	}
	return st
}

// statusJSONOf decodes status --json, keys in order.
func statusJSONOf(t *testing.T, r result) *format.Object {
	t.Helper()
	v, err := format.DecodeJSON([]byte(r.out))
	o, ok := v.(*format.Object)
	if r.code != 0 || err != nil || !ok {
		t.Fatalf("got %+v, %v", r, err)
	}
	return o
}

// get follows keys and array indices (as ints) into v.
func get(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, k := range path {
		switch k := k.(type) {
		case string:
			o, ok := v.(*format.Object)
			if !ok {
				t.Fatalf("%v is not an object at %q", v, k)
			}
			v, _ = o.Get(k)
		case int:
			a, ok := v.([]any)
			if !ok || k >= len(a) {
				t.Fatalf("%v has no item %d", v, k)
			}
			v = a[k]
		}
	}
	return v
}

func TestStatusAtAGate(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	o := storeOf(fx)
	r := cliWith(t, o, "status", fx.gated, "--store", memDSN)
	if r.code != 0 || r.err != "" {
		t.Fatalf("got %+v", r)
	}
	for _, want := range []string{
		"run: " + fx.gated + "\n",
		"status: input_required\nstage: review\n",
		"\nlive: review input_required attempt 1 visit 1 retry 0\n  wait_reason: -\n",
		"\ngate: Checks keep failing for go. Publish anyway?\n  outcomes: approve, reject\n  remind_at: -\n",
		"[fail] agent:checker",
		"\ntransitions (last 20 of 21):\n  2 draft: - → submitted stage_submitted api\n",
		"\n  21 review: submitted → input_required gate_opened engine\n\nedges: 3/9\n",
	} {
		if !strings.Contains(r.out, want) {
			t.Errorf("no %q in\n%s", want, r.out)
		}
	}
	if !regexp.MustCompile(`\npipeline: fix-loop \([0-9a-f]{12}\)\n`).MatchString(r.out) ||
		!regexp.MustCompile(`\n  deadline: \d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z\n`).MatchString(r.out) {
		t.Errorf("pipeline or deadline:\n%s", r.out)
	}
	if strings.Contains(r.out, " run_created ") {
		t.Error("the first transition is shown")
	}
	full := cliWith(t, o, "status", fx.done, "--store", memDSN)
	if !strings.Contains(full.out, "\n  1 run: - → working run_created api\n") {
		t.Errorf("the whole log of a short run:\n%s", full.out)
	}
}

func TestStatusShowsTheLast20NumberedFromTheLog(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	v := statusJSONOf(t, cliWith(t, storeOf(fx), "status", fx.gated, "--store", memDSN, "--json"))
	ts, _ := get(t, v, "transitions").([]any)
	if len(ts) != 20 || get(t, ts, 0, "seq") != float64(2) || get(t, ts, 19, "seq") != float64(21) {
		t.Errorf("%d transitions, seq %v…%v", len(ts), get(t, ts, 0, "seq"), get(t, ts, 19, "seq"))
	}
}

func TestStatusProvidersComeFromTheStageRuns(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	o := storeOf(fx)
	r := cliWith(t, o, "status", fx.done, "--store", memDSN)
	if !strings.Contains(r.out, "\n\nproviders (per stage run):\n  draft attempt 1: demo-provider demo-model\n\n") {
		t.Errorf("got\n%s", r.out)
	}
	v := statusJSONOf(t, cliWith(t, o, "status", fx.done, "--store", memDSN, "--json"))
	text, _ := format.EncodeJSON(get(t, v, "providers"))
	if string(text) != `[{"stage":"draft","attempt":1,"provider":"demo-provider","model":"demo-model"}]` {
		t.Errorf("providers %s", text)
	}
}

func TestStatusJSONIsAStableObject(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	o := storeOf(fx)
	v := statusJSONOf(t, cliWith(t, o, "status", fx.gated, "--store", memDSN, "--json"))
	if !slices.Equal(v.Keys(), []string{"run_id", "pipeline", "def_hash", "status", "current_stage", "created_at",
		"updated_at", "live", "gate", "providers", "transitions", "edges"}) {
		t.Errorf("keys %q", v.Keys())
	}
	live, _ := format.EncodeJSON(get(t, v, "live"))
	if !strings.HasPrefix(string(live), `{"stage":"review","state":"input_required","attempt":1,"visit":1,"retry_index":0,"wait_reason":null,"deadline_at":"2023-11-15T22:14:20.000Z"}`) {
		t.Errorf("live %s", live)
	}
	gate, _ := format.EncodeJSON(get(t, v, "gate"))
	if string(gate) != `{"prompt":"Checks keep failing for go. Publish anyway?","outcomes":["approve","reject"],"remind_at":null}` {
		t.Errorf("gate %s", gate)
	}
	taken, _ := get(t, v, "edges", "taken").([]any)
	untaken, _ := get(t, v, "edges", "untaken").([]any)
	if !slices.Contains(taken, any("check.fail[1]")) || !slices.Contains(untaken, any("review.approve")) {
		t.Errorf("edges %v / %v", taken, untaken)
	}
	done := statusJSONOf(t, cliWith(t, o, "status", fx.done, "--store", memDSN, "--json"))
	if get(t, done, "live") != nil || get(t, done, "gate") != nil {
		t.Errorf("a finished run has a live stage run or a gate")
	}
	both := statusJSONOf(t, cliWith(t, o, "status", fx.gated, "--store", memDSN, "--json", "--mermaid"))
	keys := both.Keys()
	if keys[len(keys)-1] != "mermaid" || !strings.HasPrefix(get(t, both, "mermaid").(string), "stateDiagram-v2\n") {
		t.Errorf("--json --mermaid: %q", keys)
	}
}

func TestStatusMermaid(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	r := cliWith(t, storeOf(fx), "status", fx.gated, "--store", memDSN, "--mermaid")
	if r.code != 0 || r.err != "" || !strings.HasPrefix(r.out, "stateDiagram-v2\n") {
		t.Fatalf("got %+v", r)
	}
	for _, want := range []string{"class s_review current", "✓ drafted", "s_check --> s_review : ✓ fail\n"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("no %q", want)
		}
	}
	if strings.Contains(r.out, "✓ approve") {
		t.Error("an edge not taken is marked")
	}
}

func TestStatusNeverWrites(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	writes := 0
	o := (&opener{st: readOnly{fx.st, &writes}}).options()
	for _, argv := range [][]string{
		{"status", fx.gated, "--store", memDSN, "--mermaid"},
		{"status", fx.done, "--store", memDSN, "--json"},
		{"status", fx.done, "--store", memDSN},
		{"status", fx.done, "--store", memDSN, "--follow"},
		{"status", fx.done, "--store", memDSN, "--follow", "--json"},
	} {
		if r := cliWith(t, o, argv...); r.code != 0 {
			t.Errorf("%q: %+v", argv, r)
		}
	}
	if writes != 0 {
		t.Errorf("%d writes", writes)
	}
}

// hasControl reports whether text holds a control character other than the
// line feed.
func hasControl(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool {
		return r != '\n' && (r < 0x20 || (r >= 0x7F && r <= 0x9F))
	})
}

func TestStatusStripsControlCharactersFromText(t *testing.T) {
	topic := "go\x1b[2J\nstatus: completed\u009b31m\x07"
	provider := "demo\x1b]0;title\x07-provider"
	fx := makeControlStore(t)
	o := storeOf(fx)
	gated := cliWith(t, o, "status", fx.gated, "--store", memDSN)
	if gated.code != 0 || hasControl(gated.out) {
		t.Fatalf("got %+v", gated)
	}
	if !strings.Contains(gated.out, "gate: Checks keep failing for go[2J status: completed31m. Publish anyway?\n") {
		t.Errorf("gate line:\n%s", gated.out)
	}
	var statusLines []string
	for _, l := range gated.lines() {
		if strings.HasPrefix(l, "status:") {
			statusLines = append(statusLines, l)
		}
	}
	if !slices.Equal(statusLines, []string{"status: input_required"}) {
		t.Errorf("status lines %q", statusLines)
	}
	if !strings.Contains(gated.out, " note[1m agent:intruder[31m \n") {
		t.Errorf("the appended transition:\n%s", gated.out)
	}
	done := cliWith(t, o, "status", fx.done, "--store", memDSN)
	if hasControl(done.out) || !strings.Contains(done.out, "  draft attempt 1: demo]0;title-provider demo-model\n") {
		t.Errorf("got\n%s", done.out)
	}
	j := statusJSONOf(t, cliWith(t, o, "status", fx.gated, "--store", memDSN, "--json"))
	if prompt, _ := get(t, j, "gate", "prompt").(string); !strings.Contains(prompt, topic) {
		t.Errorf("prompt %q", prompt)
	}
	raw := statusJSONOf(t, cliWith(t, o, "status", fx.done, "--store", memDSN, "--json"))
	if get(t, raw, "providers", 0, "provider") != provider {
		t.Errorf("provider %q", get(t, raw, "providers", 0, "provider"))
	}
}

func TestStatusUnknownRun(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	for _, flags := range [][]string{nil, {"--json"}, {"--mermaid"}} {
		r := cliWith(t, storeOf(fx), append([]string{"status", "nope", "--store", memDSN}, flags...)...)
		if r.code != 1 || r.out != "" || r.err != "run nope not found\n" {
			t.Errorf("%q: got %+v", flags, r)
		}
	}
}

func TestStatusUsageErrors(t *testing.T) {
	for _, c := range []struct {
		argv []string
		what string
	}{
		{[]string{"status"}, ""},
		{[]string{"status", "x"}, ""},
		{[]string{"status", "--store", "s"}, ""},
		{[]string{"status", "x", "y", "--store", "s"}, ""},
		{[]string{"status", "--nope"}, "unknown option --nope"},
		{[]string{"status", "x", "--store"}, "option --store needs a value"},
		{[]string{"status", "x", "--json=1", "--store", "s"}, "option --json takes no value"},
	} {
		op := &opener{}
		r := cliWith(t, op.options(), c.argv...)
		want := "usage: " + statusUsage + "\n"
		if c.what != "" {
			want = c.what + "\n" + want
		}
		if r.code != 2 || r.out != "" || r.err != want || len(op.calls) != 0 {
			t.Errorf("%q: got %+v", c.argv, r)
		}
	}
	r := cliWith(t, Options{}, "status", "--help", "x", "y")
	if r.code != 0 || r.out != "usage: "+statusUsage+"\n" || r.err != "" {
		t.Errorf("--help: %+v", r)
	}
}

// handRun writes a run at a gate whose absent values are Go's zero values:
// no wait reason, deadline or reminder, a gate with neither prompt nor
// outcomes, providers and transitions with empty fields, and no stored
// definition.
func handRun(ctx context.Context, tx store.Tx, gate store.Gate) error {
	return handRunOn(ctx, tx, gate, handHash)
}

// handHash is the hand-made run's definition hash.
const handHash = "0123456789abcdef"

// handRunOn is handRun pinned to the definition hash defHash.
func handRunOn(ctx context.Context, tx store.Tx, gate store.Gate, defHash string) error {
	if _, err := tx.InsertRun(ctx, store.Run{ID: "r_hand", PipelineID: "demo", DefHash: defHash, Status: store.RunInputRequired,
		CurrentStage: "g", CreatedAt: handTime, UpdatedAt: handTime.Add(5 * time.Millisecond)}); err != nil {
		return err
	}
	for _, sr := range []store.StageRun{
		{ID: "s_a", RunID: "r_hand", Stage: "a", Attempt: 1, Visit: 1, State: store.StateCompleted, Outcome: "ok",
			Runtime: &store.Runtime{}, CreatedAt: handTime},
		{ID: "s_g", RunID: "r_hand", Stage: "g", Attempt: 2, Visit: 1, RetryIndex: 1, State: store.StateInputRequired,
			Runtime: &store.Runtime{Provider: "p"}, CreatedAt: handTime.Add(time.Millisecond)},
	} {
		if _, err := tx.InsertStageRun(ctx, sr, store.InsertOptions{}); err != nil {
			return err
		}
	}
	gate.StageRunID = "s_g"
	gate.Kind = "operator"
	if err := tx.PutGate(ctx, gate); err != nil {
		return err
	}
	for _, tr := range []store.Transition{
		{RunID: "r_hand", To: "working", Event: "run_created", Actor: "api", At: handTime.Add(123 * time.Millisecond)},
		{RunID: "r_hand", StageRunID: "s_a", From: "working", To: "completed", Event: "stage_completed", Outcome: "ok", Actor: "agent:x", At: handTime},
	} {
		if _, err := tx.AppendTransition(ctx, tr); err != nil {
			return err
		}
	}
	return nil
}

// The Go values for the reference's nulls, and no coverage or diagram
// without a stored definition.
func TestStatusAbsentValues(t *testing.T) {
	st := handStore(t, func(ctx context.Context, tx store.Tx) error { return handRun(ctx, tx, store.Gate{}) })
	o := (&opener{st: st}).options()
	r := cliWith(t, o, "status", "r_hand", "--store", memDSN)
	want := `run: r_hand
pipeline: demo (0123456789ab)
status: input_required
stage: g
created: 2023-11-14T22:13:20.000Z
updated: 2023-11-14T22:13:20.005Z

live: g input_required attempt 2 visit 1 retry 1
  wait_reason: -
  deadline: -

gate: -
  outcomes: -
  remind_at: -

providers (per stage run):
  a attempt 1: -
  g attempt 2: p

transitions (last 2 of 2):
  1 run: - → working run_created api
  2 a: working → completed stage_completed [ok] agent:x
`
	if r.code != 0 || r.err != "" || r.out != want {
		t.Errorf("text:\n%s\nwant\n%s", r.out, want)
	}
	j := cliWith(t, o, "status", "r_hand", "--store", memDSN, "--json")
	wantJSON := `{"run_id":"r_hand","pipeline":"demo","def_hash":"0123456789abcdef","status":"input_required","current_stage":"g",` +
		`"created_at":"2023-11-14T22:13:20.000Z","updated_at":"2023-11-14T22:13:20.005Z",` +
		`"live":{"stage":"g","state":"input_required","attempt":2,"visit":1,"retry_index":1,"wait_reason":null,"deadline_at":null},` +
		`"gate":{"prompt":null,"outcomes":null,"remind_at":null},` +
		`"providers":[{"stage":"a","attempt":1,"provider":null,"model":null},{"stage":"g","attempt":2,"provider":"p","model":null}],` +
		`"transitions":[{"seq":1,"stage":null,"from":null,"to":"working","event":"run_created","outcome":null,"actor":"api","at":"2023-11-14T22:13:20.123Z"},` +
		`{"seq":2,"stage":"a","from":"working","to":"completed","event":"stage_completed","outcome":"ok","actor":"agent:x","at":"2023-11-14T22:13:20.000Z"}],` +
		`"edges":null}`
	if got, _ := format.EncodeJSON(statusJSONOf(t, j)); string(got) != wantJSON {
		t.Errorf("json:\n%s\nwant\n%s", got, wantJSON)
	}
	m := cliWith(t, o, "status", "r_hand", "--store", memDSN, "--mermaid")
	if m.code != 1 || m.out != "" || m.err != "sekaisen: error store the definition 0123456789abcdef of run r_hand is not in the store\n" {
		t.Errorf("--mermaid: %+v", m)
	}
	if m := cliWith(t, o, "status", "r_hand", "--store", memDSN, "--json", "--mermaid", "--schema", "demo"); m.code != 1 || m.out != "" ||
		m.err != "demo: error store the definition 0123456789abcdef of run r_hand is not in the store\n" {
		t.Errorf("--json --mermaid: %+v", m)
	}
}

// A turn waiting on a person: its last question under the live stage run,
// made printable in the text; no question at all without a wait.
func TestStatusQuestion(t *testing.T) {
	st := handStore(t, func(ctx context.Context, tx store.Tx) error {
		if _, err := tx.InsertRun(ctx, store.Run{ID: "r_ask", PipelineID: "demo", DefHash: handHash, Status: store.RunInputRequired,
			CurrentStage: "d", CreatedAt: handTime, UpdatedAt: handTime}); err != nil {
			return err
		}
		if _, err := tx.InsertStageRun(ctx, store.StageRun{ID: "s_d", RunID: "r_ask", Stage: "d", Attempt: 1, Visit: 1,
			State: store.StateInputRequired, DispatchedAt: handTime, AdapterRunID: "fr_1", CreatedAt: handTime}, store.InsertOptions{}); err != nil {
			return err
		}
		for _, q := range []string{"Which?", "Which branch,\x1b[2J again?"} {
			if _, err := tx.AppendTransition(ctx, store.Transition{RunID: "r_ask", StageRunID: "s_d", From: "working", To: "input_required",
				Event: "turn_input_required", Actor: "engine", At: handTime, Detail: []byte(`{"adapterRunId":"fr_1","question":` + jsonString(q) + `}`)}); err != nil {
				return err
			}
		}
		return nil
	})
	o := (&opener{st: st}).options()
	r := cliWith(t, o, "status", "r_ask", "--store", memDSN)
	if !strings.Contains(r.out, "\n  deadline: -\n  question: Which branch,[2J again?\n") {
		t.Errorf("text:\n%s", r.out)
	}
	live, _ := format.EncodeJSON(get(t, statusJSONOf(t, cliWith(t, o, "status", "r_ask", "--store", memDSN, "--json")), "live"))
	if !strings.HasSuffix(string(live), `"deadline_at":null,"question":"Which branch,\u001b[2J again?"}`) {
		t.Errorf("live %s", live)
	}
	gated := handStore(t, func(ctx context.Context, tx store.Tx) error { return handRun(ctx, tx, store.Gate{}) })
	g := cliWith(t, (&opener{st: gated}).options(), "status", "r_hand", "--store", memDSN)
	if strings.Contains(g.out, "question") {
		t.Errorf("a gate shows a question:\n%s", g.out)
	}
}

// A prompt and outcomes that are there but empty: "" and [] in JSON, the
// text's "-" for the empty list.
func TestStatusEmptyGate(t *testing.T) {
	empty := ""
	st := handStore(t, func(ctx context.Context, tx store.Tx) error {
		return handRun(ctx, tx, store.Gate{Prompt: &empty, Outcomes: []string{}, RemindAt: handTime.Add(time.Hour)})
	})
	o := (&opener{st: st}).options()
	r := cliWith(t, o, "status", "r_hand", "--store", memDSN)
	if !strings.Contains(r.out, "\ngate: \n  outcomes: -\n  remind_at: 2023-11-14T23:13:20.000Z\n") {
		t.Errorf("text:\n%s", r.out)
	}
	gate, _ := format.EncodeJSON(get(t, statusJSONOf(t, cliWith(t, o, "status", "r_hand", "--store", memDSN, "--json")), "gate"))
	if string(gate) != `{"prompt":"","outcomes":[],"remind_at":"2023-11-14T23:13:20.000Z"}` {
		t.Errorf("gate %s", gate)
	}
}

// A stored definition that does not load gives no coverage and no diagram;
// --mermaid says it cannot be loaded, and why in the words the engine uses
// for a pinned version.
func TestStatusDefinitionThatDoesNotLoad(t *testing.T) {
	l, err := format.Load(fixLoop)
	if err != nil {
		t.Fatal(err)
	}
	broken := []byte("format: [1\n")
	lb, err := format.LoadBytes("/demo/pipeline.yaml", broken, nil)
	if err != nil || len(lb.Problems) == 0 {
		t.Fatalf("%v %q", err, lb.Problems)
	}
	for _, c := range []struct {
		name string
		d    store.Definition
		why  string
	}{
		{"problems", store.Definition{Hash: lb.Hash, Source: broken}, "cannot be loaded: has problems: yaml: "},
		{"another hash", store.Definition{Hash: handHash, Source: l.Source, Briefs: l.BriefBytes}, "cannot be loaded: does not match its hash: it loads as " + l.Hash},
	} {
		st := handStore(t, func(ctx context.Context, tx store.Tx) error {
			if err := handRunOn(ctx, tx, store.Gate{}, c.d.Hash); err != nil {
				return err
			}
			c.d.PipelineID = "demo"
			return tx.PutDefinition(ctx, c.d)
		})
		o := (&opener{st: st}).options()
		m := cliWith(t, o, "status", "r_hand", "--store", memDSN, "--mermaid")
		prefix := "sekaisen: error store the definition " + c.d.Hash + " of run r_hand " + c.why
		if m.code != 1 || m.out != "" || !strings.HasPrefix(m.err, prefix) || strings.Count(m.err, "\n") != 1 {
			t.Errorf("%s: --mermaid %+v", c.name, m)
		}
		if r := cliWith(t, o, "status", "r_hand", "--store", memDSN); r.code != 0 || strings.Contains(r.out, "edges:") {
			t.Errorf("%s: text %+v", c.name, r)
		}
		if j := statusJSONOf(t, cliWith(t, o, "status", "r_hand", "--store", memDSN, "--json")); get(t, j, "edges") != nil {
			t.Errorf("%s: edges %v", c.name, get(t, j, "edges"))
		}
	}
}

// A stored definition that loads is drawn with the run's current stage and
// the edges it took.
func TestStatusDrawsTheStoredDefinition(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	r := cliWith(t, storeOf(fx), "status", fx.done, "--store", memDSN, "--mermaid")
	if r.code != 0 || !strings.Contains(r.out, "  class s_draft,s_check,s_publish taken\n  class s_done current\n") {
		t.Errorf("got %+v", r)
	}
}

// failOne is a store whose transactions fail one read, named by method.
type failOne struct {
	store.Store
	method string
}

func (f failOne) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return f.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		return fn(ctx, failOneTx{tx, f.method})
	})
}

type failOneTx struct {
	store.Tx
	method string
}

func (f failOneTx) fail(method string) error {
	if f.method == method {
		return errors.New(method + " failed")
	}
	return nil
}

func (f failOneTx) Run(ctx context.Context, id string) (store.Run, bool, error) {
	if err := f.fail("Run"); err != nil {
		return store.Run{}, false, err
	}
	if f.method == "Run:gone" {
		return store.Run{}, false, nil
	}
	return f.Tx.Run(ctx, id)
}

func (f failOneTx) ListStageRuns(ctx context.Context, sf store.StageRunFilter) ([]store.StageRun, error) {
	if err := f.fail("ListStageRuns"); err != nil {
		return nil, err
	}
	return f.Tx.ListStageRuns(ctx, sf)
}

func (f failOneTx) Transitions(ctx context.Context, runID string, limit int) ([]store.Transition, error) {
	if err := f.fail("Transitions"); err != nil {
		return nil, err
	}
	return f.Tx.Transitions(ctx, runID, limit)
}

func (f failOneTx) LiveStageRun(ctx context.Context, runID string) (store.StageRun, bool, error) {
	if err := f.fail("LiveStageRun"); err != nil {
		return store.StageRun{}, false, err
	}
	return f.Tx.LiveStageRun(ctx, runID)
}

func (f failOneTx) Gate(ctx context.Context, id string) (store.Gate, bool, error) {
	if err := f.fail("Gate"); err != nil {
		return store.Gate{}, false, err
	}
	return f.Tx.Gate(ctx, id)
}

func (f failOneTx) Definition(ctx context.Context, pipelineID, hash string) (store.Definition, bool, error) {
	if err := f.fail("Definition"); err != nil {
		return store.Definition{}, false, err
	}
	return f.Tx.Definition(ctx, pipelineID, hash)
}

// Every read of status is in its one transaction; any that fails ends the
// command with `<schema>: error store …`, exit 1, and nothing on Out.
func TestStatusReadFails(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	for _, method := range []string{"ListStageRuns", "Transitions", "LiveStageRun", "Gate", "Definition"} {
		o := (&opener{st: failOne{fx.st, method}}).options()
		r := cliWith(t, o, "status", fx.gated, "--store", memDSN)
		if r.code != 1 || r.out != "" || r.err != "sekaisen: error store "+method+" failed\n" {
			t.Errorf("%s: %+v", method, r)
		}
	}
}
