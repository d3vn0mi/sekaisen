# Embedding the engine

The engine is a Go library, `github.com/d3vn0mi/sekaisen/engine`. A host program builds it from four
things it owns (a registry of host functions, a definition source, a store and a harness), runs it,
and starts, answers and cancels runs through it. This page walks through a complete host. The
ideas behind it are in [the design](design.md), the harness interface in [the adapter
reference](adapter.md), the PostgreSQL store in [the store](store.md), and the commands that read the
same store in [the CLI](cli.md).

Most pipelines need no host of their own: [`sekaisen serve`](serve.md) is a ready-made one,
configured by a file, with a control socket for the operators. It runs a check, an action or a poll
gate's fact as a command ([hooks](serve.md#hooks)), and agents on the OpenClaw gateway or, as
[command harnesses](serve.md#command-harnesses), as a command on the host. Write a host when the
pipeline's functions belong in Go, or its agents run on a harness `serve` does not offer.

The Go blocks on this page are copies of example files in the repository, which `go test` compiles,
and runs where they have an `// Output:` line. The whole host is at [the end](#the-whole-host).

## The registry

A pipeline names its checks, actions and polled facts; the host registers a Go function under each
name in a `host.Registry` (`host.NewRegistry()`, or the zero value):

| Call | The function | What it returns |
|---|---|---|
| `RegisterCheck(name, fn)` | `func(ctx, host.StageCtx) (string, error)` | The name of the outcome to follow |
| `RegisterAction(name, fn)` | `func(ctx, host.StageCtx, idempotencyKey string) error` | Whether the side effect succeeded |
| `RegisterFact(name, fn)` | `func(ctx, host.StageCtx) (bool, error)` | Whether a poll gate's fact holds |
| `AddHostCheck(fn)` | `func(ctx, *format.Definition, *format.Loaded) ([]diag.Finding, error)` | Findings of the host's own, run by `checks.Run` after the built-in checks |

A second registration of a name returns an error wrapping `host.ErrDuplicate`. Register everything
before the engine starts: a filled registry is safe for concurrent reads, but registration is not
synchronised.

`host.StageCtx` tells a function which run and stage it serves: `RunID`, `Stage`, the run's
`Inputs`, the engine's `Now`, and `Field(stage, name)` for a field a finished stage reported. An
action also gets the attempt's idempotency key, `<run>:<stage>:<attempt>` (`<run>:cancel` for the
`on_cancel` action), so an effect that is called again for the same attempt, as after a crash, can
be done once.

The engine calls these functions outside any store transaction, each with a `ctx` that ends when the
call timeout passes (`Options.CallTimeout`, 30 seconds by default). A check or action that returns an
error ends its attempt as `turn_error`, and one that outlives the timeout ends it as `timeout`; an
action's retry policy decides what follows. A check that returns an outcome its stage does not
declare ends its attempt at once, without a retry. A fact that fails backs off and is polled again. A
function must return once its `ctx` ends: Go cannot stop one that does not, so the engine stops
waiting, reports it once through `Options.OnError`, and the goroutine runs on.

## The definition source

The engine asks its `engine.DefinitionSource` which version of a pipeline a new run starts on. The
interface has one method, `Current(pipelineID string) (*format.Loaded, bool)`.

`format.Load(path)` reads a pipeline file and the briefs it names (a brief must stay inside the
pipeline's folder); `format.LoadBytes(path, data, readBrief)` does the same for bytes the host
already holds. A definition that does not load is not an error: its problems are in
`Loaded.Problems`, and `StartRun` refuses a definition that has any.

Run `checks.Run` on a definition before the source hands it out. It runs every check
`sekaisen check` runs (schema, references, graph, termination, policy, timing and failure) and then
the registry's host checks. Give it the registry, so only a name the host never registered is an
error, and the harness's capabilities, so a turn cap above the harness's and a provider policy the
harness cannot hold are errors too. In the example, `library.accept` makes a version current only
when no finding is an error.

A run is pinned to the version it started on. The engine stores that version's file and briefs, and
loads them again from the store for as long as the run lasts, so a new version in the source changes
only the runs that start after it.

## The store

The engine keeps everything it knows in a `store.Store`. Two implement it:

- `store/pgstore`, for a host whose runs must outlive the process. `pgstore.Open` takes a
  `pgxpool.Pool` the host keeps, creates or migrates the schema, and binds it to one harness
  instance. Roles, grants, passwords and upgrades are in [the store](store.md).
- `store/memstore` (`memstore.New()`), in memory, for simulation and tests.

<!-- example: store/pgstore/example_test.go -->
```go
// Opening the PostgreSQL store for a dispatching engine. It needs a
// database, so it is compiled but not run.
package pgstore_test

import (
	"context"
	"log"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

func ExampleOpen() {
	if err := openForEngine(context.Background()); err != nil {
		log.Fatal(err)
	}
}

// openForEngine opens the store a dispatching engine runs on, as the role
// that owns the schema.
func openForEngine(ctx context.Context) error {
	// No password in the connection string: peer authentication over the
	// local socket, or a passfile only the host's user can read.
	pool, err := pgxpool.New(ctx, "host=/run/postgresql dbname=demo user=demo_owner")
	if err != nil {
		return err
	}
	defer pool.Close() // the pool stays the host's: Store.Close leaves it open

	// Open waits for a lock any role on the database can hold, so bound it.
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	st, err := pgstore.Open(octx, pool, pgstore.Options{
		Schema:  "demo",         // one schema per program; "sekaisen" when empty
		Harness: "demo-harness", // the harness instance this schema is bound to
	})
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }() // Close only marks the store closed; it cannot fail

	// st is the engine's Options.Store. Each transition sends a NOTIFY on
	// this channel, a wake-up hint for a host that listens.
	log.Println("transitions notify", st.Channel())
	return nil
}
```

## The harness

The harness is the system that runs agent turns, behind `adapter.Harness`. [The adapter
reference](adapter.md) describes the interface call by call; [the OpenClaw adapter](openclaw.md) is
one for an OpenClaw gateway. The example's `stubHarness` starts no agent: it hands each turn to the
host, which plays the agent and calls `Engine.Complete` with the token from the brief's footer.

## Building the engine

`engine.New(engine.Options{...})` checks the options and returns the engine; its errors are about the
options themselves.

| Field | Default | Meaning |
|---|---|---|
| `Store` | required | The store |
| `Harness` | required unless `CompletionOnly` | The harness |
| `Registry` | an empty registry | The host's checks, actions and facts |
| `Definitions` | required unless `CompletionOnly` | The definition source |
| `Clock` | `engine.SystemClock()` | The engine's only source of time; `engine.NewManualClock` for tests |
| `TickInterval` | 5 s | The time between ticks of `Run` |
| `CompletionOnly` | false | Only take completions: no tick, no turns, no token secret (see [the adapter reference](adapter.md#completion-only-mode-and-the-mcp-server)) |
| `TokenSecret` | a random secret in memory | What each attempt's completion token is derived from: at least 32 bytes, kept out of the store, the same for every engine on one schema |
| `CallTimeout` | 30 s | The bound on every harness call and host function, and a third of the lease on a reserved turn |
| `Concurrency` | 4 | How many calls one tick pass makes at once |
| `Scheduler` | `scheduler.Default()` | Which submitted agent stage runs start a turn: one working stage run per agent per session key, and no more turns than the harness's `MaxConcurrent`, nor than a lane pool's for its agents (`Capabilities.LanePools`) |
| `NewID` | random ids | Ids for runs (`r_…`) and stage runs (`s_…`) |
| `OnError` | a line on stderr, prefixed `sekaisen: ` | What the engine could not do and carried on past |
| `CompletionTools` | `stage_complete` and `stage_progress` | The names of the two completion tools as the agent sees them (`engine.CompletionTools{Complete, Progress}`; an empty one keeps its default): the brief's footer names them, and `StartTurn.Tools` lists them. Each matches `^[A-Za-z0-9_.:-]{1,64}$` and the two differ; `engine.CheckCompletionTools` makes the same check before `New` does |

Without a `TokenSecret`, a turn resent after a restart carries a new token under a new turn key, so
a host that keeps its runs gives one, read from a file only it can read.

## Starting and running

- `Engine.Reconcile(ctx)` settles what was in flight when the engine last stopped. It reads every
  agent stage run with a turn in flight from the harness: a turn that ended is classified, one the
  harness no longer knows ends `lost` (unless it was dispatched less than one call timeout ago), one
  still running is kept, and one that cannot be read yet is left to the ticks. Aborts still due are
  asked again. Every decision is logged with the actor `engine:reconcile`. A dispatch recorded
  without its turn is sent again by a tick, under the same key, once its lease has lapsed.
- `Engine.Run(ctx)` reconciles, then ticks at once and every `TickInterval` until `ctx` ends, and
  returns nil then. A reconciliation that fails returns its error before any tick; a tick that fails
  is reported through `OnError`, and the next one runs on time. Calling `Reconcile` before `Run`, as
  the example does, lets the host stop on a failure before it serves anything.
- `Engine.Tick(ctx)` makes one pass, for a host that drives the engine from its own loop instead of
  `Run`.
- `Engine.Wake()` asks `Run` for a pass now rather than at the next interval, as after a
  `StartRun`, so the first stage goes out at once. A pass already in flight may have read the work
  before it was committed, so `Run` makes one more pass after it. It never blocks, and without a `Run`
  loop it does nothing.
- `Engine.LastTick()` is when the last pass ended, by the engine's clock (zero before the first), and
  `Engine.TickAge()` how long ago that was by the wall clock, with false before the first pass. A host
  watches the age to see that the engine still ticks.
- `Engine.Resettle(ctx)` settles the turns in flight again, as after a restart of the harness under a
  running engine; a host calls it when its harness says so (see [the OpenClaw
  adapter](openclaw.md#run-reconnected-and-engineresettle)).

A completion-only engine has nothing to run: `Run`, `Tick`, `Reconcile` and `Resettle` return at
once.

## Runs

| Call | What it does |
|---|---|
| `StartRun(ctx, pipelineID, inputs, engine.StartOptions{Priority, Actor})` | Starts a run of the source's current version and returns its id. The inputs must validate against the definition's input schema |
| `ResolveGate(ctx, engine.GateAnswer{StageRunID, Outcome, By, Note})` | Answers an open operator gate with one of its outcomes; `By` names who answered |
| `Cancel(ctx, runID, actor)` | Cancels a run that has not ended: its live stage run is canceled, the turn is aborted where the harness can, and the definition's `on_cancel` action, when it names one, runs once |
| `CancelWith(ctx, runID, actor, engine.CancelOptions{Reason})` | `Cancel`, with a reason of at most 4096 bytes kept as `reason` in the detail of `run_canceled` |
| `Runs(ctx, store.RunFilter{...})` | Lists the runs the filter selects, by status and pipeline, up to its `Limit` (at least 1), in the order it asks for |
| `Status(ctx, runID)` | Reads the run, its live stage run, that stage run's gate, and its last 20 transitions, oldest first |
| `Complete(ctx, engine.CompleteParams{...})`, `Progress(ctx, engine.ProgressParams{...})` | The completion contract (see [the adapter reference](adapter.md#the-completion-contract)); `completion.Tools(eng)` wraps both as tools |

A refused call returns an error wrapping one of `engine.ErrInvalid` (bad arguments, inputs that do
not validate, a pipeline with no definition or one with problems, a provider policy other than
`fleet` on a harness that cannot report which provider ran a turn, a completion-only engine asked to
start a run, a `Runs` limit below 1 or an unknown status, a cancel reason over 4096 bytes),
`engine.ErrUnknownRun`, `engine.ErrRunEnded` (canceling a run that has ended) or
`engine.ErrGate` (answering a stage run that is not an open operator gate). Any other error is the
store's, the harness's when `StartRun` cannot read its capabilities for such a policy, or that of a
stored definition whose pipeline file and briefs no longer load to its hash; a transaction that
keeps losing to concurrent ones is tried four times in all, then the error wraps
`store.ErrConflict`.

Who may answer a gate is the host's business: the engine requires a `By` and records it, and checks
nothing else about it.

## Events

`Engine.Subscribe(fn)` calls `fn` with every event from then on, once the transaction that made it
has committed, and returns a function that stops the calls:

| Event | When |
|---|---|
| `engine.StageChanged` | A stage run changed state. On the supervisor's new stage run that a hand-off entered, `Handoff` is set: the stage that handed off, its stage run, and the ending or the outcome it ended with (see [the supervisor](format.md#the-hand-off)); nil otherwise |
| `engine.GateOpened` | A gate began waiting, with its rendered prompt and its outcomes |
| `engine.GateReminder` | An operator gate is still open past its timeout |
| `engine.RunEnded` | A run ended, with its status and the stage it ended in |

`fn` runs on the goroutine that committed, and may be called from several goroutines at once. It
must not block for long, since that call waits for it, and must not call `Tick`. A listener that
panics is recovered and reported through `OnError`. The example only queues each event on a buffered
channel and handles it on its own goroutine.

## The whole host

The file is `engine/example_embed_test.go`. It registers a check and an action, checks an inline
pipeline before it accepts it, builds the engine on an in-memory store and a stub harness, then
reconciles and runs it. One run goes through an agent turn, the check, an operator gate and the
action to its end; a second is canceled while its turn is in flight. `go test` checks its output.

<!-- example: engine/example_embed_test.go -->
```go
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
```
