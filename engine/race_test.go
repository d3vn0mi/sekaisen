package engine

import (
	"context"
	"sync"
	"testing"

	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
)

// Completions and progress notes from several goroutines race ticks from
// several others: each attempt completes once, every repeat is answered as
// already applied, and -race finds nothing.
func TestCompleteRaceTick(t *testing.T) {
	r := loopRig(t)
	caps := fakeharness.DefaultCapabilities()
	caps.MaxConcurrent = 100
	r.h.SetCapabilities(caps)
	const runs, callers = 12, 3
	var ids []string
	for range runs {
		ids = append(ids, r.start(t, "review-loop", map[string]any{"topic": "rust"}))
	}
	r.tick(t)
	var tokens []string
	for _, c := range r.h.Calls() {
		tokens = append(tokens, tokenIn(t, c.Message))
	}
	if len(tokens) != runs {
		t.Fatalf("%d turns", len(tokens))
	}

	var wg sync.WaitGroup
	results := make(chan Result, runs*callers)
	stop := make(chan struct{})
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := r.e.Tick(context.Background()); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	var callersWG sync.WaitGroup
	for _, tok := range tokens {
		for range callers {
			callersWG.Go(func() {
				if _, err := r.e.Progress(context.Background(), ProgressParams{Token: tok, Note: "half"}); err != nil {
					t.Error(err)
				}
				res, err := r.e.Complete(context.Background(), CompleteParams{Token: tok, Outcome: "drafted", Fields: raw(`{"pr_url":"u"}`)})
				if err != nil {
					t.Error(err)
				}
				results <- res
			})
		}
	}
	callersWG.Wait()
	close(stop)
	wg.Wait()
	close(results)

	applied := map[string]int{}
	for res := range results {
		switch {
		case res.OK && res.Next == "check":
			applied[res.Applied]++
		case res.Error == stageChanged:
			applied["conflict"]++
		default:
			t.Errorf("result: %+v", res)
		}
	}
	if applied["now"] != runs || applied["already"]+applied["conflict"] != runs*(callers-1) {
		t.Errorf("results: %v", applied)
	}
	for _, id := range ids {
		draft := r.rows(t, id)[0]
		if draft.State != store.StateCompleted || count(r.events(t, id), "stage_completed") != 1 {
			t.Errorf("run %s: %+v %q", id, draft, r.events(t, id))
		}
	}
}
