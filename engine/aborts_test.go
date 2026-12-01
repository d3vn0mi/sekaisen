package engine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
)

// An attempt whose deadline passes with its turn in flight times out on the
// turns pass and the turn is aborted.
func TestTimeoutAborts(t *testing.T) {
	t.Run("the deadline ends the attempt and keeps the token's hash", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", ""), nil)
		id := r.start(t, "loop", nil)
		r.tick(t)
		if live := r.live(t, id); !live.DeadlineAt.Equal(t0.Add(30 * time.Minute)) {
			t.Fatalf("deadline %v", live.DeadlineAt)
		}
		r.h.SetOutcome("fr_1", ok)
		r.advance(t, 30*time.Minute)
		r.tick(t)
		row := r.rows(t, id)[0]
		if row.State != store.StateFailed || row.Ending != store.EndingTimeout || row.TokenHash == "" || row.AbortRunID != "" {
			t.Errorf("row: %+v", row)
		}
		if got := r.h.Aborted(); !reflect.DeepEqual(got, []string{"fr_1"}) {
			t.Errorf("aborted %q", got)
		}
		// timeout is not retried here: the failed end.
		if run := r.run(t, id); run.Status != store.RunFailed || count(r.events(t, id), "timeout") != 1 {
			t.Errorf("run %+v, events %q", run, r.events(t, id))
		}
		if got := detailOf(t, r, id, "timeout"); got != `{"deadlineAt":1767324845000,"adapterRunId":"fr_1","exhausted":true,"next":"failed"}` {
			t.Errorf("timeout %s", got)
		}
		want := []string{`abort_requested engine {"adapterRunId":"fr_1"}`, `abort_settled engine {"adapterRunId":"fr_1","aborted":true}`}
		if got := aborts(t, r, id); !reflect.DeepEqual(got, want) {
			t.Errorf("aborts %q", got)
		}
	})

	t.Run("without the capabilities the attempt still times out; the abort waits for them", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", ""), nil)
		id := r.start(t, "loop", nil)
		r.tick(t)
		h := fakeharness.New()
		var ready atomic.Bool
		h.OnCapabilities(func(context.Context) error {
			if !ready.Load() {
				return errors.New("not ready")
			}
			return nil
		})
		e := r.engine(t, h)
		r.advance(t, 30*time.Minute)
		if err := e.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := r.errs.got(); !reflect.DeepEqual(got, []string{"not ready"}) {
			t.Errorf("reported %q", got)
		}
		if row := r.rows(t, id)[0]; row.State != store.StateFailed || row.Ending != store.EndingTimeout || row.AbortRunID != "fr_1" {
			t.Errorf("row: %+v", row)
		}
		if got := h.Aborted(); len(got) != 0 {
			t.Errorf("aborted %q", got)
		}
		ready.Store(true)
		if err := e.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := h.Aborted(); !reflect.DeepEqual(got, []string{"fr_1"}) {
			t.Errorf("aborted %q", got)
		}
	})

	t.Run("a retry gets a fresh deadline, and no abort when the harness cannot", func(t *testing.T) {
		r := newRig(t, loopSrc("loop", "", "    retry: { max: 1, on: [timeout] }\n"), nil)
		caps := fakeharness.DefaultCapabilities()
		caps.CanAbort = false
		r.h.SetCapabilities(caps)
		id := r.start(t, "loop", nil)
		r.tick(t)
		r.advance(t, 30*time.Minute)
		r.tick(t)
		if got := r.h.Aborted(); len(got) != 0 {
			t.Errorf("aborted %q", got)
		}
		rows := r.rows(t, id)
		if len(rows) != 2 || rows[1].RetryIndex != 1 || rows[1].State != store.StateWorking ||
			!rows[1].DeadlineAt.Equal(t0.Add(60*time.Minute)) {
			t.Errorf("rows: %+v", rows)
		}
		if got := aborts(t, r, id); len(got) != 2 ||
			got[1] != `abort_settled engine {"adapterRunId":"fr_1","aborted":false,"reason":"the harness cannot abort turns"}` {
			t.Errorf("aborts %q", got)
		}
	})
}

// A capabilities error the harness answers with is reported clipped.
func TestCapabilitiesErrorClipped(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	long := strings.Repeat("x", 1<<20)
	r.h.OnCapabilities(func(context.Context) error { return errors.New(long) })
	r.tick(t)
	got := r.errs.got()
	if len(got) != 1 {
		t.Fatalf("%d reports", len(got))
	}
	if got[0] != strings.Repeat("x", maxErrorUnits)+"…" {
		t.Errorf("a report of %d bytes", len(got[0]))
	}
}
