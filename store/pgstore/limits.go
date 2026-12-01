package pgstore

import (
	"context"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

// Limits lists the limits with PausedUntil after now, by Scope then Key.
func (tx *Tx) Limits(ctx context.Context, now time.Time) ([]store.Limit, error) {
	return queryAll(ctx, tx, "list limits", `
		SELECT scope, key, paused_until, reason, set_at FROM {{schema}}.limits
		 WHERE paused_until > $1 ORDER BY scope, key`,
		func(r row) (store.Limit, error) {
			var l store.Limit
			err := r.Scan(&l.Scope, bytesText{&l.Key}, utc{&l.PausedUntil}, bytesText{&l.Reason}, utc{&l.SetAt})
			return l, err
		}, now)
}

// PutLimit stores a limit but never shortens a pause: the later PausedUntil
// wins, with the reason and set time of that pause. On a tie the stored
// limit stays.
func (tx *Tx) PutLimit(ctx context.Context, l store.Limit) error {
	_, err := tx.exec(ctx, "put limit", `
		INSERT INTO {{schema}}.limits AS l (scope, key, paused_until, reason, set_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (scope, key) DO UPDATE SET
			paused_until = CASE WHEN excluded.paused_until > l.paused_until THEN excluded.paused_until ELSE l.paused_until END,
			reason       = CASE WHEN excluded.paused_until > l.paused_until THEN excluded.reason ELSE l.reason END,
			set_at       = CASE WHEN excluded.paused_until > l.paused_until THEN excluded.set_at ELSE l.set_at END`,
		l.Scope, bytesReq(l.Key), timeArg(l.PausedUntil), bytesArg(l.Reason), timeArg(l.SetAt))
	return err
}

// ClearLimit removes a limit, if there is one.
func (tx *Tx) ClearLimit(ctx context.Context, scope, key string) error {
	_, err := tx.exec(ctx, "clear limit", `DELETE FROM {{schema}}.limits WHERE scope = $1 AND key = $2`, scope, bytesReq(key))
	return err
}
