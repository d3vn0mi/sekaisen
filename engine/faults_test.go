package engine

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// faultStore wraps a store so a test can make a compare-and-set lose, as it
// would to another engine on the same database, or make a commit fail after
// the body succeeded.
type faultStore struct {
	store.Store

	mu           sync.Mutex
	loseStageRun bool
	loseRun      bool
	commitErr    error
	// countErr fails CountOutcome, a read a guard makes.
	countErr error
	// latestErr fails LatestCompleted, a read a brief makes.
	latestErr error
	// tamper changes a definition as it is read back.
	tamper func(d *store.Definition)
	// loseRuns and loseStageRuns make the next so many compare-and-sets
	// of a run or a stage run lose; loseStageRunID makes the next one of
	// that stage run lose.
	loseRuns, loseStageRuns int
	loseStageRunID          string
	// alwaysLoseStageRunID makes every compare-and-set of that stage run
	// lose, for as long as it is set.
	alwaysLoseStageRunID string
	// failStageRunID makes the next write of that stage run fail with
	// failStageRun, as a store error would.
	failStageRunID string
	failStageRun   error
	// stale rows are served once, on the next read of their id, in place
	// of the stored row: what a body reads before another transaction
	// commits, under READ COMMITTED.
	staleRuns      map[string]store.Run
	staleStageRuns map[string]store.StageRun
	staleGates     map[string]store.Gate
	// staleListed rows stand in a listing of stage runs, once, for the
	// stored row of their id: a listing taken before another transaction
	// committed.
	staleListed map[string]store.StageRun
	// lapsedListed is a stage run whose lease reads cleared in every
	// listing of the reserved and the dispatchable stage runs, while set:
	// listings taken before its holder renewed the lease.
	lapsedListed string
	// inFlightErr fails every listing of the stage runs with a turn in
	// flight, and dispatchableErr every listing of the dispatchable ones,
	// while set; listFailures counts the listings they failed.
	inFlightErr, dispatchableErr error
	listFailures                 int
	// lockErr fails every LockDispatch while set; locks counts the
	// transactions that took the dispatch lock, reserved the transactions
	// that listed the reserved stage runs after taking it, and pages the
	// pages of dispatchable stage runs listed after taking it.
	lockErr                error
	locks, reserved, pages int
	// heldStageRunID makes every claim of that stage run read as not
	// found, as when another transaction holds it, while set.
	heldStageRunID string
	// writes are the stage-run and gate writes of each committed
	// transaction that made any, in order, as "stage_run <id>" and
	// "gate <id>".
	writes [][]string
}

// serveStale is the stale row of id in rows, once.
func serveStale[T any](f *faultStore, rows map[string]T, id string) (T, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := rows[id]
	delete(rows, id)
	return row, ok
}

func (f *faultStore) set(fn func(f *faultStore)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *faultStore) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return f.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		ft := &faultTx{Tx: tx, f: f}
		if err := fn(ctx, ft); err != nil {
			return err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.commitErr == nil && len(ft.writes) > 0 {
			f.writes = append(f.writes, ft.writes)
		}
		return f.commitErr
	})
}

type faultTx struct {
	store.Tx
	f      *faultStore
	writes []string
	// locked is set once the transaction took the dispatch lock.
	locked bool
}

func (t *faultTx) PutGate(ctx context.Context, g store.Gate) error {
	t.writes = append(t.writes, "gate "+g.StageRunID)
	return t.Tx.PutGate(ctx, g)
}

// listErr is the error a listing fails with, counted, or nil.
func (f *faultStore) listErr(err *error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if *err != nil {
		f.listFailures++
	}
	return *err
}

func (t *faultTx) ListDispatchable(ctx context.Context, limit, offset int) ([]store.StageRun, error) {
	if err := t.f.listErr(&t.f.dispatchableErr); err != nil {
		return nil, err
	}
	if t.locked {
		t.f.mu.Lock()
		t.f.pages++
		t.f.mu.Unlock()
	}
	rows, err := t.Tx.ListDispatchable(ctx, limit, offset)
	return t.f.lapse(rows), err
}

// lapse is rows with the lease of lapsedListed cleared.
func (f *faultStore) lapse(rows []store.StageRun) []store.StageRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range rows {
		if rows[i].ID == f.lapsedListed {
			rows[i].ReservedUntil = time.Time{}
		}
	}
	return rows
}

func (t *faultTx) ClaimStageRun(ctx context.Context, id string) (store.StageRun, bool, error) {
	t.f.mu.Lock()
	held := t.f.heldStageRunID == id
	t.f.mu.Unlock()
	if held {
		return store.StageRun{}, false, nil
	}
	return t.Tx.ClaimStageRun(ctx, id)
}

func (t *faultTx) LockDispatch(ctx context.Context) error {
	t.f.mu.Lock()
	err := t.f.lockErr
	if err == nil {
		t.locked = true
		t.f.locks++
	}
	t.f.mu.Unlock()
	if err != nil {
		return err
	}
	return t.Tx.LockDispatch(ctx)
}

func (t *faultTx) ListReserved(ctx context.Context) ([]store.StageRun, error) {
	if t.locked {
		t.f.mu.Lock()
		t.f.reserved++
		t.f.mu.Unlock()
	}
	rows, err := t.Tx.ListReserved(ctx)
	return t.f.lapse(rows), err
}

func (t *faultTx) ListStageRuns(ctx context.Context, f store.StageRunFilter) ([]store.StageRun, error) {
	if f.InFlight {
		if err := t.f.listErr(&t.f.inFlightErr); err != nil {
			return nil, err
		}
	}
	rows, err := t.Tx.ListStageRuns(ctx, f)
	for i, sr := range rows {
		if old, ok := serveStale(t.f, t.f.staleListed, sr.ID); ok {
			rows[i] = old
		}
	}
	return rows, err
}

func (t *faultTx) UpdateStageRun(ctx context.Context, sr *store.StageRun) (bool, error) {
	t.f.mu.Lock()
	lose := t.f.loseStageRun || t.f.loseStageRuns > 0 || t.f.loseStageRunID == sr.ID || t.f.alwaysLoseStageRunID == sr.ID
	if t.f.loseStageRuns > 0 {
		t.f.loseStageRuns--
	}
	if t.f.loseStageRunID == sr.ID {
		t.f.loseStageRunID = ""
	}
	var fail error
	if t.f.failStageRunID == sr.ID {
		t.f.failStageRunID, fail = "", t.f.failStageRun
	}
	t.f.mu.Unlock()
	if fail != nil {
		return false, fail
	}
	if lose {
		return false, nil
	}
	t.writes = append(t.writes, "stage_run "+sr.ID)
	return t.Tx.UpdateStageRun(ctx, sr)
}

func (t *faultTx) UpdateRun(ctx context.Context, r *store.Run) (bool, error) {
	t.f.mu.Lock()
	lose := t.f.loseRun || t.f.loseRuns > 0
	if t.f.loseRuns > 0 {
		t.f.loseRuns--
	}
	t.f.mu.Unlock()
	if lose {
		return false, nil
	}
	return t.Tx.UpdateRun(ctx, r)
}

func (t *faultTx) Run(ctx context.Context, id string) (store.Run, bool, error) {
	if row, ok := serveStale(t.f, t.f.staleRuns, id); ok {
		return row, true, nil
	}
	return t.Tx.Run(ctx, id)
}

func (t *faultTx) StageRun(ctx context.Context, id string) (store.StageRun, bool, error) {
	if row, ok := serveStale(t.f, t.f.staleStageRuns, id); ok {
		return row, true, nil
	}
	return t.Tx.StageRun(ctx, id)
}

func (t *faultTx) Gate(ctx context.Context, stageRunID string) (store.Gate, bool, error) {
	if row, ok := serveStale(t.f, t.f.staleGates, stageRunID); ok {
		return row, true, nil
	}
	return t.Tx.Gate(ctx, stageRunID)
}

func (t *faultTx) CountOutcome(ctx context.Context, runID, stage, outcome string) (int, error) {
	t.f.mu.Lock()
	err := t.f.countErr
	t.f.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return t.Tx.CountOutcome(ctx, runID, stage, outcome)
}

func (t *faultTx) LatestCompleted(ctx context.Context, runID, stage string) (store.StageRun, bool, error) {
	t.f.mu.Lock()
	err := t.f.latestErr
	t.f.mu.Unlock()
	if err != nil {
		return store.StageRun{}, false, err
	}
	return t.Tx.LatestCompleted(ctx, runID, stage)
}

func (t *faultTx) Definition(ctx context.Context, pipelineID, hash string) (store.Definition, bool, error) {
	d, ok, err := t.Tx.Definition(ctx, pipelineID, hash)
	t.f.mu.Lock()
	tamper := t.f.tamper
	t.f.mu.Unlock()
	if ok && tamper != nil {
		tamper(&d)
	}
	return d, ok, err
}

// seed stores a working run with one submitted stage run.
func seed(t *testing.T, st store.Store) (store.Run, store.StageRun) {
	t.Helper()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var run store.Run
	var sr store.StageRun
	err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		run, err = tx.InsertRun(ctx, store.Run{
			ID: "r_1", PipelineID: "demo", DefHash: "h", Status: store.RunWorking,
			CurrentStage: "draft", CreatedAt: at, UpdatedAt: at,
		})
		if err != nil {
			return err
		}
		sr, err = tx.InsertStageRun(ctx, store.StageRun{
			ID: "s_1", RunID: run.ID, Stage: "draft", Attempt: 1, Visit: 1,
			State: store.StateSubmitted, CreatedAt: at,
		}, store.InsertOptions{})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return run, sr
}

// snapshot reads every stage run and transition of the run.
func snapshot(t *testing.T, st store.Store, runID string) (store.Run, []store.StageRun, []store.Transition) {
	t.Helper()
	var run store.Run
	var srs []store.StageRun
	var ts []store.Transition
	err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		if run, _, err = tx.Run(ctx, runID); err != nil {
			return err
		}
		if srs, err = tx.ListStageRuns(ctx, store.StageRunFilter{RunID: runID, Limit: 100}); err != nil {
			return err
		}
		ts, err = tx.Transitions(ctx, runID, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return run, srs, ts
}

// recorder collects the events an engine delivers.
type recorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *recorder) add(ev Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *recorder) got() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event(nil), r.events...)
}

// TestConflictRollsBack makes a compare-and-set lose inside a body, which
// memstore never does by itself: the body's earlier writes are rolled back,
// no event is delivered, and the same body run again succeeds.
func TestConflictRollsBack(t *testing.T) {
	fs := &faultStore{Store: memstore.New()}
	run, sr := seed(t, fs)
	e := testEngine(t, fs)
	var rec recorder
	e.Subscribe(rec.add)

	stageBody := func(c *txc) error {
		row, _, err := c.tx.StageRun(c.ctx, sr.ID)
		if err != nil {
			return err
		}
		if err := c.appendTransition(store.Transition{
			RunID: run.ID, StageRunID: row.ID, From: string(row.State), To: "working", Event: "turn_started",
		}, nil); err != nil {
			return err
		}
		row.TurnsUsed = 1
		return c.move(&row, store.StateWorking)
	}
	runBody := func(c *txc) error {
		r, _, err := c.tx.Run(c.ctx, run.ID)
		if err != nil {
			return err
		}
		if err := c.appendTransition(store.Transition{RunID: r.ID, From: "working", To: "failed", Event: "run_ended"}, nil); err != nil {
			return err
		}
		r.Status = store.RunFailed
		return c.updateRun(&r)
	}
	commitFails := errors.New("the commit failed")

	cases := []struct {
		name  string
		fault func(f *faultStore)
		body  func(c *txc) error
		want  error
	}{
		{"a stage run's compare-and-set", func(f *faultStore) { f.loseStageRun = true }, stageBody, store.ErrConflict},
		{"a run's compare-and-set", func(f *faultStore) { f.loseRun = true }, runBody, store.ErrConflict},
		{"the commit", func(f *faultStore) { f.commitErr = commitFails }, stageBody, commitFails},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs.set(tc.fault)
			err := e.commit(context.Background(), tc.body)
			fs.set(func(f *faultStore) { f.loseStageRun, f.loseRun, f.commitErr = false, false, nil })
			if !errors.Is(err, tc.want) {
				t.Fatalf("commit = %v, want %v", err, tc.want)
			}
			gotRun, srs, ts := snapshot(t, fs, run.ID)
			if !reflect.DeepEqual(gotRun, run) || len(srs) != 1 || !reflect.DeepEqual(srs[0], sr) || len(ts) != 0 {
				t.Fatalf("a partial write survived: run %+v, stage runs %+v, transitions %+v", gotRun, srs, ts)
			}
			if ev := rec.got(); len(ev) != 0 {
				t.Fatalf("events were delivered for a rolled-back body: %+v", ev)
			}
		})
	}

	// The next pass reads again and goes through.
	if err := e.commit(context.Background(), stageBody); err != nil {
		t.Fatal(err)
	}
	_, srs, ts := snapshot(t, fs, run.ID)
	if srs[0].State != store.StateWorking || srs[0].TurnsUsed != 1 || srs[0].Version != 2 || len(ts) != 1 {
		t.Fatalf("after recovery: stage run %+v, transitions %+v", srs[0], ts)
	}
	want := StageChanged{RunID: run.ID, StageRunID: sr.ID, Stage: "draft", From: store.StateSubmitted, To: store.StateWorking}
	if ev := rec.got(); len(ev) != 1 || ev[0] != want {
		t.Fatalf("events = %+v, want [%+v]", ev, want)
	}
}
