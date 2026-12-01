package pgstore

import (
	"context"
	"strconv"

	"github.com/d3vn0mi/sekaisen/store"
)

// maxPayloadRunID is the longest run id a NOTIFY payload carries, which
// keeps the payload under PostgreSQL's 8,000-byte limit.
const maxPayloadRunID = 7000

const transitionColumns = `id, run_id, stage_run_id, from_state, to_state, event, outcome, actor, at, detail`

func scanTransition(r row) (store.Transition, error) {
	var x store.Transition
	err := r.Scan(&x.ID, &x.RunID, optText{&x.StageRunID}, optText{&x.From}, &x.To, &x.Event, optText{&x.Outcome},
		bytesText{&x.Actor}, utc{&x.At}, (*[]byte)(&x.Detail))
	return x, err
}

// AppendTransition stores a transition under the next id and notifies the
// schema's channel with "<id>:<run id>" in the same transaction, so the
// notification is delivered on commit and never after a rollback. The id
// makes each payload unique, so PostgreSQL does not merge two notifications
// of one transaction; a run id too long for the payload is left out.
func (tx *Tx) AppendTransition(ctx context.Context, t store.Transition) (int64, error) {
	if err := tx.live(); err != nil {
		return 0, err
	}
	payloadRunID := t.RunID
	if len(payloadRunID) > maxPayloadRunID {
		payloadRunID = ""
	}
	var id int64
	err := tx.tx.QueryRow(ctx, tx.sql(`
		WITH ins AS (
			INSERT INTO {{schema}}.transitions (run_id, stage_run_id, from_state, to_state, event, outcome, actor, at, detail)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			RETURNING id
		)
		SELECT id, pg_notify($10, id::text || ':' || $11::text) FROM ins`),
		t.RunID, textArg(t.StageRunID), textArg(t.From), t.To, t.Event, textArg(t.Outcome), bytesReq(t.Actor),
		timeArg(t.At), jsonArg(t.Detail), tx.s.channel, payloadRunID).Scan(&id, nil)
	if err != nil {
		return 0, tx.fail(ctx, "append transition", err)
	}
	return id, nil
}

// Transitions lists the run's last limit transitions (0: all), oldest first.
func (tx *Tx) Transitions(ctx context.Context, runID string, limit int) ([]store.Transition, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, errLimit
	}
	q := `SELECT ` + transitionColumns + ` FROM {{schema}}.transitions WHERE run_id = $1 ORDER BY id`
	if limit > 0 {
		q = `SELECT ` + transitionColumns + ` FROM (
			SELECT ` + transitionColumns + ` FROM {{schema}}.transitions WHERE run_id = $1 ORDER BY id DESC LIMIT ` + strconv.Itoa(limit) + `
		) last ORDER BY id`
	}
	return queryAll(ctx, tx, "list transitions", q, scanTransition, runID)
}

// LastTransition is the newest transition of the stage run with the event.
func (tx *Tx) LastTransition(ctx context.Context, stageRunID, event string) (store.Transition, bool, error) {
	if err := tx.live(); err != nil {
		return store.Transition{}, false, err
	}
	if stageRunID == "" {
		return store.Transition{}, false, nil
	}
	return queryOne(ctx, tx, "read last transition", `
		SELECT `+transitionColumns+` FROM {{schema}}.transitions
		 WHERE stage_run_id = $1 AND event = $2 ORDER BY id DESC LIMIT 1`, scanTransition, stageRunID, event)
}

// CountTransitions counts the transitions of the stage run with the event.
func (tx *Tx) CountTransitions(ctx context.Context, stageRunID, event string) (int, error) {
	return count(ctx, tx, "count transitions", `
		SELECT count(*) FROM {{schema}}.transitions WHERE stage_run_id = $1 AND event = $2`, stageRunID, event)
}
