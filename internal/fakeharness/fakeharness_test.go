package fakeharness

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
)

func start(t *testing.T, h *Harness, key string) string {
	t.Helper()
	id, err := h.StartTurn(context.Background(), adapter.StartTurn{Agent: "drafter", SessionKey: "run:r:drafter", Message: "m", IdempotencyKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func read(t *testing.T, h *Harness, runID string) adapter.RunOutcome {
	t.Helper()
	o, err := h.ReadRunOutcome(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestCapabilities(t *testing.T) {
	ctx := context.Background()
	h := New()
	got, err := h.Capabilities(ctx)
	want := adapter.Capabilities{TurnCap: 10 * time.Minute, MaxConcurrent: 8, CanAbort: true, ReportsRuntime: true}
	if err != nil || got.TurnCap != want.TurnCap || got.MaxConcurrent != want.MaxConcurrent || !got.CanAbort || !got.ReportsRuntime ||
		got.SubscriptionProvider != "" || got.AgentTools != nil {
		t.Errorf("Capabilities = %+v, %v", got, err)
	}
	h.SetCapabilities(adapter.Capabilities{TurnCap: time.Minute, MaxConcurrent: 1, SubscriptionProvider: "included"})
	if got, _ := h.Capabilities(ctx); got.SubscriptionProvider != "included" || got.MaxConcurrent != 1 || got.ReportsRuntime {
		t.Errorf("after SetCapabilities: %+v", got)
	}
	ready := false
	h.OnCapabilities(func(context.Context) error {
		if !ready {
			return errors.New("not ready")
		}
		return nil
	})
	if _, err := h.Capabilities(ctx); err == nil || err.Error() != "not ready" {
		t.Errorf("hook error: %v", err)
	}
	ready = true
	if got, err := h.Capabilities(ctx); err != nil || got.SubscriptionProvider != "included" {
		t.Errorf("hook passing: %+v, %v", got, err)
	}
	h.OnCapabilities(nil)
	if _, err := h.Capabilities(ctx); err != nil {
		t.Error(err)
	}
}

func TestStartTurnOncePerKey(t *testing.T) {
	h := New()
	if a, b := start(t, h, "r:draft:1"), start(t, h, "r:draft:2"); a != "fr_1" || b != "fr_2" {
		t.Errorf("ids %q %q", a, b)
	}
	if again := start(t, h, "r:draft:1"); again != "fr_1" {
		t.Errorf("a resend got %q", again)
	}
	if got := start(t, h, "r:draft:1:2"); got != "fr_3" {
		t.Errorf("a new key got %q", got)
	}
	calls := h.Calls()
	keys := make([]string, len(calls))
	for i, c := range calls {
		keys[i] = c.IdempotencyKey
	}
	if want := []string{"r:draft:1", "r:draft:2", "r:draft:1", "r:draft:1:2"}; !slices.Equal(keys, want) {
		t.Errorf("calls %q", keys)
	}
}

func TestBeforeStart(t *testing.T) {
	ctx := context.Background()
	h := New()
	refuse := true
	var seen []string
	h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
		seen = append(seen, p.IdempotencyKey)
		if refuse {
			return errors.New("refused")
		}
		// A fast agent: back into the harness from inside the call.
		if _, err := h.Capabilities(ctx); err != nil {
			return err
		}
		h.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
		return nil
	})
	if id, err := h.StartTurn(ctx, adapter.StartTurn{IdempotencyKey: "k"}); err == nil || id != "" {
		t.Fatalf("a refused turn: %q, %v", id, err)
	}
	if got := len(h.Calls()); got != 1 {
		t.Errorf("a refused call is recorded: %d calls", got)
	}
	refuse = false
	if id := start(t, h, "k"); id != "fr_1" {
		t.Errorf("a refused turn took an id: %q", id)
	}
	if o := read(t, h, "fr_1"); o.State != adapter.StateEnded {
		t.Errorf("outcome %+v", o)
	}
	if !slices.Equal(seen, []string{"k", "k"}) {
		t.Errorf("hook saw %q", seen)
	}
	h.BeforeStart(nil)
	if id := start(t, h, "k2"); id != "fr_2" {
		t.Errorf("without a hook: %q", id)
	}
}

// An AfterStart error is StartTurn's, and the turn stays started under its
// key, so a resend gets it back, as from a harness that took a request
// whose answer was lost.
func TestAfterStart(t *testing.T) {
	ctx := context.Background()
	h := New()
	var seen []string
	h.AfterStart(func(_ context.Context, p adapter.StartTurn, runID string) error {
		seen = append(seen, p.IdempotencyKey+"="+runID)
		return fmt.Errorf("connection closed: %w", adapter.ErrMaybeStarted)
	})
	id, err := h.StartTurn(ctx, adapter.StartTurn{IdempotencyKey: "k"})
	if id != "" || !errors.Is(err, adapter.ErrMaybeStarted) {
		t.Fatalf("a lost answer: %q, %v", id, err)
	}
	if o := read(t, h, "fr_1"); o.State != adapter.StateRunning {
		t.Errorf("the turn behind a lost answer: %+v", o)
	}
	h.AfterStart(nil)
	if id := start(t, h, "k"); id != "fr_1" {
		t.Errorf("the resend: %q", id)
	}
	if !slices.Equal(seen, []string{"k=fr_1"}) {
		t.Errorf("hook saw %q", seen)
	}
}

func TestReadRunOutcome(t *testing.T) {
	h := New()
	id := start(t, h, "k")
	if o := read(t, h, id); o.State != adapter.StateRunning {
		t.Errorf("a started turn: %+v", o)
	}
	if o := read(t, h, "fr_9"); o.State != adapter.StateUnknown {
		t.Errorf("an unknown turn: %+v", o)
	}
	rt := &adapter.Runtime{Provider: "metered", Model: "m"}
	h.SetOutcome(id, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError, Error: "boom", Runtime: rt})
	rt.Provider = "changed"
	o := read(t, h, id)
	if o.Ending != adapter.EndingError || o.Error != "boom" || o.Runtime == nil || o.Runtime.Provider != "metered" {
		t.Errorf("a set outcome: %+v", o)
	}
	o.Runtime.Provider = "changed"
	if again := read(t, h, id); again.Runtime.Provider != "metered" {
		t.Error("a read outcome aliases the stored one")
	}
	// Forgetting a turn.
	h.SetOutcome(id, adapter.RunOutcome{State: adapter.StateUnknown})
	if o := read(t, h, id); o.State != adapter.StateUnknown {
		t.Errorf("a forgotten turn: %+v", o)
	}
}

func TestReadHooks(t *testing.T) {
	ctx := context.Background()
	h := New()
	start(t, h, "k")
	var order []string
	h.BeforeRead(func(_ context.Context, runID string) error {
		order = append(order, "before "+runID)
		if runID == "fr_bad" {
			return errors.New("read failed")
		}
		return nil
	})
	if _, err := h.ReadRunOutcome(ctx, "fr_bad"); err == nil || err.Error() != "read failed" {
		t.Errorf("BeforeRead error: %v", err)
	}
	if o := read(t, h, "fr_1"); o.State != adapter.StateRunning {
		t.Errorf("after BeforeRead: %+v", o)
	}
	known := New()
	known.SetOutcome("fr_1", adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK, Runtime: &adapter.Runtime{Provider: "p"}})
	h.OnRead(func(ctx context.Context, runID string) (adapter.RunOutcome, error) {
		order = append(order, "read "+runID)
		return known.ReadRunOutcome(ctx, runID)
	})
	if o := read(t, h, "fr_1"); o.State != adapter.StateEnded || o.Runtime.Provider != "p" {
		t.Errorf("OnRead answer: %+v", o)
	}
	if want := []string{"before fr_bad", "before fr_1", "before fr_1", "read fr_1"}; !slices.Equal(order, want) {
		t.Errorf("order %q", order)
	}
	h.OnRead(nil)
	h.BeforeRead(nil)
	if o := read(t, h, "fr_1"); o.State != adapter.StateRunning {
		t.Errorf("hooks removed: %+v", o)
	}
}

func TestAdopt(t *testing.T) {
	h := New()
	h.Adopt("r:draft:1", "fr_5")
	if o := read(t, h, "fr_5"); o.State != adapter.StateRunning {
		t.Errorf("an adopted turn: %+v", o)
	}
	if got := start(t, h, "r:draft:1"); got != "fr_5" {
		t.Errorf("a resend under the adopted key: %q", got)
	}
	if got := start(t, h, "r:draft:2"); got != "fr_6" {
		t.Errorf("the next id: %q", got)
	}
	// An id below the counter, or not the fake's own, moves nothing.
	h.Adopt("a", "fr_2")
	h.Adopt("b", "oc_99")
	h.Adopt("c", "fr_x1")
	h.Adopt("d", "fr_")
	h.Adopt("e", "fr_99999999999999999999999")
	if got := start(t, h, "r:draft:3"); got != "fr_7" {
		t.Errorf("after foreign ids: %q", got)
	}
	if got := start(t, h, "b"); got != "oc_99" {
		t.Errorf("a foreign adopted id: %q", got)
	}
}

func TestAbortAndRecords(t *testing.T) {
	ctx := context.Background()
	h := New()
	if ok, err := h.AbortTurn(ctx, "fr_1"); !ok || err != nil {
		t.Errorf("abort: %v %v", ok, err)
	}
	calls := 0
	h.OnAbort(func(context.Context, string) (bool, error) {
		calls++
		if calls == 1 {
			return false, nil
		}
		return false, fmt.Errorf("abort failed %d", calls)
	})
	if ok, err := h.AbortTurn(ctx, "fr_2"); ok || err != nil {
		t.Errorf("a declined abort: %v %v", ok, err)
	}
	if _, err := h.AbortTurn(ctx, "fr_3"); err == nil || err.Error() != "abort failed 2" {
		t.Errorf("a failed abort: %v", err)
	}
	if got := h.Aborted(); !slices.Equal(got, []string{"fr_1", "fr_2", "fr_3"}) {
		t.Errorf("aborted %q", got)
	}

	if err := h.OpenSession(ctx, "drafter", "run:r:drafter"); err != nil {
		t.Fatal(err)
	}
	if err := h.Deliver(ctx, "run:r:drafter", "a reminder"); err != nil {
		t.Fatal(err)
	}
	if got := h.Opened(); len(got) != 1 || got[0] != (Session{Agent: "drafter", Key: "run:r:drafter"}) {
		t.Errorf("opened %+v", got)
	}
	if got := h.Delivered(); len(got) != 1 || got[0] != (Delivery{SessionKey: "run:r:drafter", Message: "a reminder"}) {
		t.Errorf("delivered %+v", got)
	}
}

func TestRespond(t *testing.T) {
	ctx := context.Background()
	h := New()
	id := start(t, h, "k1")
	if err := h.Respond(ctx, id, "too early"); err == nil || err.Error() != "turn "+id+" is not waiting on a person" {
		t.Errorf("a running turn: %v", err)
	}
	h.SetOutcome(id, adapter.RunOutcome{State: adapter.StateInputRequired, Question: "Which branch?"})
	if o := read(t, h, id); o.State != adapter.StateInputRequired || o.Question != "Which branch?" {
		t.Errorf("waiting = %+v", o)
	}
	if err := h.Respond(ctx, id, "main"); err != nil {
		t.Fatal(err)
	}
	if o := read(t, h, id); o.State != adapter.StateRunning || o.Question != "" {
		t.Errorf("answered = %+v", o)
	}
	h.SetOutcome(id, adapter.RunOutcome{State: adapter.StateInputRequired, Question: "Again?"})
	h.OnRespond(func(context.Context, string, string) error { return errors.New("the answer was lost") })
	if err := h.Respond(ctx, id, "yes"); err == nil || err.Error() != "the answer was lost" {
		t.Errorf("hooked: %v", err)
	}
	if o := read(t, h, id); o.State != adapter.StateInputRequired {
		t.Errorf("a refused answer resumed the turn: %+v", o)
	}
	want := []Answer{{RunID: id, Text: "too early"}, {RunID: id, Text: "main"}, {RunID: id, Text: "yes"}}
	if got := h.Answers(); !slices.Equal(got, want) {
		t.Errorf("answers %+v", got)
	}
}

func TestRecordsAreCopies(t *testing.T) {
	h := New()
	tools := []string{"stage_complete", "stage_progress"}
	var hooked adapter.StartTurn
	h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
		hooked = p
		return nil
	})
	if _, err := h.StartTurn(context.Background(), adapter.StartTurn{IdempotencyKey: "k", Tools: tools}); err != nil {
		t.Fatal(err)
	}
	tools[0] = "changed"
	hooked.Tools[1] = "changed"
	calls := h.Calls()
	calls[0].Tools[0] = "changed too"
	if got := h.Calls()[0].Tools; !slices.Equal(got, []string{"stage_complete", "stage_progress"}) {
		t.Errorf("recorded tools %q", got)
	}
	h.Aborted()
	opened := h.Opened()
	if opened != nil {
		t.Errorf("no sessions: %v", opened)
	}
}

// TestConcurrentUse runs every call at once under the race detector, with a
// hook that blocks without looking at its ctx: the harness's lock is not
// held while a hook runs.
func TestConcurrentUse(t *testing.T) {
	ctx := context.Background()
	h := New()
	release := make(chan struct{})
	h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
		if p.IdempotencyKey == "blocked" {
			<-release
		}
		return nil
	})
	done := make(chan string)
	go func() {
		id, _ := h.StartTurn(ctx, adapter.StartTurn{IdempotencyKey: "blocked"})
		done <- id
	}()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			key := fmt.Sprintf("k%d", i%5)
			id, err := h.StartTurn(ctx, adapter.StartTurn{IdempotencyKey: key})
			if err != nil {
				t.Error(err)
			}
			h.SetOutcome(id, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
			if _, err := h.ReadRunOutcome(ctx, id); err != nil {
				t.Error(err)
			}
			if _, err := h.AbortTurn(ctx, id); err != nil {
				t.Error(err)
			}
			_, _ = h.Capabilities(ctx)
			_ = h.OpenSession(ctx, "a", key)
			_ = h.Deliver(ctx, key, "m")
			h.Adopt(key, id)
			_ = h.Calls()
		})
	}
	wg.Wait()
	close(release)
	if id := <-done; id != "fr_6" {
		t.Errorf("the blocked turn got %q", id)
	}
	if got := len(h.Calls()); got != 21 {
		t.Errorf("%d calls", got)
	}
}
