// A minimal adapter.Harness that keeps everything in memory, and a run of a
// pipeline on it. The harness starts no real agent: a turn runs until the
// host calls Finish. Replace the bodies with calls to your harness.
package adapter_test

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// MemoryHarness is the whole adapter interface, the optional AbortTurn
// included. The engine calls it from several goroutines, so a mutex guards
// its state.
type MemoryHarness struct {
	mu sync.Mutex
	// turns holds each turn by its harness run id, and order the run ids
	// in the order the turns started.
	turns map[string]*memoryTurn
	order []string
	// byKey holds run ids by idempotency key: a key seen again returns its
	// turn and starts nothing.
	byKey map[string]string
	// delivered is what Deliver was asked to tell each session.
	delivered []string
}

type memoryTurn struct {
	start   adapter.StartTurn
	outcome adapter.RunOutcome
}

var (
	_ adapter.Harness = (*MemoryHarness)(nil)
	_ adapter.Aborter = (*MemoryHarness)(nil)
)

// NewMemoryHarness returns a harness with no turns.
func NewMemoryHarness() *MemoryHarness {
	return &MemoryHarness{turns: map[string]*memoryTurn{}, byKey: map[string]string{}}
}

// Capabilities says what the harness can do.
func (h *MemoryHarness) Capabilities(context.Context) (adapter.Capabilities, error) {
	return adapter.Capabilities{
		TurnCap:              10 * time.Minute,
		MaxConcurrent:        2,
		CanAbort:             true,
		SubscriptionProvider: "demo-subscription",
	}, nil
}

// OpenSession has nothing to prepare: a session here is just a key.
func (h *MemoryHarness) OpenSession(context.Context, string, string) error {
	return nil
}

// StartTurn starts a turn, or returns the one already started under the
// same idempotency key.
func (h *MemoryHarness) StartTurn(_ context.Context, p adapter.StartTurn) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if runID, ok := h.byKey[p.IdempotencyKey]; ok {
		return runID, nil
	}
	runID := fmt.Sprintf("turn-%d", len(h.order)+1)
	h.byKey[p.IdempotencyKey] = runID
	h.turns[runID] = &memoryTurn{start: p, outcome: adapter.RunOutcome{State: adapter.StateRunning}}
	h.order = append(h.order, runID)
	return runID, nil
}

// ReadRunOutcome reports where a turn stands; one the harness never
// started is unknown.
func (h *MemoryHarness) ReadRunOutcome(_ context.Context, runID string) (adapter.RunOutcome, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.turns[runID]; ok {
		return t.outcome, nil
	}
	return adapter.RunOutcome{State: adapter.StateUnknown}, nil
}

// AbortTurn kills a running turn.
func (h *MemoryHarness) AbortTurn(_ context.Context, runID string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.turns[runID]
	if !ok || t.outcome.State != adapter.StateRunning {
		return false, nil
	}
	t.outcome = adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingKilled}
	return true, nil
}

// Deliver records a message for a session.
func (h *MemoryHarness) Deliver(_ context.Context, sessionKey, message string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.delivered = append(h.delivered, sessionKey+": "+message)
	return nil
}

// Finish is what a real harness does when the agent's turn ends.
func (h *MemoryHarness) Finish(runID string, ending adapter.Ending) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.turns[runID]; ok {
		t.outcome = adapter.RunOutcome{State: adapter.StateEnded, Ending: ending}
	}
}

// Last returns the turn started last, and false when none has started.
func (h *MemoryHarness) Last() (runID string, start adapter.StartTurn, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.order) == 0 {
		return "", adapter.StartTurn{}, false
	}
	runID = h.order[len(h.order)-1]
	return runID, h.turns[runID].start, true
}

// oneDefinition is the engine's definition source for a single pipeline.
type oneDefinition struct{ loaded *format.Loaded }

func (d oneDefinition) Current(pipelineID string) (*format.Loaded, bool) {
	return d.loaded, pipelineID == d.loaded.Def.ID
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

func Example() {
	ctx := context.Background()
	loaded, err := format.Load("../testdata/fixtures/defs/fix-loop/pipeline.yaml")
	if err != nil {
		log.Fatal(err)
	}
	if len(loaded.Problems) > 0 {
		log.Fatal(loaded.Problems)
	}
	registry := host.NewRegistry()
	err = registry.RegisterAction("demo.publish", func(context.Context, host.StageCtx, string) error { return nil })
	if err != nil {
		log.Fatal(err)
	}
	harness := NewMemoryHarness()
	var ids atomic.Int64
	eng, err := engine.New(engine.Options{
		Store:       memstore.New(),
		Harness:     harness,
		Registry:    registry,
		Definitions: oneDefinition{loaded},
		Clock:       engine.NewManualClock(time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)),
		// Counted ids, so the output below is the same on every run.
		NewID: func(prefix string) string { return fmt.Sprintf("%s_%d", prefix, ids.Add(1)) },
	})
	if err != nil {
		log.Fatal(err)
	}
	runID, err := eng.StartRun(ctx, "fix-loop", map[string]any{"topic": "rust"}, engine.StartOptions{})
	if err != nil {
		log.Fatal(err)
	}

	// Each tick starts the turn the run waits on; the agent then completes it.
	for _, outcome := range []string{"drafted", "pass"} {
		if err := eng.Tick(ctx); err != nil {
			log.Fatal(err)
		}
		turnID, turn, ok := harness.Last()
		if !ok {
			log.Fatal("no turn started")
		}
		fmt.Println(turn.Agent, turn.SessionKey, turn.IdempotencyKey)
		res, err := eng.Complete(ctx, engine.CompleteParams{Token: tokenOf(turn.Message), Outcome: outcome})
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(outcome, "->", res.Next, res.OK)
		harness.Finish(turnID, adapter.EndingOK)
	}

	// The publish action runs on a tick and the run reaches its end.
	view, err := eng.Status(ctx, runID)
	for range 3 {
		if err != nil || view.Run.Status != store.RunWorking {
			break
		}
		if err = eng.Tick(ctx); err == nil {
			view, err = eng.Status(ctx, runID)
		}
	}
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(view.Run.Status)
	// Output:
	// drafter run:r_1:drafter r_1:draft:1
	// drafted -> check true
	// checker run:r_1:checker r_1:check:1
	// pass -> publish true
	// completed
}
