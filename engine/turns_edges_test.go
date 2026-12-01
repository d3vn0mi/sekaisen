package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/store"
)

// When more turns are in flight than one pass reads, the least recently
// observed are read first, so every one is read in turn.
func TestObservePaging(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	var (
		mu   sync.Mutex
		read []string
	)
	r.h.OnRead(func(_ context.Context, id string) (adapter.RunOutcome, error) {
		mu.Lock()
		defer mu.Unlock()
		read = append(read, id)
		return adapter.RunOutcome{State: adapter.StateRunning}, nil
	})
	var runs []string
	for i := range tickBatch + 1 {
		id := r.start(t, "loop", nil)
		r.dispatched(t, id, fmt.Sprintf("fr_%d", i+1))
		runs = append(runs, id)
	}
	last := fmt.Sprintf("fr_%d", tickBatch+1)
	r.tick(t)
	if len(read) != tickBatch || contains(read, last) {
		t.Fatalf("tick 1 read %d, the last among them: %v", len(read), contains(read, last))
	}
	if row := r.rows(t, runs[0])[0]; !row.ObservedAt.Equal(t0) {
		t.Errorf("not marked: %+v", row)
	}
	if row := r.rows(t, runs[tickBatch])[0]; !row.ObservedAt.IsZero() {
		t.Errorf("marked: %+v", row)
	}
	read = nil
	r.advance(t, time.Second)
	r.tick(t)
	if len(read) != tickBatch || !contains(read, last) || contains(read, fmt.Sprintf("fr_%d", tickBatch)) {
		t.Errorf("tick 2 read %d: %v", len(read), read)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// recordLost ends a working attempt as lost, and the retry policy applies;
// a stage run that moved on is left alone.
func TestRecordLost(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil)
	id := r.start(t, "loop", nil)
	r.tick(t)
	seen := r.live(t, id)
	lost := func(sr store.StageRun) {
		t.Helper()
		if err := r.e.commit(context.Background(), func(c *txc) error { return c.recordLost(sr) }); err != nil {
			t.Fatal(err)
		}
	}
	other := seen
	other.DispatchSeq++
	lost(other)
	if n := len(r.rows(t, id)); n != 1 {
		t.Fatalf("%d rows after another turn was lost", n)
	}
	lost(seen)
	rows := r.rows(t, id)
	if rows[0].State != store.StateFailed || rows[0].Ending != store.EndingLost || len(rows) != 2 {
		t.Errorf("rows: %+v", rows)
	}
	if got := r.find(t, id, "lost"); got != `working>failed engine  {"adapterRunId":"fr_1","retry":{"attempt":2}}` {
		t.Errorf("lost: %s", got)
	}
	lost(rows[0])
	if n := count(r.events(t, id), "lost"); n != 1 {
		t.Errorf("%d lost", n)
	}
}

// A tick whose ctx ends while a turn's end is read records nothing for it
// and returns ctx's error; the next tick records every end.
func TestTickCanceledMidPass(t *testing.T) {
	r := newRig(t, loopSrc("loop", "", ""), nil, func(o *Options) { o.Concurrency = 1 })
	a := r.start(t, "loop", nil)
	b := r.start(t, "loop", nil)
	r.tick(t)
	r.h.SetOutcome("fr_1", ok)
	r.h.SetOutcome("fr_2", ok)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.h.BeforeRead(func(context.Context, string) error { cancel(); return nil })
	before := [][]any{snap(t, r, a), snap(t, r, b)}
	if err := r.e.Tick(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("tick: %v", err)
	}
	if after := [][]any{snap(t, r, a), snap(t, r, b)}; !reflect.DeepEqual(before, after) {
		t.Errorf("the canceled tick wrote:\n%v\n%v", before, after)
	}
	r.h.BeforeRead(nil)
	r.tick(t)
	for _, id := range []string{a, b} {
		if first := r.rows(t, id)[0]; first.Ending != store.EndingNoResult {
			t.Errorf("first: %+v", first)
		}
	}
}

func snap(t *testing.T, r *rig, runID string) []any {
	t.Helper()
	run, srs, ts := snapshot(t, r.st, runID)
	return []any{run, srs, ts}
}

// A harness answering ended for a turn the stage run no longer has
// writes nothing.
func TestHarnessEdgeAnswersRead(t *testing.T) {
	for name, move := range map[string]func(sr *store.StageRun){
		"resent under a new key": func(sr *store.StageRun) { sr.DispatchSeq++; sr.AdapterRunID = "" },
		"its end already read":   func(sr *store.StageRun) { sr.DispatchedAt = time.Time{} },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, loopSrc("loop", "", ""), nil)
			id := r.start(t, "loop", nil)
			r.tick(t)
			r.h.OnRead(func(context.Context, string) (adapter.RunOutcome, error) {
				edit(t, r.st, r.live(t, id).ID, move)
				return adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError,
					Error: "You've hit your limit · resets 7pm"}, nil
			})
			before := r.events(t, id)
			r.tick(t)
			if got := r.events(t, id); len(got) != len(before) || len(limitsNow(t, r)) != 0 {
				t.Errorf("events %q, limits %+v", got, limitsNow(t, r))
			}
			if live := r.live(t, id); live.Ending != "" || live.State != store.StateWorking {
				t.Errorf("live: %+v", live)
			}
		})
	}
}

// A turn whose row changed between the listing and its mark (a progress
// note, a recorded wait) is still marked and read in that pass: the mark
// re-reads the row and stamps the fresh one.
func TestObserveMarkRereads(t *testing.T) {
	r, f := faultRig(t, agentSrc(""), nil)
	var changed string
	for i := range tickBatch + 1 {
		id := r.start(t, "draft", map[string]any{"topic": "x"})
		if i == 0 {
			r.dispatched(t, id, "fr_changed")
			changed = r.live(t, id).ID
		} else {
			r.dispatched(t, id, "fr_x")
		}
	}
	listed := readStageRun(t, r.st, changed)
	edit(t, r.st, changed, func(sr *store.StageRun) { sr.ProgressNote = "noted after the listing" })
	f.set(func(f *faultStore) { f.staleListed = map[string]store.StageRun{changed: listed} })
	var mu sync.Mutex
	var read []string
	r.h.BeforeRead(func(_ context.Context, runID string) error {
		mu.Lock()
		defer mu.Unlock()
		read = append(read, runID)
		return nil
	})
	r.tick(t)
	if sr := readStageRun(t, r.st, changed); !sr.ObservedAt.Equal(t0) || sr.ProgressNote != "noted after the listing" {
		t.Errorf("the changed row was not marked on its fresh copy: %+v", sr)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(read, "fr_changed") {
		t.Errorf("the changed row's turn was not read: %d reads", len(read))
	}
}
