package sqlitestore

import (
	"context"
	"strings"

	"github.com/d3vn0mi/sekaisen/store"
)

// ListStageRuns lists the stage runs the filter keeps. WakeBy orders by
// WakeAt first, else AbortDueBy by AbortNextAt, else InFlight by ObservedAt
// with never-observed rows first; then CreatedAt, InsertSeq.
func (tx *sqliteTx) ListStageRuns(ctx context.Context, f store.StageRunFilter) ([]store.StageRun, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	if f.Limit < 1 {
		return nil, errLimit
	}
	var where []string
	var args []any
	if f.RunID != "" {
		where = append(where, "sr.run_id = ?")
		args = append(args, f.RunID)
	}
	if len(f.States) > 0 {
		ph := make([]string, len(f.States))
		for i, s := range f.States {
			ph[i] = "?"
			args = append(args, string(s))
		}
		where = append(where, "sr.state IN ("+strings.Join(ph, ", ")+")")
	}
	if f.InFlight {
		where = append(where, "sr.dispatched_at IS NOT NULL")
	}
	if f.NoWake {
		where = append(where, "sr.wake_at IS NULL")
	}
	if !f.AbortDueBy.IsZero() {
		where = append(where, "sr.abort_run_id IS NOT NULL AND sr.abort_next_at <= ?")
		args = append(args, f.AbortDueBy.UTC().UnixMilli())
	}
	if !f.WakeBy.IsZero() {
		where = append(where, "sr.wake_at <= ?")
		args = append(args, f.WakeBy.UTC().UnixMilli())
	}
	order := ""
	switch {
	case !f.WakeBy.IsZero():
		order = "sr.wake_at, "
	case !f.AbortDueBy.IsZero():
		order = "sr.abort_next_at, "
	case f.InFlight:
		order = "sr.observed_at NULLS FIRST, "
	}
	q := `SELECT ` + stageRunColumns + ` FROM stage_runs sr`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY ` + order + `sr.created_at, sr.insert_seq LIMIT ?`
	args = append(args, f.Limit)
	return queryAll(ctx, tx, "list stage runs", q, scanStageRun, args...)
}

// ListDispatchable lists the submitted stage runs without a wake time of
// working runs: run Priority descending, CreatedAt, ID.
func (tx *sqliteTx) ListDispatchable(ctx context.Context, limit, offset int) ([]store.StageRun, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, errLimit
	}
	if offset < 0 {
		return nil, errOffset
	}
	return queryAll(ctx, tx, "list dispatchable", `
		SELECT `+stageRunColumns+` FROM stage_runs sr JOIN runs r ON r.id = sr.run_id
		 WHERE sr.state = 'submitted' AND sr.wake_at IS NULL AND r.status = 'working'
		 ORDER BY r.priority DESC, sr.created_at, sr.id LIMIT ? OFFSET ?`,
		scanStageRun, limit, offset)
}

// ListWorking lists every working stage run without a wake time, and every
// turn waiting on a person, oldest first.
func (tx *sqliteTx) ListWorking(ctx context.Context) ([]store.StageRun, error) {
	return queryAll(ctx, tx, "list working", `
		SELECT `+stageRunColumns+` FROM stage_runs sr
		 WHERE (sr.state = 'working'
		        OR (sr.state = 'input_required' AND sr.dispatched_at IS NOT NULL AND sr.adapter_run_id IS NOT NULL))
		   AND sr.wake_at IS NULL
		 ORDER BY sr.created_at, sr.insert_seq`, scanStageRun)
}

// ListLaneHolders lists every stage run that is not working but may still
// hold a harness turn: completed with a turn in flight, or with an abort
// pending. Oldest first.
func (tx *sqliteTx) ListLaneHolders(ctx context.Context) ([]store.StageRun, error) {
	return queryAll(ctx, tx, "list lane holders", `
		SELECT `+stageRunColumns+` FROM stage_runs sr
		 WHERE sr.state <> 'working'
		   AND ((sr.state = 'completed' AND sr.dispatched_at IS NOT NULL AND sr.adapter_run_id IS NOT NULL)
		        OR sr.abort_run_id IS NOT NULL)
		 ORDER BY sr.created_at, sr.insert_seq`, scanStageRun)
}

// ListReserved lists every submitted stage run whose dispatch is recorded and
// whose turn is not, and that waits for nothing, oldest first.
func (tx *sqliteTx) ListReserved(ctx context.Context) ([]store.StageRun, error) {
	return queryAll(ctx, tx, "list reserved", `
		SELECT `+stageRunColumns+` FROM stage_runs sr
		 WHERE sr.state = 'submitted' AND sr.dispatch_seq > 0 AND sr.adapter_run_id IS NULL
		   AND sr.wait_reason IS NULL
		 ORDER BY sr.created_at, sr.insert_seq`, scanStageRun)
}

// LockDispatch is a no-op on SQLite because write transactions are already
// serialized globally under BEGIN IMMEDIATE.
func (tx *sqliteTx) LockDispatch(_ context.Context) error {
	return tx.live()
}

// InFlightTurnIDs lists the ids of every working or input_required stage run
// with a harness turn in flight and no wake time, oldest first.
func (tx *sqliteTx) InFlightTurnIDs(ctx context.Context) ([]string, error) {
	return queryAll(ctx, tx, "list turns in flight", `
		SELECT sr.id FROM stage_runs sr
		 WHERE sr.state IN ('working', 'input_required')
		   AND sr.dispatched_at IS NOT NULL AND sr.adapter_run_id IS NOT NULL
		   AND sr.wake_at IS NULL
		 ORDER BY sr.created_at, sr.insert_seq`,
		func(r row) (string, error) {
			var id string
			err := r.Scan(&id)
			return id, err
		})
}
