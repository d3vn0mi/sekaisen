package pgstore

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/store"
)

// OpenKnowing opens the schema as a sekaisen that knows only the first n
// migrations would.
func OpenKnowing(ctx context.Context, pool *pgxpool.Pool, o Options, n int) (*Store, error) {
	ms, err := loadMigrations()
	if err != nil {
		return nil, err
	}
	return openWith(ctx, pool, o, ms[:n])
}

// RawTx is the pgx transaction under a store transaction, for a test that
// reads the session's settings.
func RawTx(tx store.Tx) pgx.Tx { return tx.(*pgTx).tx }
