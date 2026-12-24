package pgstore

import (
	"context"
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/store"
)

// ListStageRuns lists the stage runs the filter keeps. WakeBy orders by
// WakeAt first, else AbortDueBy by AbortNextAt, else InFlight by ObservedAt
// with never-observed rows first; then CreatedAt, InsertSeq.
func (tx *pgTx) ListStageRuns(ctx context.Context, f store.StageRunFilter) ([]store.StageRun, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	if f.Limit < 1 {
		return nil, errLimit
	}
	var where []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if f.RunID != "" {
		where = append(where, "sr.run_id = "+arg(f.RunID))
	}
	if len(f.States) > 0 {
		states := make([]string, len(f.States))
		for i, s := range f.States {
			states[i] = string(s)
		}
		where = append(where, "sr.state = ANY("+arg(states)+"::text[])")
	}
	if f.InFlight {
		where = append(where, "sr.dispatched_at IS NOT NULL")
	}
	if f.NoWake {
		where = append(where, "sr.wake_at IS NULL")
	}
	if !f.AbortDueBy.IsZero() {
		where = append(where, "sr.abort_run_id IS NOT NULL AND sr.abort_next_at <= "+arg(f.AbortDueBy))
	}
	if !f.WakeBy.IsZero() {
		where = append(where, "sr.wake_at <= "+arg(f.WakeBy))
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
	q := `SELECT ` + stageRunColumns + ` FROM {{schema}}.stage_runs sr`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY ` + order + `sr.created_at, sr.insert_seq LIMIT ` + arg(f.Limit)
	return queryAll(ctx, tx, "list stage runs", q, scanStageRun, args...)
}

// ListDispatchable lists the submitted stage runs without a wake time of
// working runs: run Priority descending, CreatedAt, ID.
func (tx *pgTx) ListDispatchable(ctx context.Context, limit, offset int) ([]store.StageRun, error) {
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
		SELECT `+stageRunColumns+` FROM {{schema}}.stage_runs sr JOIN {{schema}}.runs r ON r.id = sr.run_id
		 WHERE sr.state = 'submitted' AND sr.wake_at IS NULL AND r.status = 'working'
		 ORDER BY r.priority DESC, sr.created_at, sr.id LIMIT $1 OFFSET $2`,
		scanStageRun, limit, offset)
}

// ListWorking lists every working stage run without a wake time, and
// every turn waiting on a person, oldest first.
func (tx *pgTx) ListWorking(ctx context.Context) ([]store.StageRun, error) {
	return queryAll(ctx, tx, "list working", `
		SELECT `+stageRunColumns+` FROM {{schema}}.stage_runs sr
		 WHERE (sr.state = 'working'
		        OR (sr.state = 'input_required' AND sr.dispatched_at IS NOT NULL AND sr.adapter_run_id IS NOT NULL))
		   AND sr.wake_at IS NULL
		 ORDER BY sr.created_at, sr.insert_seq`, scanStageRun)
}

// ListLaneHolders lists every stage run that is not working but may still
// hold a harness turn: completed with a turn in flight, or with an abort
// pending. Oldest first.
func (tx *pgTx) ListLaneHolders(ctx context.Context) ([]store.StageRun, error) {
	return queryAll(ctx, tx, "list lane holders", `
		SELECT `+stageRunColumns+` FROM {{schema}}.stage_runs sr
		 WHERE sr.state <> 'working'
		   AND ((sr.state = 'completed' AND sr.dispatched_at IS NOT NULL AND sr.adapter_run_id IS NOT NULL)
		        OR sr.abort_run_id IS NOT NULL)
		 ORDER BY sr.created_at, sr.insert_seq`, scanStageRun)
}

// ListReserved lists every submitted stage run whose dispatch is recorded
// and whose turn is not, and that waits for nothing, oldest first. An empty
// wait reason is stored as NULL.
func (tx *pgTx) ListReserved(ctx context.Context) ([]store.StageRun, error) {
	return queryAll(ctx, tx, "list reserved", `
		SELECT `+stageRunColumns+` FROM {{schema}}.stage_runs sr
		 WHERE sr.state = 'submitted' AND sr.dispatch_seq > 0 AND sr.adapter_run_id IS NULL
		   AND sr.wait_reason IS NULL
		 ORDER BY sr.created_at, sr.insert_seq`, scanStageRun)
}

// LockDispatch takes the schema's dispatch lock to the end of the
// transaction. Its key is the schema name followed by ":dispatch", apart
// from the key Open takes for the name alone, so a pass never waits on Open
// and the other way round. Like that one it is database-wide.
func (tx *pgTx) LockDispatch(ctx context.Context) error {
	_, err := tx.exec(ctx, "lock dispatch",
		`SELECT pg_advisory_xact_lock(hashtextextended('sekaisen:' || $1::text || ':dispatch', 0))`, tx.s.name)
	return err
}

// InFlightTurnIDs lists the ids of every working or input_required stage
// run with a harness turn in flight and no wake time, oldest first.
func (tx *pgTx) InFlightTurnIDs(ctx context.Context) ([]string, error) {
	return queryAll(ctx, tx, "list turns in flight", `
		SELECT sr.id FROM {{schema}}.stage_runs sr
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
