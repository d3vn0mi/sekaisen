package sqlitestore

import (
	"context"

	"github.com/d3vn0mi/sekaisen/store"
)

const transitionColumns = `id, run_id, stage_run_id, from_state, to_state, event, outcome, actor, at, detail`

func scanTransition(r row) (store.Transition, error) {
	var x store.Transition
	err := r.Scan(&x.ID, &x.RunID, optText{&x.StageRunID}, optText{&x.From}, &x.To, &x.Event, optText{&x.Outcome},
		bytesText{&x.Actor}, utc{&x.At}, rawBytes{(*[]byte)(&x.Detail)})
	return x, err
}

// AppendTransition stores a transition under the next id.
func (tx *sqliteTx) AppendTransition(ctx context.Context, t store.Transition) (int64, error) {
	if err := tx.live(); err != nil {
		return 0, err
	}
	var id int64
	err := tx.tx.QueryRowContext(ctx, `
		INSERT INTO transitions (run_id, stage_run_id, from_state, to_state, event, outcome, actor, at, detail)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		t.RunID, textArg(t.StageRunID), textArg(t.From), t.To, t.Event, textArg(t.Outcome), bytesReq(t.Actor),
		timeArg(t.At), jsonArg(t.Detail)).Scan(&id)
	if err != nil {
		return 0, tx.fail(ctx, "append transition", err)
	}
	return id, nil
}

// Transitions lists the run's last limit transitions (0: all), oldest first.
func (tx *sqliteTx) Transitions(ctx context.Context, runID string, limit int) ([]store.Transition, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, errLimit
	}
	if limit == 0 {
		return queryAll(ctx, tx, "list transitions", `
			SELECT `+transitionColumns+` FROM transitions WHERE run_id = ? ORDER BY id`, scanTransition, runID)
	}
	return queryAll(ctx, tx, "list transitions", `
		SELECT `+transitionColumns+` FROM (
			SELECT `+transitionColumns+` FROM transitions WHERE run_id = ? ORDER BY id DESC LIMIT ?
		) last ORDER BY id`, scanTransition, runID, limit)
}

// LastTransition is the newest transition of the stage run with the event.
func (tx *sqliteTx) LastTransition(ctx context.Context, stageRunID, event string) (store.Transition, bool, error) {
	if err := tx.live(); err != nil {
		return store.Transition{}, false, err
	}
	if stageRunID == "" {
		return store.Transition{}, false, nil
	}
	return queryOne(ctx, tx, "read last transition", `
		SELECT `+transitionColumns+` FROM transitions
		 WHERE stage_run_id = ? AND event = ? ORDER BY id DESC LIMIT 1`, scanTransition, stageRunID, event)
}

// CountTransitions counts the transitions of the stage run with the event.
func (tx *sqliteTx) CountTransitions(ctx context.Context, stageRunID, event string) (int, error) {
	return count(ctx, tx, "count transitions", `
		SELECT count(*) FROM transitions WHERE stage_run_id = ? AND event = ?`, stageRunID, event)
}
