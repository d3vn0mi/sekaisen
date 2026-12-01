package pgstore

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/d3vn0mi/sekaisen/store"
)

// PutGate stores the stage run's gate, replacing the one there is.
func (tx *pgTx) PutGate(ctx context.Context, g store.Gate) error {
	var prompt, outcomes any
	if g.Prompt != nil {
		prompt = bytesReq(*g.Prompt)
	}
	if g.Outcomes != nil {
		// The outcomes are names the validated definition declares, and
		// they are decoded again on read, so encoding/json is exact here.
		b, err := json.Marshal(g.Outcomes)
		if err != nil {
			return fmt.Errorf("pgstore: put gate: encode outcomes: %w", err)
		}
		outcomes = string(b)
	}
	_, err := tx.exec(ctx, "put gate", `
		INSERT INTO {{schema}}.gates (stage_run_id, kind, waiting_on, remind_at, resolved_by, resolved_at, prompt,
		                              outcomes, poll_at, poll_failures, poll_error)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (stage_run_id) DO UPDATE SET
			kind = excluded.kind, waiting_on = excluded.waiting_on, remind_at = excluded.remind_at,
			resolved_by = excluded.resolved_by, resolved_at = excluded.resolved_at, prompt = excluded.prompt,
			outcomes = excluded.outcomes, poll_at = excluded.poll_at, poll_failures = excluded.poll_failures,
			poll_error = excluded.poll_error`,
		g.StageRunID, g.Kind, bytesArg(g.WaitingOn), timeArg(g.RemindAt), bytesArg(g.ResolvedBy), timeArg(g.ResolvedAt),
		prompt, outcomes, timeArg(g.PollAt), g.PollFailures, bytesArg(g.PollError))
	return err
}

// Gate reads the stage run's gate.
func (tx *pgTx) Gate(ctx context.Context, stageRunID string) (store.Gate, bool, error) {
	return queryOne(ctx, tx, "read gate", `
		SELECT stage_run_id, kind, waiting_on, remind_at, resolved_by, resolved_at, prompt, outcomes, poll_at,
		       poll_failures, poll_error
		  FROM {{schema}}.gates WHERE stage_run_id = $1`,
		func(r row) (store.Gate, error) {
			var g store.Gate
			var outcomes []byte
			err := r.Scan(&g.StageRunID, &g.Kind, bytesText{&g.WaitingOn}, utc{&g.RemindAt}, bytesText{&g.ResolvedBy},
				utc{&g.ResolvedAt}, optBytesText{&g.Prompt}, &outcomes, utc{&g.PollAt}, &g.PollFailures,
				bytesText{&g.PollError})
			if err == nil && outcomes != nil {
				if err := json.Unmarshal(outcomes, &g.Outcomes); err != nil {
					return g, fmt.Errorf("decode outcomes: %w", err)
				}
			}
			return g, err
		}, stageRunID)
}
