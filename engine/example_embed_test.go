// A host that embeds the engine. It registers the functions its pipeline
// calls, checks the pipeline before it accepts it, opens a store, builds the
// engine around a harness, settles what was in flight and runs. It then
// takes one run through an agent turn, a check, an operator gate and an
// action to its end, and cancels a second run.
//
// The harness is a stand-in that records the turns it is asked to start; the
// example plays the agent and the operator. The store is in memory: a host
// that keeps its runs opens store/pgstore instead.
package engine_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/checks"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// reviewPipeline is the pipeline this host runs. A host usually reads it
// from a file with format.Load; it is inline here so the example stands
// alone.
const reviewPipeline = `format: 1
id: review
version: 1
inputs:
  type: object
  properties:
    topic: { type: string }
  required: [topic]
start: draft
stages:
  draft:
    type: agent
    agent: drafter
    brief: briefs/draft.md
    deadline: 30m
    outcomes:
      drafted: { next: ready }
  ready:
    type: check
    check: demo.ready
    outcomes: { ready: review, not_ready: failed }
  review:
    type: gate
    who: operator
    prompt: "Publish the draft about {{inputs.topic}}?"
    timeout: 24h
    outcomes:
      approve: { next: publish }
      reject: { next: failed }
  publish:
    type: action
    action: demo.publish
    next: done
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

// reviewBriefs are the briefs the pipeline names, by the path it writes.
var reviewBriefs = map[string][]byte{
	"briefs/draft.md": []byte("Write a short draft about {{inputs.topic}}.\n"),
}

// library is the engine's definition source: the version of each pipeline
// a new run starts on. A version is accepted only once the checks pass.
type library struct {
	mu      sync.Mutex
	current map[string]*format.Loaded
}

func (l *library) Current(pipelineID string) (*format.Loaded, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	loaded, ok := l.current[pipelineID]
	return loaded, ok
}

// accept checks a loaded definition against the host's registry and the
// harness's capabilities, and makes it the version new runs start on only
// when no check reports an error. Runs already started keep their version.
func (l *library) accept(ctx context.Context, loaded *format.Loaded, registry *host.Registry, caps adapter.Capabilities) error {
	findings, err := checks.Run(ctx, loaded, checks.Options{Registry: registry, Capabilities: &caps})
	if err != nil {
		return err
	}
	var errs []string
	for _, f := range findings {
		if f.Severity == diag.Error {
			errs = append(errs, f.Check+": "+f.Message)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s is refused: %s", loaded.Def.ID, strings.Join(errs, "; "))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.current[loaded.Def.ID] = loaded
	return nil
}

// stubHarness starts no agent: it hands each turn to the host on started,
// and a turn runs until the host calls finish.
type stubHarness struct {
	started chan adapter.StartTurn
	mu      sync.Mutex
	byKey   map[string]string // idempotency key -> run id
	ended   map[string]bool   // run id -> ended
}

func newStubHarness() *stubHarness {
	return &stubHarness{
		started: make(chan adapter.StartTurn, 16),
		byKey:   map[string]string{},
		ended:   map[string]bool{},
	}
}

func (h *stubHarness) Capabilities(context.Context) (adapter.Capabilities, error) {
	return adapter.Capabilities{TurnCap: 10 * time.Minute, MaxConcurrent: 2}, nil
}

func (h *stubHarness) OpenSession(context.Context, string, string) error { return nil }

func (h *stubHarness) StartTurn(_ context.Context, p adapter.StartTurn) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if runID, ok := h.byKey[p.IdempotencyKey]; ok {
		return runID, nil
	}
	runID := "turn-" + p.IdempotencyKey
	h.byKey[p.IdempotencyKey] = runID
	h.started <- p
	return runID, nil
}

func (h *stubHarness) ReadRunOutcome(_ context.Context, runID string) (adapter.RunOutcome, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ended[runID] {
		return adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK}, nil
	}
	return adapter.RunOutcome{State: adapter.StateRunning}, nil
}

func (h *stubHarness) Deliver(context.Context, string, string) error { return nil }

func (h *stubHarness) finish(idempotencyKey string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ended[h.byKey[idempotencyKey]] = true
}

// turn waits for the next turn the engine starts.
func (h *stubHarness) turn() (adapter.StartTurn, error) {
	select {
	case p := <-h.started:
		return p, nil
	case <-time.After(10 * time.Second):
		return adapter.StartTurn{}, errors.New("no turn started")
	}
}

// waitFor returns the next event of type E that match accepts, skipping the
// others.
func waitFor[E engine.Event](events <-chan engine.Event, match func(E) bool) (E, error) {
	for {
		select {
		case ev := <-events:
			if e, ok := ev.(E); ok && match(e) {
				return e, nil
			}
		case <-time.After(10 * time.Second):
			var e E
			return e, fmt.Errorf("no %T event", e)
		}
	}
}

// tokenOf reads the completion token from the footer the engine appends to
// every brief. An agent passes it to stage_complete; here the example plays
// the agent.
func tokenOf(message string) string {
	const prefix = "Your completion token is: "
	lines := strings.Split(message, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if token, ok := strings.CutPrefix(lines[i], prefix); ok {
			return token
		}
	}
	return ""
}

// countedIDs returns ids counted per prefix (r_1, r_2, s_1, ...), so the
// output below is the same on every run. A host leaves NewID nil for
// random ids.
func countedIDs() func(prefix string) string {
	var mu sync.Mutex
	next := map[string]int{}
	return func(prefix string) string {
		mu.Lock()
		defer mu.Unlock()
		next[prefix]++
		return fmt.Sprintf("%s_%d", prefix, next[prefix])
	}
}

func Example_embedding() {
	if err := embed(context.Background()); err != nil {
		log.Fatal(err)
	}
	// Output:
	// turn for drafter in run:r_1:drafter
	// drafted, next ready
	// gate review: Publish the draft about rust? [approve reject]
	// published r_1 under r_1:publish:1
	// r_1 completed at done
	// r_1 has already ended
	// r_2 canceled at draft
}

// embed is the host: it builds everything, runs the engine, and drives two
// runs.
func embed(ctx context.Context) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	// The functions the pipeline names. Each runs outside any transaction,
	// bounded by the engine's call timeout.
	published := make(chan string, 1)
	registry := host.NewRegistry()
	if err := registry.RegisterCheck("demo.ready", func(context.Context, host.StageCtx) (string, error) {
		return "ready", nil
	}); err != nil {
		return err
	}
	if err := registry.RegisterAction("demo.publish", func(_ context.Context, sc host.StageCtx, key string) error {
		published <- sc.RunID + " under " + key
		return nil
	}); err != nil {
		return err
	}

	// The definition, checked before any run can start on it.
	harness := newStubHarness()
	caps, err := harness.Capabilities(ctx)
	if err != nil {
		return err
	}
	loaded, err := format.LoadBytes("pipelines/review/pipeline.yaml", []byte(reviewPipeline),
		func(rel string) ([]byte, error) {
			if b, ok := reviewBriefs[rel]; ok {
				return b, nil
			}
			return nil, fs.ErrNotExist
		})
	if err != nil {
		return err
	}
	if len(loaded.Problems) > 0 {
		return fmt.Errorf("review: %v", loaded.Problems)
	}
	definitions := &library{current: map[string]*format.Loaded{}}
	if err := definitions.accept(ctx, loaded, registry, caps); err != nil {
		return err
	}

	eng, err := engine.New(engine.Options{
		Store:       memstore.New(),
		Harness:     harness,
		Registry:    registry,
		Definitions: definitions,
		Clock:       engine.NewManualClock(time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)),
		// Run ticks every 10 ms here, so the example ends quickly; the
		// default is 5 s.
		TickInterval: 10 * time.Millisecond,
		NewID:        countedIDs(),
	})
	if err != nil {
		return err
	}

	// Every event, once its transaction has committed. A listener runs on
	// the committing goroutine and must not block, so it only queues.
	events := make(chan engine.Event, 256)
	unsubscribe := eng.Subscribe(func(ev engine.Event) { events <- ev })
	defer unsubscribe()

	// Settle what was in flight when the engine last stopped, then tick
	// until ctx ends. Run reconciles too; calling Reconcile first stops the
	// host on a failure before it serves anything.
	if err := eng.Reconcile(ctx); err != nil {
		return err
	}
	ran := make(chan error, 1)
	go func() { ran <- eng.Run(ctx) }()
	err = drive(ctx, eng, harness, events, published)
	stop()
	return errors.Join(err, <-ran)
}

// drive plays the agent and the operator. One run: the agent drafts, the
// check passes, the operator approves at the gate, and the action
// publishes. A second run is canceled while its turn is in flight.
func drive(ctx context.Context, eng *engine.Engine, harness *stubHarness, events <-chan engine.Event, published <-chan string) error {
	runID, err := eng.StartRun(ctx, "review", map[string]any{"topic": "rust"}, engine.StartOptions{Actor: "operator:demo"})
	if err != nil {
		return err
	}
	turn, err := harness.turn()
	if err != nil {
		return err
	}
	fmt.Println("turn for", turn.Agent, "in", turn.SessionKey)
	res, err := eng.Complete(ctx, engine.CompleteParams{Token: tokenOf(turn.Message), Outcome: "drafted"})
	if err != nil {
		return err
	}
	if !res.OK {
		return errors.New(res.Error)
	}
	harness.finish(turn.IdempotencyKey)
	fmt.Println("drafted, next", res.Next)

	gate, err := waitFor(events, func(g engine.GateOpened) bool { return g.RunID == runID })
	if err != nil {
		return err
	}
	fmt.Println("gate", gate.Stage+":", *gate.Prompt, gate.Outcomes)
	if err := eng.ResolveGate(ctx, engine.GateAnswer{
		StageRunID: gate.StageRunID, Outcome: "approve", By: "operator:demo",
	}); err != nil {
		return err
	}
	end, err := waitFor(events, func(e engine.RunEnded) bool { return e.RunID == runID })
	if err != nil {
		return err
	}
	fmt.Println("published", <-published) // the action ran before the run ended
	fmt.Println(end.RunID, end.Status, "at", end.Stage)

	second, err := eng.StartRun(ctx, "review", map[string]any{"topic": "go"}, engine.StartOptions{})
	if err != nil {
		return err
	}
	if _, err := harness.turn(); err != nil {
		return err
	}
	if err := eng.Cancel(ctx, second, "operator:demo"); err != nil {
		return err
	}
	// A run that has ended cannot be canceled.
	if err := eng.Cancel(ctx, runID, "operator:demo"); errors.Is(err, engine.ErrRunEnded) {
		fmt.Println(runID, "has already ended")
	}
	view, err := eng.Status(ctx, second)
	if err != nil {
		return err
	}
	fmt.Println(view.Run.ID, view.Run.Status, "at", view.Run.CurrentStage)
	return nil
}
