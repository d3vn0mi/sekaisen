package engine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

func runIDs(runs []store.Run) []string {
	out := make([]string, len(runs))
	for i, r := range runs {
		out[i] = r.ID
	}
	return out
}

func TestRunsFilter(t *testing.T) {
	r := newRig(t, cancellableSrc("draft", "undo"), nil)
	r.addPipeline(t, strings.Replace(cancellableSrc("draft", "undo"), "id: flow", "id: other", 1))
	a := r.start(t, "flow", nil)
	r.advance(t, time.Second)
	b := r.start(t, "flow", nil)
	r.advance(t, time.Second)
	c := r.start(t, "other", nil)
	r.advance(t, time.Second)
	cancel(t, r.e, a, "operator")
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		f    store.RunFilter
		want []string
	}{
		{"newest first", store.RunFilter{Recent: true, Limit: 10}, []string{a, c, b}},
		{"limit", store.RunFilter{Recent: true, Limit: 2}, []string{a, c}},
		{"status", store.RunFilter{Status: []store.RunStatus{store.RunCanceled}, Limit: 10}, []string{a}},
		{"pipeline", store.RunFilter{PipelineID: "flow", Recent: true, Limit: 10}, []string{a, b}},
		{"both", store.RunFilter{PipelineID: "other", Status: []store.RunStatus{store.RunWorking}, Limit: 10}, []string{c}},
		{"none", store.RunFilter{PipelineID: "nope", Limit: 10}, []string{}},
	} {
		runs, err := r.e.Runs(ctx, tc.f)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := runIDs(runs); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}

	if _, err := r.e.Runs(ctx, store.RunFilter{}); !errors.Is(err, ErrInvalid) || err.Error() != "runs needs a limit of at least 1" {
		t.Errorf("no limit: %v", err)
	}
	if _, err := r.e.Runs(ctx, store.RunFilter{Status: []store.RunStatus{"done"}, Limit: 1}); !errors.Is(err, ErrInvalid) ||
		err.Error() != `unknown run status "done"; one of working, input_required, completed, failed, canceled` {
		t.Errorf("bad status: %v", err)
	}
}

func TestCancelWithReason(t *testing.T) {
	r := newRig(t, cancellableSrc("draft", "failed"), nil)
	id := r.start(t, "flow", nil)
	reason := strings.Repeat("r", maxCancelReasonBytes-len("the client withdrew")) + "the client withdrew"
	if err := r.e.CancelWith(context.Background(), id, "operator", CancelOptions{Reason: reason}); err != nil {
		t.Fatal(err)
	}
	if got := r.find(t, id, "run_canceled"); got != `working>canceled operator  {"stage":"draft","reason":"`+reason+`"}` {
		t.Errorf("run: %s", got)
	}
	// The reason is the run's, not the stage run's.
	if got := r.find(t, id, "stage_canceled"); got != `submitted>canceled operator  {}` {
		t.Errorf("stage: %s", got)
	}
}

func TestCancelReasonTooLong(t *testing.T) {
	r := newRig(t, cancellableSrc("draft", "failed"), nil)
	id := r.start(t, "flow", nil)
	err := r.e.CancelWith(context.Background(), id, "operator", CancelOptions{Reason: strings.Repeat("é", maxCancelReasonBytes/2+1)})
	if !errors.Is(err, ErrInvalid) || err.Error() != "cancel reason is larger than 4096 bytes; shorten it" {
		t.Errorf("too long: %v", err)
	}
	if r.run(t, id).Status != store.RunWorking {
		t.Errorf("run: %+v", r.run(t, id))
	}
	// Who canceled is checked first.
	if err := r.e.CancelWith(context.Background(), id, "", CancelOptions{Reason: strings.Repeat("x", 5000)}); err == nil ||
		err.Error() != "cancel needs who canceled the run" {
		t.Errorf("no actor: %v", err)
	}
}

// Cancel, and CancelWith with no reason, write the transitions they wrote
// before a reason could be given.
func TestCancelUnchangedLog(t *testing.T) {
	logOf := func(cancel func(e *Engine, id string) error) []string {
		r := newRig(t, cancellableSrc("draft", "failed"), nil)
		id := r.start(t, "flow", nil)
		if err := cancel(r.e, id); err != nil {
			t.Fatal(err)
		}
		return []string{r.find(t, id, "stage_canceled"), r.find(t, id, "run_canceled"), lastLog(t, r.st, id)}
	}
	want := []string{
		`submitted>canceled operator  {}`,
		`working>canceled operator  {"stage":"draft"}`,
		`cancel_action_skipped canceled>canceled operator {"stage":"failed","reason":"onCancel does not name an action"}`,
	}
	plain := logOf(func(e *Engine, id string) error { return e.Cancel(context.Background(), id, "operator") })
	if !reflect.DeepEqual(plain, want) {
		t.Errorf("Cancel: %q", plain)
	}
	empty := logOf(func(e *Engine, id string) error {
		return e.CancelWith(context.Background(), id, "operator", CancelOptions{})
	})
	if !reflect.DeepEqual(empty, want) {
		t.Errorf("CancelWith: %q", empty)
	}
}

// Wake makes Run tick at once, without waiting for the interval: a run
// started between ticks has its first stage dispatched.
func TestWakeTicksAtOnce(t *testing.T) {
	r := newRig(t, cancellableSrc("draft", "undo"), nil, func(o *Options) { o.TickInterval = time.Hour })
	var reads atomic.Int32
	r.h.OnCapabilities(func(context.Context) error { reads.Add(1); return nil })
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.e.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	for deadline := time.Now().Add(5 * time.Second); reads.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("Run never ticked")
		}
	}
	r.tick(t) // Run's first pass is over; it waits on the hour

	r.start(t, "flow", nil)
	r.e.Wake()
	r.e.Wake() // a second wake while one is pending is dropped
	for deadline := time.Now().Add(5 * time.Second); len(r.h.Calls()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the run was not dispatched")
		}
	}

	// Without a Run loop, Wake does nothing and never blocks.
	idle := newRig(t, cancellableSrc("draft", "undo"), nil)
	for range 3 {
		idle.e.Wake()
	}
}

func TestLastTick(t *testing.T) {
	r := newRig(t, cancellableSrc("draft", "undo"), nil)
	if got := r.e.LastTick(); !got.IsZero() {
		t.Fatalf("before any pass: %v, want zero", got)
	}
	r.tick(t)
	if got := r.e.LastTick(); !got.Equal(t0) {
		t.Fatalf("after the first pass: %v, want %v", got, t0)
	}
	r.advance(t, time.Minute)
	r.tick(t)
	if got := r.e.LastTick(); !got.Equal(t0.Add(time.Minute)) {
		t.Fatalf("after the second pass: %v, want %v", got, t0.Add(time.Minute))
	}

	// A pass that fails still ends, and is still the last one.
	r.advance(t, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = r.e.Tick(ctx) // its error is ctx's; only the time matters here
	if got := r.e.LastTick(); !got.Equal(t0.Add(2 * time.Minute)) {
		t.Fatalf("after a pass cut short: %v, want %v", got, t0.Add(2*time.Minute))
	}

	// A completion-only engine makes no pass.
	idle, err := New(Options{Store: r.st, Definitions: r.src, CompletionOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = idle.Tick(context.Background()) // nothing to do
	if got := idle.LastTick(); !got.IsZero() {
		t.Fatalf("completion-only: %v, want zero", got)
	}
}

func TestTickAge(t *testing.T) {
	r := newRig(t, cancellableSrc("draft", "undo"), nil)
	if age, ok := r.e.TickAge(); ok || age != 0 {
		t.Fatalf("before any pass: %v, %v", age, ok)
	}
	r.tick(t)
	// The engine's clock stands still; the age is wall time.
	r.advance(t, time.Hour)
	time.Sleep(20 * time.Millisecond)
	age, ok := r.e.TickAge()
	if !ok || age < 20*time.Millisecond || age > time.Minute {
		t.Fatalf("after a pass: %v, %v", age, ok)
	}
}
