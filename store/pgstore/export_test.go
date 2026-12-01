package pgstore

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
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
