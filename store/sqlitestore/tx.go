package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"

	sqlitelib "modernc.org/sqlite/lib"

	"github.com/d3vn0mi/sekaisen/store"
)

// sqliteTx is one transaction of a Store. It is valid only inside the body
// InTx runs; afterwards every method returns store.ErrTxDone. An error from a
// statement taints the transaction (failed flag) and every subsequent call is
// refused, matching SPEC-store.md and pgstore.
type sqliteTx struct {
	s        *Store
	tx       *sql.Tx
	done     atomic.Bool
	failed   atomic.Bool
	conflict atomic.Bool
}

var (
	_ store.Store = (*Store)(nil)
	_ store.Tx    = (*sqliteTx)(nil)
)

// InTx runs fn once in one transaction: it commits when fn returns nil and
// rolls back when fn returns an error or panics (the panic is re-raised). It
// returns store.ErrNested without running fn when ctx already carries a
// transaction of the store, an error once the store is closed, and ctx's
// error when ctx is done. SQLITE_BUSY/SQLITE_LOCKED come back as
// store.ErrConflict, after rollback.
func (s *Store) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return s.inTx(ctx, func(ctx context.Context, tx *sqliteTx) error { return fn(ctx, tx) })
}

// beginWaits is how many BusyTimeouts InTx waits for BEGIN before it gives up.
const beginWaits = 6

// txKey marks a ctx that carries a sqlitestore transaction.
type txKey struct{}

var (
	errClosed = errors.New("sqlitestore: the store is closed")
	errLimit  = errors.New("sqlitestore: limit must be a positive integer")
	errOffset = errors.New("sqlitestore: offset must be a non-negative integer")
)

// inTx runs fn once in one transaction. Non-read-only stores use BEGIN
// IMMEDIATE (via _txlock=immediate in the URI); Inspect stores use BEGIN
// DEFERRED on a mode=ro + query_only=ON connection. It commits when fn returns
// nil and rolls back when fn returns an error, panics or exits through
// runtime.Goexit.
func (s *Store) inTx(ctx context.Context, fn func(ctx context.Context, tx *sqliteTx) error) (err error) {
	if ctx.Value(txKey{}) != nil {
		return store.ErrNested
	}
	if s.closed.Load() {
		return errClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// SQLite's busy handler is not fair: a waiter can lose the write lock to
	// busier connections for a whole BusyTimeout. fn has not run yet, so asking
	// again is safe.
	var stx *sql.Tx
	err = retryWhileBusy(ctx, beginWaits*s.busyTimeout, func() error {
		var bErr error
		stx, bErr = s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: s.readOnly})
		return bErr
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isBusyError(err) {
			return fmt.Errorf("%w: begin: %w", store.ErrConflict, err)
		}
		return fmt.Errorf("sqlitestore: begin: %w", err)
	}
	tx := &sqliteTx{s: s, tx: stx}
	finished := false
	// No recover: a panic goes on up once the deferred rollback has run, and
	// runtime.Goexit takes the same path.
	defer func() {
		if !finished || err != nil {
			_ = stx.Rollback() // error ignored: no-op after commit or ctx cancel
		}
		tx.done.Store(true)
	}()
	err = fn(context.WithValue(ctx, txKey{}, tx), tx)
	finished = true
	if err != nil {
		return tx.bodyErr(err)
	}
	if tx.failed.Load() {
		return errors.New("sqlitestore: commit: an earlier statement of the transaction failed")
	}
	if err = stx.Commit(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return tx.bodyErr(fmt.Errorf("sqlitestore: commit: %w", err))
	}
	return nil
}

// bodyErr returns the error InTx yields when the transaction did not commit,
// wrapping in store.ErrConflict when the transaction hit SQLITE_BUSY/LOCKED.
func (tx *sqliteTx) bodyErr(err error) error {
	if errors.Is(err, store.ErrConflict) {
		return err
	}
	if tx.conflict.Load() || isBusyError(err) {
		return fmt.Errorf("%w: %w", store.ErrConflict, err)
	}
	return err
}

// live reports store.ErrTxDone after InTx has returned, and refuses further
// calls once an earlier statement failed.
func (tx *sqliteTx) live() error {
	if tx.done.Load() {
		return store.ErrTxDone
	}
	if tx.failed.Load() {
		return errors.New("sqlitestore: an earlier statement of the transaction failed, so the transaction has ended")
	}
	return nil
}

// fail maps a SQLite driver error from op to the store contract error and
// marks the transaction failed so no later statement can commit partial state.
func (tx *sqliteTx) fail(ctx context.Context, op string, err error) error {
	tx.failed.Store(true)
	if code, ok := sqliteCode(err); ok {
		switch {
		case code == sqlitelib.SQLITE_CONSTRAINT_UNIQUE || code == sqlitelib.SQLITE_CONSTRAINT_PRIMARYKEY:
			return fmt.Errorf("%w: %s: %w", store.ErrDuplicate, op, err)
		case code&0xff == sqlitelib.SQLITE_BUSY || code&0xff == sqlitelib.SQLITE_LOCKED:
			tx.conflict.Store(true)
		}
	}
	switch {
	case errors.Is(err, sql.ErrTxDone):
		return store.ErrTxDone
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return fmt.Errorf("sqlitestore: %s: %w", op, err)
}

// checkLength refuses an id longer than store.MaxIDBytes, naming its length,
// before a statement runs.
func checkLength(what, s string) error {
	if len(s) > store.MaxIDBytes {
		return fmt.Errorf("sqlitestore: %s of %d bytes is longer than the %d allowed", what, len(s), store.MaxIDBytes)
	}
	return nil
}

// exec runs a statement that returns no rows.
func (tx *sqliteTx) exec(ctx context.Context, op, q string, args ...any) (sql.Result, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	res, err := tx.tx.ExecContext(ctx, q, args...)
	if err != nil {
		return nil, tx.fail(ctx, op, err)
	}
	return res, nil
}

// row is what a scan function reads one row from: *sql.Row or *sql.Rows.
type row interface {
	Scan(dest ...any) error
}

// queryOne runs a statement that returns at most one row; false when none.
func queryOne[T any](ctx context.Context, tx *sqliteTx, op, q string, scan func(row) (T, error), args ...any) (T, bool, error) {
	var zero T
	if err := tx.live(); err != nil {
		return zero, false, err
	}
	v, err := scan(tx.tx.QueryRowContext(ctx, q, args...))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return zero, false, nil
	case err != nil:
		return zero, false, tx.fail(ctx, op, err)
	}
	return v, true, nil
}

// queryAll runs a statement and scans every row it returns.
func queryAll[T any](ctx context.Context, tx *sqliteTx, op, q string, scan func(row) (T, error), args ...any) ([]T, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	rows, err := tx.tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, tx.fail(ctx, op, err)
	}
	defer func() { _ = rows.Close() }() // error ignored: rows.Err checked below
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, tx.fail(ctx, op, err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, tx.fail(ctx, op, err)
	}
	return out, nil
}

// count runs a statement that returns one integer.
func count(ctx context.Context, tx *sqliteTx, op, q string, args ...any) (int, error) {
	n, _, err := queryOne(ctx, tx, op, q, func(r row) (int, error) {
		var n int
		err := r.Scan(&n)
		return n, err
	}, args...)
	return n, err
}
