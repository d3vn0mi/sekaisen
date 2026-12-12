package sqlitestore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

// PutGate stores the stage run's gate, replacing the one there is.
func (tx *sqliteTx) PutGate(ctx context.Context, g store.Gate) error {
	var prompt, outcomes any
	if g.Prompt != nil {
		prompt = bytesReq(*g.Prompt)
	}
	if g.Outcomes != nil {
		b, err := json.Marshal(g.Outcomes)
		if err != nil {
			return fmt.Errorf("sqlitestore: put gate: encode outcomes: %w", err)
		}
		outcomes = b
	}
	_, err := tx.exec(ctx, "put gate", `
		INSERT INTO gates (stage_run_id, kind, waiting_on, remind_at, resolved_by, resolved_at, prompt,
		                   outcomes, poll_at, poll_failures, poll_error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
func (tx *sqliteTx) Gate(ctx context.Context, stageRunID string) (store.Gate, bool, error) {
	return queryOne(ctx, tx, "read gate", `
		SELECT stage_run_id, kind, waiting_on, remind_at, resolved_by, resolved_at, prompt, outcomes, poll_at,
		       poll_failures, poll_error
		  FROM gates WHERE stage_run_id = ?`,
		func(r row) (store.Gate, error) {
			var g store.Gate
			var outcomes []byte
			err := r.Scan(&g.StageRunID, &g.Kind, bytesText{&g.WaitingOn}, utc{&g.RemindAt}, bytesText{&g.ResolvedBy},
				utc{&g.ResolvedAt}, optBytesText{&g.Prompt}, rawBytes{&outcomes}, utc{&g.PollAt}, &g.PollFailures,
				bytesText{&g.PollError})
			if err == nil && outcomes != nil {
				if err := json.Unmarshal(outcomes, &g.Outcomes); err != nil {
					return g, fmt.Errorf("decode outcomes: %w", err)
				}
			}
			return g, err
		}, stageRunID)
}

// keyHash is the primary-key part of a limit key so arbitrarily long keys stay
// compact in the primary index while ORDER BY scope, key orders by raw bytes.
func keyHash(key string) []byte {
	h := sha256.Sum256([]byte(key))
	return h[:]
}

// Limits lists the limits with PausedUntil after now, by Scope then Key.
func (tx *sqliteTx) Limits(ctx context.Context, now time.Time) ([]store.Limit, error) {
	return queryAll(ctx, tx, "list limits", `
		SELECT scope, key, paused_until, reason, set_at FROM limits
		 WHERE paused_until > ? ORDER BY scope, key`,
		func(r row) (store.Limit, error) {
			var l store.Limit
			err := r.Scan(&l.Scope, bytesText{&l.Key}, utc{&l.PausedUntil}, bytesText{&l.Reason}, utc{&l.SetAt})
			return l, err
		}, now.UTC().UnixMilli())
}

// PutLimit stores a limit but never shortens a pause: the later PausedUntil
// wins, with the reason and set time of that pause. On a tie the stored limit
// stays.
func (tx *sqliteTx) PutLimit(ctx context.Context, l store.Limit) error {
	_, err := tx.exec(ctx, "put limit", `
		INSERT INTO limits AS l (scope, key_hash, key, paused_until, reason, set_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (scope, key_hash) DO UPDATE SET
			paused_until = CASE WHEN excluded.paused_until > l.paused_until THEN excluded.paused_until ELSE l.paused_until END,
			reason       = CASE WHEN excluded.paused_until > l.paused_until THEN excluded.reason ELSE l.reason END,
			set_at       = CASE WHEN excluded.paused_until > l.paused_until THEN excluded.set_at ELSE l.set_at END`,
		l.Scope, keyHash(l.Key), bytesReq(l.Key), timeArg(l.PausedUntil), bytesArg(l.Reason), timeArg(l.SetAt))
	return err
}

// ClearLimit removes a limit, if there is one.
func (tx *sqliteTx) ClearLimit(ctx context.Context, scope, key string) error {
	_, err := tx.exec(ctx, "clear limit", `DELETE FROM limits WHERE scope = ? AND key_hash = ?`, scope, keyHash(key))
	return err
}
