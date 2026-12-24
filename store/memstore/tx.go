package memstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

// Tx is one transaction of a Store. It is valid only inside the body InTx
// runs; afterwards every method returns store.ErrTxDone.
type Tx struct {
	st   *state
	undo undoLog
	done atomic.Bool
}

var _ store.Tx = (*Tx)(nil)

var (
	errLimit  = errors.New("memstore: limit must be a positive integer")
	errOffset = errors.New("memstore: offset must be a non-negative integer")
)

// live is the error of a call on the transaction: store.ErrTxDone once its
// InTx has returned.
func (tx *Tx) live() error {
	if tx.done.Load() {
		return store.ErrTxDone
	}
	return nil
}

// PutDefinition records a definition version; one already stored is left as
// it is.
func (tx *Tx) PutDefinition(_ context.Context, d store.Definition) error {
	if err := tx.live(); err != nil {
		return err
	}
	k := defKey{d.PipelineID, d.Hash}
	if _, ok := tx.st.defs[k]; ok {
		return nil
	}
	tx.putDefinition(k, copyDefinition(d))
	return nil
}

// Definition reads a definition version.
func (tx *Tx) Definition(_ context.Context, pipelineID, hash string) (store.Definition, bool, error) {
	if err := tx.live(); err != nil {
		return store.Definition{}, false, err
	}
	d, ok := tx.st.defs[defKey{pipelineID, hash}]
	if !ok {
		return store.Definition{}, false, nil
	}
	return copyDefinition(d), true, nil
}

// checkLength refuses an id longer than store.MaxIDBytes, naming its
// length, as every store does.
func checkLength(what, s string) error {
	if len(s) > store.MaxIDBytes {
		return fmt.Errorf("memstore: %s of %d bytes is longer than the %d allowed", what, len(s), store.MaxIDBytes)
	}
	return nil
}

// InsertRun stores a new run with Version 1.
func (tx *Tx) InsertRun(_ context.Context, r store.Run) (store.Run, error) {
	if err := tx.live(); err != nil {
		return store.Run{}, err
	}
	if err := checkLength("run id", r.ID); err != nil {
		return store.Run{}, err
	}
	if _, ok := tx.st.runIdx[r.ID]; ok {
		return store.Run{}, fmt.Errorf("%w: run %q", store.ErrDuplicate, r.ID)
	}
	r = copyRun(r)
	r.Version = 1
	tx.appendRun(r)
	return copyRun(r), nil
}

// Run reads a run.
func (tx *Tx) Run(_ context.Context, id string) (store.Run, bool, error) {
	if err := tx.live(); err != nil {
		return store.Run{}, false, err
	}
	i, ok := tx.st.runIdx[id]
	if !ok {
		return store.Run{}, false, nil
	}
	return copyRun(tx.st.runs[i]), true, nil
}

// ListRuns lists runs in queue order, or in recent order with f.Recent.
func (tx *Tx) ListRuns(_ context.Context, f store.RunFilter) ([]store.Run, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	if f.Limit < 1 {
		return nil, errLimit
	}
	var out []store.Run
	for _, r := range tx.st.runs {
		if len(f.Status) > 0 && !slices.Contains(f.Status, r.Status) {
			continue
		}
		if f.PipelineID != "" && r.PipelineID != f.PipelineID {
			continue
		}
		out = append(out, r)
	}
	if f.Recent {
		slices.SortFunc(out, func(a, b store.Run) int {
			if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
				return c
			}
			if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
				return c
			}
			return strings.Compare(b.ID, a.ID)
		})
	} else {
		slices.SortFunc(out, compareQueue)
	}
	out = out[:min(len(out), f.Limit)]
	for i := range out {
		out[i] = copyRun(out[i])
	}
	return out, nil
}

// compareQueue is the queue order of runs: Priority descending, CreatedAt,
// ID.
func compareQueue(a, b store.Run) int {
	if c := cmp.Compare(b.Priority, a.Priority); c != 0 {
		return c
	}
	if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

// UpdateRun writes the whole run when its stored version is r.Version.
func (tx *Tx) UpdateRun(_ context.Context, r *store.Run) (bool, error) {
	if err := tx.live(); err != nil {
		return false, err
	}
	i, ok := tx.st.runIdx[r.ID]
	if !ok {
		return false, nil
	}
	old := tx.st.runs[i]
	if r.PipelineID != old.PipelineID || r.DefHash != old.DefHash || !r.CreatedAt.Equal(old.CreatedAt) {
		return false, fmt.Errorf("%w: run %q", store.ErrImmutable, r.ID)
	}
	if r.Version != old.Version {
		return false, nil
	}
	next := copyRun(*r)
	next.Version++
	tx.setRun(i, next)
	r.Version = next.Version
	return true, nil
}

// InsertStageRun stores a new stage run, keyed by attempt or as the run's
// cancel action, with Version 1 and the next InsertSeq.
func (tx *Tx) InsertStageRun(_ context.Context, sr store.StageRun, o store.InsertOptions) (store.StageRun, error) {
	if err := tx.live(); err != nil {
		return store.StageRun{}, err
	}
	if err := checkLength("stage-run id", sr.ID); err != nil {
		return store.StageRun{}, err
	}
	if err := checkLength("run id", sr.RunID); err != nil {
		return store.StageRun{}, err
	}
	key := sr.RunID + ":cancel"
	if !o.CancelAction {
		key = sr.RunID + ":" + sr.Stage + ":" + strconv.Itoa(sr.Attempt)
	}
	if _, ok := tx.st.stageIdx[sr.ID]; ok {
		return store.StageRun{}, fmt.Errorf("%w: stage run %q", store.ErrDuplicate, sr.ID)
	}
	if tx.st.keys[key] {
		return store.StageRun{}, fmt.Errorf("%w: idempotency key %q", store.ErrDuplicate, key)
	}
	sr = copyStageRun(sr)
	sr.IdempotencyKey = key
	sr.Version = 1
	sr.InsertSeq = int64(len(tx.st.stageRuns) + 1)
	tx.appendStageRun(sr)
	return copyStageRun(sr), nil
}

// StageRun reads a stage run.
func (tx *Tx) StageRun(_ context.Context, id string) (store.StageRun, bool, error) {
	if err := tx.live(); err != nil {
		return store.StageRun{}, false, err
	}
	i, ok := tx.st.stageIdx[id]
	if !ok {
		return store.StageRun{}, false, nil
	}
	return copyStageRun(tx.st.stageRuns[i]), true, nil
}

// ClaimStageRun is StageRun: the transaction holds the whole store, so the
// claim is always granted.
func (tx *Tx) ClaimStageRun(ctx context.Context, id string) (store.StageRun, bool, error) {
	return tx.StageRun(ctx, id)
}

// newest is the last stage run that keep accepts in the order CreatedAt,
// then InsertSeq.
func (tx *Tx) newest(keep func(*store.StageRun) bool) (store.StageRun, bool, error) {
	if err := tx.live(); err != nil {
		return store.StageRun{}, false, err
	}
	best := -1
	for i := range tx.st.stageRuns {
		sr := &tx.st.stageRuns[i]
		// Rows come in InsertSeq order, so a later row with the same
		// CreatedAt is newer.
		if keep(sr) && (best < 0 || !sr.CreatedAt.Before(tx.st.stageRuns[best].CreatedAt)) {
			best = i
		}
	}
	if best < 0 {
		return store.StageRun{}, false, nil
	}
	return copyStageRun(tx.st.stageRuns[best]), true, nil
}

// LiveStageRun is the run's newest stage run that is submitted, working or
// input_required.
func (tx *Tx) LiveStageRun(_ context.Context, runID string) (store.StageRun, bool, error) {
	return tx.newest(func(sr *store.StageRun) bool {
		return sr.RunID == runID &&
			(sr.State == store.StateSubmitted || sr.State == store.StateWorking || sr.State == store.StateInputRequired)
	})
}

// FindStageRun is the newest stage run of one visit's retry index.
func (tx *Tx) FindStageRun(_ context.Context, k store.AttemptKey) (store.StageRun, bool, error) {
	return tx.newest(func(sr *store.StageRun) bool {
		return sr.RunID == k.RunID && sr.Stage == k.Stage && sr.Visit == k.Visit && sr.RetryIndex == k.RetryIndex
	})
}

// StageRunByTokenHash is the first inserted stage run with the hash.
func (tx *Tx) StageRunByTokenHash(_ context.Context, hash string) (store.StageRun, bool, error) {
	if err := tx.live(); err != nil {
		return store.StageRun{}, false, err
	}
	if hash == "" {
		return store.StageRun{}, false, nil
	}
	for _, sr := range tx.st.stageRuns {
		if sr.TokenHash == hash {
			return copyStageRun(sr), true, nil
		}
	}
	return store.StageRun{}, false, nil
}

// compareNullsFirst orders times with an absent (zero) time before every
// other, as SQL NULLS FIRST does.
func compareNullsFirst(a, b time.Time) int {
	switch {
	case a.IsZero() && b.IsZero():
		return 0
	case a.IsZero():
		return -1
	case b.IsZero():
		return 1
	}
	return a.Compare(b)
}

// compareOldest is the plain order of stage runs: CreatedAt, InsertSeq.
func compareOldest(a, b store.StageRun) int {
	if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.InsertSeq, b.InsertSeq)
}

// ListStageRuns lists the stage runs the filter keeps. WakeBy orders by
// WakeAt first, else AbortDueBy by AbortNextAt, else InFlight by ObservedAt
// with never-observed rows first; then CreatedAt, InsertSeq.
func (tx *Tx) ListStageRuns(_ context.Context, f store.StageRunFilter) ([]store.StageRun, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	if f.Limit < 1 {
		return nil, errLimit
	}
	keep := func(sr *store.StageRun) bool {
		switch {
		case f.RunID != "" && sr.RunID != f.RunID,
			len(f.States) > 0 && !slices.Contains(f.States, sr.State),
			f.InFlight && sr.DispatchedAt.IsZero(),
			f.NoWake && !sr.WakeAt.IsZero(),
			!f.AbortDueBy.IsZero() && (sr.AbortRunID == "" || sr.AbortNextAt.IsZero() || sr.AbortNextAt.After(f.AbortDueBy)),
			!f.WakeBy.IsZero() && (sr.WakeAt.IsZero() || sr.WakeAt.After(f.WakeBy)):
			return false
		}
		return true
	}
	var first func(a, b store.StageRun) int
	switch {
	case !f.WakeBy.IsZero():
		first = func(a, b store.StageRun) int { return a.WakeAt.Compare(b.WakeAt) }
	case !f.AbortDueBy.IsZero():
		first = func(a, b store.StageRun) int { return a.AbortNextAt.Compare(b.AbortNextAt) }
	case f.InFlight:
		first = func(a, b store.StageRun) int { return compareNullsFirst(a.ObservedAt, b.ObservedAt) }
	default:
		first = func(store.StageRun, store.StageRun) int { return 0 }
	}
	out := tx.stageRunsWhere(keep)
	slices.SortFunc(out, func(a, b store.StageRun) int {
		if c := first(a, b); c != 0 {
			return c
		}
		return compareOldest(a, b)
	})
	return copyStageRuns(out[:min(len(out), f.Limit)]), nil
}

// stageRunsWhere is the stored stage runs keep accepts, in InsertSeq order.
// The rows are the stored ones, not copies.
func (tx *Tx) stageRunsWhere(keep func(*store.StageRun) bool) []store.StageRun {
	var out []store.StageRun
	for i := range tx.st.stageRuns {
		if keep(&tx.st.stageRuns[i]) {
			out = append(out, tx.st.stageRuns[i])
		}
	}
	return out
}

func copyStageRuns(rows []store.StageRun) []store.StageRun {
	for i := range rows {
		rows[i] = copyStageRun(rows[i])
	}
	return rows
}

// ListDispatchable lists the submitted stage runs without a wake time of
// working runs: run Priority descending, CreatedAt, ID.
func (tx *Tx) ListDispatchable(_ context.Context, limit, offset int) ([]store.StageRun, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, errLimit
	}
	if offset < 0 {
		return nil, errOffset
	}
	priority := func(sr *store.StageRun) int { return tx.st.runs[tx.st.runIdx[sr.RunID]].Priority }
	out := tx.stageRunsWhere(func(sr *store.StageRun) bool {
		if sr.State != store.StateSubmitted || !sr.WakeAt.IsZero() {
			return false
		}
		i, ok := tx.st.runIdx[sr.RunID]
		return ok && tx.st.runs[i].Status == store.RunWorking
	})
	slices.SortFunc(out, func(a, b store.StageRun) int {
		if c := cmp.Compare(priority(&b), priority(&a)); c != 0 {
			return c
		}
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	out = out[min(len(out), offset):]
	return copyStageRuns(out[:min(len(out), limit)]), nil
}

// oldestWhere is the stage runs keep accepts, oldest first, copied.
func (tx *Tx) oldestWhere(keep func(*store.StageRun) bool) ([]store.StageRun, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	out := tx.stageRunsWhere(keep)
	slices.SortFunc(out, compareOldest)
	return copyStageRuns(out), nil
}

// ListWorking lists every working stage run without a wake time, and every
// turn waiting on a person, oldest first.
func (tx *Tx) ListWorking(_ context.Context) ([]store.StageRun, error) {
	return tx.oldestWhere(func(sr *store.StageRun) bool {
		return (sr.State == store.StateWorking || waitingTurn(sr)) && sr.WakeAt.IsZero()
	})
}

// waitingTurn reports whether sr is an agent's turn waiting on a person:
// input_required with a turn in flight, unlike an operator gate.
func waitingTurn(sr *store.StageRun) bool {
	return sr.State == store.StateInputRequired && !sr.DispatchedAt.IsZero() && sr.AdapterRunID != ""
}

// ListLaneHolders lists every stage run that is not working but may still
// hold a harness turn, oldest first.
func (tx *Tx) ListLaneHolders(_ context.Context) ([]store.StageRun, error) {
	return tx.oldestWhere(func(sr *store.StageRun) bool {
		turn := sr.State == store.StateCompleted && !sr.DispatchedAt.IsZero() && sr.AdapterRunID != ""
		return sr.State != store.StateWorking && (turn || sr.AbortRunID != "")
	})
}

// ListReserved lists every submitted stage run whose dispatch is recorded
// and whose turn is not, and that waits for nothing, oldest first.
func (tx *Tx) ListReserved(_ context.Context) ([]store.StageRun, error) {
	return tx.oldestWhere(func(sr *store.StageRun) bool {
		return sr.State == store.StateSubmitted && sr.DispatchSeq > 0 && sr.AdapterRunID == "" && sr.WaitReason == ""
	})
}

// LockDispatch does nothing: every transaction of the in-memory store is
// already serialised.
func (tx *Tx) LockDispatch(_ context.Context) error { return tx.live() }

// InFlightTurnIDs lists the ids of every working or input_required stage
// run with a harness turn in flight and no wake time, oldest first.
func (tx *Tx) InFlightTurnIDs(_ context.Context) ([]string, error) {
	rows, err := tx.oldestWhere(func(sr *store.StageRun) bool {
		live := sr.State == store.StateWorking || sr.State == store.StateInputRequired
		return live && !sr.DispatchedAt.IsZero() && sr.AdapterRunID != "" && sr.WakeAt.IsZero()
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	for i, sr := range rows {
		out[i] = sr.ID
	}
	return out, nil
}

// UpdateStageRun writes the whole stage run when its stored version is
// sr.Version.
func (tx *Tx) UpdateStageRun(_ context.Context, sr *store.StageRun) (bool, error) {
	if err := tx.live(); err != nil {
		return false, err
	}
	i, ok := tx.st.stageIdx[sr.ID]
	if !ok {
		return false, nil
	}
	old := tx.st.stageRuns[i]
	if sr.RunID != old.RunID || sr.Stage != old.Stage || sr.Attempt != old.Attempt || sr.Visit != old.Visit ||
		sr.RetryIndex != old.RetryIndex || sr.IdempotencyKey != old.IdempotencyKey ||
		!sr.CreatedAt.Equal(old.CreatedAt) || sr.InsertSeq != old.InsertSeq {
		return false, fmt.Errorf("%w: stage run %q", store.ErrImmutable, sr.ID)
	}
	if sr.Version != old.Version {
		return false, nil
	}
	next := copyStageRun(*sr)
	next.Version++
	tx.setStageRun(i, next)
	sr.Version = next.Version
	return true, nil
}

// AppendTransition stores a transition under the next ID.
func (tx *Tx) AppendTransition(_ context.Context, t store.Transition) (int64, error) {
	if err := tx.live(); err != nil {
		return 0, err
	}
	t = copyTransition(t)
	t.ID = int64(len(tx.st.log) + 1)
	tx.appendTransition(t)
	return t.ID, nil
}

// Transitions lists the run's last limit transitions (0: all), oldest first.
func (tx *Tx) Transitions(_ context.Context, runID string, limit int) ([]store.Transition, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, errLimit
	}
	var out []store.Transition
	for _, t := range tx.st.log {
		if t.RunID == runID {
			out = append(out, copyTransition(t))
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// LastTransition is the newest transition of the stage run with the event.
func (tx *Tx) LastTransition(_ context.Context, stageRunID, event string) (store.Transition, bool, error) {
	if err := tx.live(); err != nil {
		return store.Transition{}, false, err
	}
	if stageRunID == "" {
		return store.Transition{}, false, nil
	}
	for i := len(tx.st.log) - 1; i >= 0; i-- {
		if t := tx.st.log[i]; t.StageRunID == stageRunID && t.Event == event {
			return copyTransition(t), true, nil
		}
	}
	return store.Transition{}, false, nil
}

// CountTransitions counts the transitions of the stage run with the event.
func (tx *Tx) CountTransitions(_ context.Context, stageRunID, event string) (int, error) {
	if err := tx.live(); err != nil {
		return 0, err
	}
	if stageRunID == "" {
		return 0, nil
	}
	n := 0
	for _, t := range tx.st.log {
		if t.StageRunID == stageRunID && t.Event == event {
			n++
		}
	}
	return n, nil
}

// PutGate stores the stage run's gate, replacing the one there is.
func (tx *Tx) PutGate(_ context.Context, g store.Gate) error {
	if err := tx.live(); err != nil {
		return err
	}
	tx.putGate(copyGate(g))
	return nil
}

// Gate reads the stage run's gate.
func (tx *Tx) Gate(_ context.Context, stageRunID string) (store.Gate, bool, error) {
	if err := tx.live(); err != nil {
		return store.Gate{}, false, err
	}
	g, ok := tx.st.gates[stageRunID]
	if !ok {
		return store.Gate{}, false, nil
	}
	return copyGate(g), true, nil
}

// Limits lists the limits with PausedUntil after now, by Scope then Key.
func (tx *Tx) Limits(_ context.Context, now time.Time) ([]store.Limit, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	var out []store.Limit
	for _, l := range tx.st.limits {
		if l.PausedUntil.After(now) {
			out = append(out, l)
		}
	}
	return out, nil
}

// PutLimit stores a limit unless the stored one ends at the same time or
// later.
func (tx *Tx) PutLimit(_ context.Context, l store.Limit) error {
	if err := tx.live(); err != nil {
		return err
	}
	i, ok := tx.st.findLimit(l.Scope, l.Key)
	if ok && !l.PausedUntil.After(tx.st.limits[i].PausedUntil) {
		return nil
	}
	next := slices.Clone(tx.st.limits)
	if ok {
		next[i] = l
	} else {
		next = slices.Insert(next, i, l)
	}
	tx.setLimits(next)
	return nil
}

// ClearLimit removes a limit, if there is one.
func (tx *Tx) ClearLimit(_ context.Context, scope, key string) error {
	if err := tx.live(); err != nil {
		return err
	}
	i, ok := tx.st.findLimit(scope, key)
	if !ok {
		return nil
	}
	tx.setLimits(slices.Delete(slices.Clone(tx.st.limits), i, i+1))
	return nil
}

// LatestCompleted is the completed stage run of the stage with the highest
// attempt, then the last inserted.
func (tx *Tx) LatestCompleted(_ context.Context, runID, stage string) (store.StageRun, bool, error) {
	if err := tx.live(); err != nil {
		return store.StageRun{}, false, err
	}
	best := -1
	for i, sr := range tx.st.stageRuns {
		if sr.RunID == runID && sr.Stage == stage && sr.State == store.StateCompleted &&
			(best < 0 || sr.Attempt >= tx.st.stageRuns[best].Attempt) {
			best = i
		}
	}
	if best < 0 {
		return store.StageRun{}, false, nil
	}
	return copyStageRun(tx.st.stageRuns[best]), true, nil
}

// fold runs f over the stage runs of the stage in the run.
func (tx *Tx) fold(runID, stage string, f func(*store.StageRun)) error {
	if err := tx.live(); err != nil {
		return err
	}
	for i := range tx.st.stageRuns {
		if sr := &tx.st.stageRuns[i]; sr.RunID == runID && sr.Stage == stage {
			f(sr)
		}
	}
	return nil
}

// MaxAttempt is the highest attempt of the stage in the run; 0 when none.
func (tx *Tx) MaxAttempt(_ context.Context, runID, stage string) (int, error) {
	n := 0
	err := tx.fold(runID, stage, func(sr *store.StageRun) { n = max(n, sr.Attempt) })
	return n, err
}

// MaxVisit is the highest visit of the stage in the run; 0 when none.
func (tx *Tx) MaxVisit(_ context.Context, runID, stage string) (int, error) {
	n := 0
	err := tx.fold(runID, stage, func(sr *store.StageRun) { n = max(n, sr.Visit) })
	return n, err
}

// CountOutcome counts the completed stage runs of the stage that ended with
// the outcome.
func (tx *Tx) CountOutcome(_ context.Context, runID, stage, outcome string) (int, error) {
	n := 0
	err := tx.fold(runID, stage, func(sr *store.StageRun) {
		if outcome != "" && sr.State == store.StateCompleted && sr.Outcome == outcome {
			n++
		}
	})
	return n, err
}

// CountAttempts counts every stage run of the stage in the run.
func (tx *Tx) CountAttempts(_ context.Context, runID, stage string) (int, error) {
	n := 0
	err := tx.fold(runID, stage, func(*store.StageRun) { n++ })
	return n, err
}
