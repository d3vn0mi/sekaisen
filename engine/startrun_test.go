package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

const flowYAML = `format: 1
id: flow
version: 1
inputs:
  type: object
  properties:
    topic: { type: string }
    n: { type: number }
  required: [topic]
defaults:
  priority: 5
start: draft
stages:
  draft:
    type: agent
    agent: drafter
    brief: briefs/draft.md
    outcomes:
      drafted:
        fields: { pr_url: string }
        next: check
      blocked: { next: failed }
      big:
        next:
          - { if: "inputs.n >= 2", to: publish }
          - { if: "attempts(draft) < 2", to: draft }
          - { to: done }
  check:
    type: agent
    agent: checker
    brief: briefs/check.md
    outcomes:
      pass: { next: publish }
      fail:
        fields: { findings: string }
        next:
          - { if: "count(check.fail) < 2", to: draft }
          - { to: failed }
      bad:
        fields: { findings: string }
        next:
          - { if: "check.findings > 1", to: draft }
          - { to: failed }
  publish:
    type: gate
    who: operator
    prompt: "Publish?"
    timeout: 1h
    outcomes:
      approve: { next: done }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

var flowBriefs = map[string][]byte{"briefs/draft.md": []byte("Draft {{inputs.topic}}.\n"), "briefs/check.md": []byte("Check.\n")}

// loadYAML loads a pipeline file over in-memory briefs, as a host would.
func loadYAML(t *testing.T, src string, briefs map[string][]byte) *format.Loaded {
	t.Helper()
	l, err := format.LoadBytes("/p/pipeline.yaml", []byte(src), func(rel string) ([]byte, error) {
		b, ok := briefs[rel]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return b, nil
	})
	if err != nil || len(l.Problems) > 0 {
		t.Fatalf("load: %v %q", err, l.Problems)
	}
	return l
}

// seqIDs gives ids r_000000000001, s_000000000002, … in order.
func seqIDs() func(string) string {
	var mu sync.Mutex
	n := 0
	return func(prefix string) string {
		mu.Lock()
		defer mu.Unlock()
		n++
		return fmt.Sprintf("%s_%012d", prefix, n)
	}
}

// startEngine is a dispatching engine on st over the definitions of src,
// with a manual clock at t0 and ids in order.
func startEngine(t *testing.T, st store.Store, src sourceOf, opts ...func(o *Options)) *Engine {
	t.Helper()
	return testEngine(t, st, append([]func(o *Options){func(o *Options) {
		o.CompletionOnly = false
		o.Harness = fakeharness.New()
		o.Definitions = src
		o.NewID = seqIDs()
	}}, opts...)...)
}

func mustStart(t *testing.T, e *Engine, pipeline string, inputs any, o StartOptions) string {
	t.Helper()
	id, err := e.StartRun(context.Background(), pipeline, inputs, o)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mustStatus(t *testing.T, e *Engine, runID string) StatusView {
	t.Helper()
	v, err := e.Status(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// logOf is the run's whole log as event, from, to, actor and detail.
func logOf(t *testing.T, st store.Store, runID string) []string {
	t.Helper()
	_, _, ts := snapshot(t, st, runID)
	out := make([]string, len(ts))
	for i, tr := range ts {
		out[i] = fmt.Sprintf("%s %s>%s %s %s", tr.Event, tr.From, tr.To, tr.Actor, string(tr.Detail))
	}
	return out
}

func TestStartRun(t *testing.T) {
	st := memstore.New()
	l := loadYAML(t, flowYAML, flowBriefs)
	e := startEngine(t, st, sourceOf{"flow": l})
	var rec recorder
	e.Subscribe(rec.add)

	id := mustStart(t, e, "flow", map[string]any{"topic": "<rust & go>", "n": 1}, StartOptions{Actor: "test"})
	if id != "r_000000000001" {
		t.Fatalf("run id %s", id)
	}
	v := mustStatus(t, e, id)
	want := store.Run{
		ID: id, PipelineID: "flow", DefHash: l.Hash, Inputs: []byte(`{"n":1,"topic":"<rust & go>"}`),
		Status: store.RunWorking, CurrentStage: "draft", Priority: 5, CreatedAt: t0, UpdatedAt: t0, Version: 2,
	}
	if !reflect.DeepEqual(v.Run, want) {
		t.Fatalf("run\n got %+v\nwant %+v", v.Run, want)
	}
	live := v.Live
	if live == nil || live.ID != "s_000000000002" || live.Stage != "draft" || live.State != store.StateSubmitted ||
		live.Attempt != 1 || live.Visit != 1 || live.RetryIndex != 0 || live.IdempotencyKey != id+":draft:1" ||
		!live.CreatedAt.Equal(t0) || !live.WakeAt.IsZero() || v.Gate != nil {
		t.Fatalf("live %+v gate %+v", live, v.Gate)
	}
	wantLog := []string{
		`run_created >working test {"pipeline":"flow","hash":"` + l.Hash + `"}`,
		`stage_submitted >submitted test `,
	}
	if got := logOf(t, st, id); !reflect.DeepEqual(got, wantLog) {
		t.Fatalf("log\n got %q\nwant %q", got, wantLog)
	}
	wantEv := []Event{StageChanged{RunID: id, StageRunID: live.ID, Stage: "draft", To: store.StateSubmitted}}
	if got := rec.got(); !reflect.DeepEqual(got, wantEv) {
		t.Fatalf("events %+v", got)
	}

	// The definition is stored as its bytes, briefs included.
	err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		d, ok, err := tx.Definition(ctx, "flow", l.Hash)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("the definition was not stored")
		}
		if d.Version != 1 || string(d.Source) != flowYAML || !reflect.DeepEqual(d.Briefs, flowBriefs) || !d.LoadedAt.Equal(t0) {
			return fmt.Errorf("definition %+v", d)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// The actor defaults to api, the priority to the definition's, and a
	// given priority wins. Inputs keep a decoded object's key order.
	in := format.NewObject()
	for _, k := range []string{"topic", "b", "10", "2"} {
		in.Set(k, "x")
	}
	id2 := mustStart(t, e, "flow", in, StartOptions{})
	zero := 0
	id3 := mustStart(t, e, "flow", map[string]any{"topic": "t"}, StartOptions{Priority: &zero})
	r2, r3 := mustStatus(t, e, id2).Run, mustStatus(t, e, id3).Run
	if string(r2.Inputs) != `{"2":"x","10":"x","topic":"x","b":"x"}` || r2.Priority != 5 || r3.Priority != 0 {
		t.Fatalf("runs %+v %+v", r2, r3)
	}
	if got := logOf(t, st, id2); !strings.HasPrefix(got[0], "run_created >working api ") || !strings.HasPrefix(got[1], "stage_submitted >submitted api") {
		t.Fatalf("log %q", got)
	}
}

// A run whose start stage is not an agent stage is woken by the tick from
// now, and one that starts on an end stage ends at once.
func TestStartRunOtherStarts(t *testing.T) {
	st := memstore.New()
	wait := loadYAML(t, "format: 1\nid: w\nversion: 1\nstart: pause\nstages:\n  pause: { type: wait, for: 1m, next: done }\n  done: { type: end, status: completed }\n", nil)
	end := loadYAML(t, "format: 1\nid: e\nversion: 1\nstart: done\nstages:\n  done: { type: end, status: canceled }\n", nil)
	e := startEngine(t, st, sourceOf{"w": wait, "e": end})
	var rec recorder
	e.Subscribe(rec.add)

	w := mustStart(t, e, "w", nil, StartOptions{})
	if live := mustStatus(t, e, w).Live; live == nil || !live.WakeAt.Equal(t0) || live.Stage != "pause" {
		t.Fatalf("wait %+v", live)
	}

	id := mustStart(t, e, "e", nil, StartOptions{})
	v := mustStatus(t, e, id)
	if v.Live != nil || v.Run.Status != store.RunCanceled || v.Run.CurrentStage != "done" || !v.Run.EndedAt.Equal(t0) {
		t.Fatalf("ended at start: %+v", v)
	}
	wantLog := []string{
		`run_created >working api {"pipeline":"e","hash":"` + end.Hash + `"}`,
		`run_ended working>canceled api {"stage":"done"}`,
	}
	if got := logOf(t, st, id); !reflect.DeepEqual(got, wantLog) {
		t.Fatalf("log\n got %q\nwant %q", got, wantLog)
	}
	if got := rec.got(); got[len(got)-1] != (RunEnded{RunID: id, Status: store.RunCanceled, Stage: "done"}) {
		t.Fatalf("events %+v", got)
	}
}

func TestStartRunMessages(t *testing.T) {
	flow := loadYAML(t, flowYAML, flowBriefs)
	loose := loadYAML(t, "format: 1\nid: loose\nversion: 1\nstart: done\nstages:\n  done: { type: end, status: completed }\n", nil)
	broken := *flow
	broken.Problems = []string{"/stages: bad", "/start: worse"}
	many := loadYAML(t, "format: 1\nid: many\nversion: 1\ninputs:\n  type: object\n  required: [a, b, c, d, e, f, g, h, i, j, k, l]\nstart: done\nstages:\n  done: { type: end, status: completed }\n", nil)
	manyProblems, err := format.ValidateJSON(many.Def.Inputs, format.NewObject(), "")
	if err != nil || len(manyProblems) != 12 {
		t.Fatalf("problems %q %v", manyProblems, err)
	}
	src := sourceOf{"flow": flow, "loose": loose, "broken": &broken, "many": many, "nil": nil}

	for _, tc := range []struct {
		name     string
		only     bool
		pipeline string
		inputs   any
		want     string
	}{
		{"completion-only", true, "flow", nil, "a completion-only engine starts no runs"},
		{"no definition", false, "missing", nil, "no definition is loaded for missing"},
		{"a nil definition", false, "nil", nil, "no definition is loaded for nil"},
		{"problems", false, "broken", nil, "definition broken has problems: /stages: bad; /start: worse"},
		{"a missing input", false, "flow", map[string]any{"title": 1}, "invalid inputs: /topic: is required"},
		{"not an object", false, "flow", "rust", "invalid inputs: : must be object"},
		{"no schema, not an object", false, "loose", []any{1.0}, "invalid inputs: inputs must be an object"},
		{"a Go value JSON has no form for", false, "loose", map[string]any{"c": make(chan int)}, "invalid inputs: /c: unsupported value of Go type chan int"},
		{"the first ten problems", false, "many", nil, "invalid inputs: " + strings.Join(manyProblems[:10], "; ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := memstore.New()
			e := startEngine(t, st, src, func(o *Options) { o.CompletionOnly = tc.only })
			id, err := e.StartRun(context.Background(), tc.pipeline, tc.inputs, StartOptions{})
			if err == nil || err.Error() != tc.want || !errors.Is(err, ErrInvalid) || id != "" {
				t.Fatalf("StartRun = %q, %v; want %q", id, err, tc.want)
			}
			assertNoRuns(t, st)
		})
	}

	// Without a schema, any object starts, nil as {}.
	st := memstore.New()
	e := startEngine(t, st, src)
	id := mustStart(t, e, "loose", nil, StartOptions{})
	if got := string(mustStatus(t, e, id).Run.Inputs); got != "{}" {
		t.Fatalf("inputs %s", got)
	}
}

func assertNoRuns(t *testing.T, st store.Store) {
	t.Helper()
	err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		runs, err := tx.ListRuns(ctx, store.RunFilter{Limit: 10})
		if err == nil && len(runs) > 0 {
			err = fmt.Errorf("runs were stored: %+v", runs)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestStatus(t *testing.T) {
	st := memstore.New()
	e := startEngine(t, st, sourceOf{"flow": loadYAML(t, flowYAML, flowBriefs)})
	if _, err := e.Status(context.Background(), "nope"); err == nil || err.Error() != "unknown run nope" || !errors.Is(err, ErrUnknownRun) {
		t.Fatalf("Status(nope) = %v", err)
	}
	id := mustStart(t, e, "flow", map[string]any{"topic": "t"}, StartOptions{})
	live := mustStatus(t, e, id).Live
	prompt := "Publish?"
	err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		for i := range 25 {
			if _, err := tx.AppendTransition(ctx, store.Transition{RunID: id, Event: fmt.Sprintf("e%d", i), At: t0}); err != nil {
				return err
			}
		}
		return tx.PutGate(ctx, store.Gate{StageRunID: live.ID, Kind: "operator", Prompt: &prompt, Outcomes: []string{"approve"}})
	})
	if err != nil {
		t.Fatal(err)
	}
	// A completion-only engine reads status too.
	v := mustStatus(t, testEngine(t, st), id)
	if len(v.Transitions) != 20 || v.Transitions[0].Event != "e5" || v.Transitions[19].Event != "e24" {
		t.Fatalf("transitions %+v", v.Transitions)
	}
	if v.Live == nil || v.Live.ID != live.ID || v.Gate == nil || *v.Gate.Prompt != "Publish?" {
		t.Fatalf("live %+v gate %+v", v.Live, v.Gate)
	}

	// An ended run has no live stage run and no gate.
	err = e.commit(context.Background(), func(c *txc) error {
		run, _, err := c.tx.Run(c.ctx, id)
		if err != nil {
			return err
		}
		rc, err := c.runOf(run)
		if err != nil {
			return err
		}
		sr, _, err := c.tx.StageRun(c.ctx, live.ID)
		if err != nil {
			return err
		}
		if err := c.move(&sr, store.StateCanceled); err != nil {
			return err
		}
		return rc.endRun("done", store.RunCanceled, "test")
	})
	if err != nil {
		t.Fatal(err)
	}
	if v := mustStatus(t, e, id); v.Live != nil || v.Gate != nil || v.Run.Status != store.RunCanceled {
		t.Fatalf("ended: %+v", v)
	}
}
