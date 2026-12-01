package engine

import (
	"context"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/store"
)

// Two engines on one store, as several engine processes share one
// database: each must leave the other's work standing.

// Engine B ticks while engine A's StartTurn is in flight, so both dispatch
// the same stage run under the same turn key and the harness hands both
// the same turn. B records it first; A's record finds it already recorded
// and leaves it: the turn is not aborted and no retry or turn is spent.
func TestDispatchTwoEngines(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	b := r.engine(t, r.h)
	var once atomic.Bool
	r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
		if once.CompareAndSwap(false, true) {
			if err := b.Tick(context.Background()); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	id := r.start(t, "draft", map[string]any{"topic": "x"})
	r.tick(t)
	if got := r.h.Aborted(); len(got) > 0 {
		t.Errorf("the live turn was aborted: %v (events %v)", got, r.events(t, id))
	}
	if got, want := r.events(t, id), []string{"run_created", "stage_submitted", "turn_started"}; !reflect.DeepEqual(got, want) {
		t.Errorf("events %v, want %v", got, want)
	}
	rows := r.rows(t, id)
	if len(rows) != 1 {
		t.Fatalf("rows: %+v", rows)
	}
	if sr := rows[0]; sr.State != store.StateWorking || sr.AdapterRunID != "fr_1" || sr.TurnsUsed != 1 ||
		sr.DispatchSeq != 1 || sr.AbortRunID != "" {
		t.Errorf("row: %+v", sr)
	}
	if calls := r.h.Calls(); len(calls) != 2 || calls[0].IdempotencyKey != calls[1].IdempotencyKey {
		t.Errorf("calls: %+v", calls)
	}
	if errs := r.errs.got(); len(errs) != 0 {
		t.Errorf("reported: %q", errs)
	}

	// The agent completed the turn B recorded before A's record: the turn
	// is not counted twice.
	r = newRig(t, agentSrc(""), nil)
	b = r.engine(t, r.h)
	once.Store(false)
	r.h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
		if once.CompareAndSwap(false, true) {
			if err := b.Tick(context.Background()); err != nil {
				t.Error(err)
			}
			runID, _, _ := strings.Cut(p.IdempotencyKey, ":")
			sr := r.rows(t, runID)[0]
			edit(t, r.st, sr.ID, func(sr *store.StageRun) { sr.State, sr.Outcome = store.StateCompleted, "drafted" })
		}
		return nil
	})
	id = r.start(t, "draft", map[string]any{"topic": "x"})
	r.tick(t)
	if sr := r.rows(t, id)[0]; sr.State != store.StateCompleted || sr.TurnsUsed != 1 || sr.AbortRunID != "" || len(r.h.Aborted()) > 0 {
		t.Errorf("completed row: %+v, aborted %v", sr, r.h.Aborted())
	}

	// The turn B recorded ended and was continued: the row is submitted
	// again for its next turn, and A's record does not take the ended turn.
	r = newRig(t, agentSrc(""), nil)
	b = r.engine(t, r.h)
	once.Store(false)
	r.h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
		if once.CompareAndSwap(false, true) {
			if err := b.Tick(context.Background()); err != nil {
				t.Error(err)
			}
			runID, _, _ := strings.Cut(p.IdempotencyKey, ":")
			sr := r.rows(t, runID)[0]
			edit(t, r.st, sr.ID, func(sr *store.StageRun) { sr.State, sr.DispatchedAt = store.StateSubmitted, time.Time{} })
		}
		return nil
	})
	id = r.start(t, "draft", map[string]any{"topic": "x"})
	r.tick(t)
	if sr := r.rows(t, id)[0]; sr.State != store.StateSubmitted || sr.TurnsUsed != 1 || sr.AbortRunID != "" || len(r.h.Aborted()) > 0 {
		t.Errorf("continued row: %+v, aborted %v", sr, r.h.Aborted())
	}
}
