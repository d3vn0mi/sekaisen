package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
)

// abortRig is a rig on the one-agent pipeline whose runs n turns fr_1, …
// are dispatched.
func abortRig(t *testing.T, n int) (*rig, []string) {
	t.Helper()
	r := newRig(t, cancellableSrc("draft", "undo"), undoing(nil))
	var runs []string
	for i := range n {
		id := r.start(t, "flow", nil)
		r.dispatched(t, id, fmt.Sprintf("fr_%d", i+1))
		runs = append(runs, id)
	}
	return r, runs
}

// blind is a harness whose capabilities cannot be read.
func blind() *fakeharness.Harness {
	h := fakeharness.New()
	h.OnCapabilities(func(context.Context) error { return errors.New("not ready") })
	return h
}

// aborts are the run's abort transitions as event, actor and detail.
func aborts(t *testing.T, r *rig, runID string) []string {
	t.Helper()
	_, _, ts := snapshot(t, r.st, runID)
	var out []string
	for _, tr := range ts {
		if strings.HasPrefix(tr.Event, "abort_") {
			out = append(out, tr.Event+" "+tr.Actor+" "+string(tr.Detail))
		}
	}
	return out
}

// An abort requested while the capabilities cannot be read waits in the
// store, survives a restart, and is asked once by the next engine's tick.
func TestAbortRequestSurvives(t *testing.T) {
	r, runs := abortRig(t, 1)
	id := runs[0]
	cancel(t, r.engine(t, blind()), id, "operator:a")
	if row := r.rows(t, id)[0]; row.State != store.StateCanceled || row.AbortRunID != "fr_1" ||
		row.AbortAttempts != 0 || !row.AbortNextAt.Equal(t0) {
		t.Fatalf("row: %+v", row)
	}
	h := fakeharness.New()
	e := r.engine(t, h)
	for range 2 {
		if err := e.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(h.Aborted(), []string{"fr_1"}) {
		t.Errorf("aborted %v", h.Aborted())
	}
	if row := r.rows(t, id)[0]; row.AbortRunID != "" || !row.AbortNextAt.IsZero() {
		t.Errorf("row: %+v", row)
	}
}

// noAbort is a harness that cannot abort turns at all.
type noAbort struct{ adapter.Harness }

func TestAbortAnswers(t *testing.T) {
	r, runs := abortRig(t, 1)
	cancel(t, r.e, runs[0], "operator:a")
	want := []string{
		`abort_requested operator:a {"adapterRunId":"fr_1"}`,
		`abort_settled engine {"adapterRunId":"fr_1","aborted":true}`,
	}
	if got := aborts(t, r, runs[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("aborts %q", got)
	}

	declined, runs := abortRig(t, 1)
	declined.h.OnAbort(func(context.Context, string) (bool, error) { return false, nil })
	cancel(t, declined.e, runs[0], "operator:a")
	if got := aborts(t, declined, runs[0]); got[1] != `abort_settled engine {"adapterRunId":"fr_1","aborted":false}` ||
		declined.rows(t, runs[0])[0].AbortRunID != "" {
		t.Errorf("declined: %q", got)
	}

	unable, runs := abortRig(t, 1)
	unable.h.SetCapabilities(adapter.Capabilities{CanAbort: false})
	cancel(t, unable.e, runs[0], "operator:a")
	const cannot = `abort_settled engine {"adapterRunId":"fr_1","aborted":false,"reason":"the harness cannot abort turns"}`
	if got := aborts(t, unable, runs[0]); got[1] != cannot || len(unable.h.Aborted()) != 0 {
		t.Errorf("unable: %q", got)
	}

	plain, runs := abortRig(t, 1)
	cancel(t, plain.engine(t, nil, func(o *Options) { o.Harness = noAbort{fakeharness.New()} }), runs[0], "operator:a")
	if got := aborts(t, plain, runs[0]); got[1] != cannot {
		t.Errorf("no aborter: %q", got)
	}
}

func TestAbortBackoff(t *testing.T) {
	var got []time.Duration
	for _, n := range []int{0, 1, 2, 3, 4, 5, 6, 7, 12} {
		got = append(got, abortBackoffAfter(n))
	}
	want := []time.Duration{1, 1, 2, 4, 8, 16, 30, 30, 30}
	for i := range want {
		want[i] *= time.Minute
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("backoff %v", got)
	}

	r, runs := abortRig(t, 1)
	id := runs[0]
	calls := 0
	r.h.OnAbort(func(context.Context, string) (bool, error) {
		calls++
		return false, fmt.Errorf("abort failed %d", calls)
	})
	cancel(t, r.e, id, "operator:a")
	if row := r.rows(t, id)[0]; calls != 1 || row.AbortRunID != "fr_1" || row.AbortAttempts != 1 || !row.AbortNextAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("calls %d, row %+v", calls, row)
	}
	r.tick(t) // not due yet
	at := t0
	for i, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		at = at.Add(wait)
		r.clock.Set(at.Add(-time.Millisecond))
		r.tick(t)
		if calls != i+1 {
			t.Fatalf("asked early: %d calls", calls)
		}
		r.clock.Set(at)
		r.tick(t)
		if row := r.rows(t, id)[0]; calls != i+2 || row.AbortAttempts != i+2 {
			t.Fatalf("calls %d, row %+v", calls, row)
		}
	}
	if row := r.rows(t, id)[0]; !row.AbortNextAt.Equal(at.Add(8 * time.Minute)) {
		t.Errorf("next at %v", row.AbortNextAt)
	}
	r.clock.Set(at.Add(8 * time.Minute))
	r.tick(t)
	if row := r.rows(t, id)[0]; calls != 5 || row.AbortRunID != "" || row.AbortAttempts != 5 || !row.AbortNextAt.IsZero() {
		t.Errorf("calls %d, row %+v", calls, row)
	}
	all := aborts(t, r, id)
	if last := all[len(all)-1]; last != `abort_abandoned engine {"adapterRunId":"fr_1","attempts":5,"error":"abort failed 5"}` {
		t.Errorf("last: %s", last)
	}
	var reported []string
	for _, m := range r.errs.got() {
		if strings.HasPrefix(m, "aborting turn fr_1: ") {
			reported = append(reported, strings.TrimPrefix(m, "aborting turn fr_1: "))
		}
	}
	if want := []string{"abort failed 1", "abort failed 2", "abort failed 3", "abort failed 4", "abort failed 5"}; !reflect.DeepEqual(reported, want) {
		t.Errorf("reported %q", reported)
	}
	r.advance(t, time.Hour)
	r.tick(t)
	if calls != 5 {
		t.Errorf("asked after giving up: %d", calls)
	}
}

// Aborts are asked after the tick's other work, and only while the pass's
// budget on the engine's clock lasts.
func TestAbortBudget(t *testing.T) {
	r, runs := abortRig(t, 3)
	for _, id := range runs {
		cancel(t, r.engine(t, blind()), id, "operator:a")
	}
	h := fakeharness.New()
	h.OnAbort(func(context.Context, string) (bool, error) {
		// Each abort takes eleven seconds: past the budget after the first.
		_ = r.clock.Advance(11 * time.Second)
		return true, nil
	})
	e := r.engine(t, h)
	for i := range 3 {
		if err := e.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := h.Aborted(); len(got) != i+1 || got[i] != fmt.Sprintf("fr_%d", i+1) {
			t.Errorf("tick %d aborted %v", i+1, got)
		}
	}
}

func TestFailingAbortDoesNotHoldOthers(t *testing.T) {
	r, runs := abortRig(t, 2)
	for _, id := range runs {
		cancel(t, r.engine(t, blind()), id, "operator:a")
	}
	h := fakeharness.New()
	h.OnAbort(func(_ context.Context, id string) (bool, error) {
		if id == "fr_1" {
			return false, errors.New("stuck")
		}
		return true, nil
	})
	e := r.engine(t, h)
	tick := func(want ...string) {
		t.Helper()
		if err := e.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := h.Aborted(); !reflect.DeepEqual(got, want) {
			t.Errorf("asked %v, want %v", got, want)
		}
	}
	tick("fr_1", "fr_2")
	if row := r.rows(t, runs[1])[0]; row.AbortRunID != "" {
		t.Errorf("fr_2 kept: %+v", row)
	}
	tick("fr_1", "fr_2") // fr_1 waits out its backoff
	r.advance(t, time.Minute)
	tick("fr_1", "fr_2", "fr_1")
}
