package pgstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/d3vn0mi/sekaisen/store"
)

// pgTx is one transaction of a Store. It is valid only inside the body InTx
// runs; afterwards every method returns store.ErrTxDone. An error from a
// method ends the transaction, as PostgreSQL ends it on any failed
// statement: the body must return the error, and every later call says an
// earlier statement failed. Nothing of the transaction commits.
type pgTx struct {
	s  *Store
	tx pgx.Tx
	// done is set once InTx has returned.
	done atomic.Bool
	// conflict is set once a statement failed with a deadlock or a
	// serialization failure: the transaction lost a race, whatever error
	// the body goes on to return.
	conflict atomic.Bool
}

var (
	_ store.Store = (*Store)(nil)
	_ store.Tx    = (*pgTx)(nil)
)

// InTx runs fn once in one transaction: it commits when fn returns nil and
// rolls back when fn returns an error or panics (the panic is re-raised). It
// returns store.ErrNested without running fn when ctx already carries a
// transaction of the store, an error once the store is closed, and ctx's
// error when ctx is done. A deadlock or a serialization failure comes back
// as store.ErrConflict, after the rollback.
func (s *Store) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return s.inTx(ctx, func(ctx context.Context, tx *pgTx) error { return fn(ctx, tx) })
}

// txKey marks a ctx that carries a pgstore transaction.
type txKey struct{}

var (
	errClosed = errors.New("pgstore: the store is closed")
	errLimit  = errors.New("pgstore: limit must be a positive integer")
	errOffset = errors.New("pgstore: offset must be a non-negative integer")
)

// The SQLSTATE codes the store maps to its own errors.
const (
	codeUniqueViolation      = "23505"
	codeDeadlock             = "40P01"
	codeSerializationFailure = "40001"
	codeInFailedTransaction  = "25P02"
)

// txOptions are the options of the store's transactions: READ COMMITTED, or
// REPEATABLE READ READ ONLY for a store opened with Inspect, so one InTx
// reads one snapshot and cannot write.
func (s *Store) txOptions() pgx.TxOptions {
	if s.readOnly {
		return pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	}
	return pgx.TxOptions{IsoLevel: pgx.ReadCommitted}
}

// inTx runs fn once in one READ COMMITTED transaction, named explicitly so a
// server or session default of another level changes nothing. It commits
// when fn returns nil and rolls back when fn returns an error, panics or
// exits through runtime.Goexit; a panic goes on up once the rollback has run.
func (s *Store) inTx(ctx context.Context, fn func(ctx context.Context, tx *pgTx) error) (err error) {
	if ctx.Value(txKey{}) != nil {
		return store.ErrNested
	}
	if s.closed.Load() {
		return errClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ptx, err := s.pool.BeginTx(ctx, s.txOptions())
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("pgstore: begin: %w", err)
	}
	tx := &pgTx{s: s, tx: ptx}
	finished := false
	// No recover: a panic goes on up once the deferred rollback has run, and
	// runtime.Goexit takes the same path.
	defer func() {
		if !finished || err != nil {
			rollback(ctx, ptx)
		}
		tx.done.Store(true)
	}()
	err = fn(context.WithValue(ctx, txKey{}, tx), tx)
	finished = true
	if err != nil {
		return tx.bodyErr(err)
	}
	if err = ptx.Commit(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return tx.bodyErr(fmt.Errorf("pgstore: commit: %w", err))
	}
	return nil
}

// rollbackTimeout bounds a rollback, which runs after the caller's ctx may
// have ended.
const rollbackTimeout = 10 * time.Second

// rollbackContext is the ctx a rollback runs on: it outlives ctx, so a body
// whose ctx was cancelled still rolls back, and it ends after
// rollbackTimeout, so a lost connection cannot hold the caller until the
// kernel gives up on it.
func rollbackContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
}

// rollback ends tx. A failed or timed-out rollback closes the connection,
// and PostgreSQL ends the transaction with it, so there is nothing left to
// undo; after a commit there is nothing to roll back.
func rollback(ctx context.Context, tx pgx.Tx) {
	rctx, cancel := rollbackContext(ctx)
	defer cancel()
	_ = tx.Rollback(rctx)
}

// bodyErr is the error InTx returns for a transaction that did not commit:
// the body's own error, wrapped in store.ErrConflict when the transaction
// lost a race with another (a deadlock or a serialization failure).
func (tx *pgTx) bodyErr(err error) error {
	if errors.Is(err, store.ErrConflict) {
		return err
	}
	if tx.conflict.Load() || isConflict(err) {
		return fmt.Errorf("%w: %w", store.ErrConflict, err)
	}
	return err
}

func isConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == codeDeadlock || pgErr.Code == codeSerializationFailure)
}

// live is the error of a call on the transaction: store.ErrTxDone once its
// InTx has returned.
func (tx *pgTx) live() error {
	if tx.done.Load() {
		return store.ErrTxDone
	}
	return nil
}

// fail maps the error of the statement op to what a method of pgTx returns.
func (tx *pgTx) fail(ctx context.Context, op string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case codeUniqueViolation:
			return fmt.Errorf("%w: %s: %s", store.ErrDuplicate, op, pgErr.Detail)
		case codeDeadlock, codeSerializationFailure:
			tx.conflict.Store(true)
		case codeInFailedTransaction:
			return fmt.Errorf("pgstore: %s: an earlier statement of the transaction failed, so the transaction has ended: %w", op, err)
		}
	}
	switch {
	case errors.Is(err, pgx.ErrTxClosed):
		return store.ErrTxDone
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return fmt.Errorf("pgstore: %s: %w", op, err)
}

// checkLength refuses an id longer than store.MaxIDBytes, naming its
// length, before a statement sends it: an index entry derived from a longer
// one could exceed what PostgreSQL's btree holds, and a failed
// statement would end the transaction.
func checkLength(what, s string) error {
	if len(s) > store.MaxIDBytes {
		return fmt.Errorf("pgstore: %s of %d bytes is longer than the %d allowed", what, len(s), store.MaxIDBytes)
	}
	return nil
}

// sql puts the quoted schema identifier where a statement says {{schema}}.
func (tx *pgTx) sql(q string) string {
	return strings.ReplaceAll(q, "{{schema}}", tx.s.schema)
}

// exec runs a statement that returns no rows.
func (tx *pgTx) exec(ctx context.Context, op, q string, args ...any) (pgconn.CommandTag, error) {
	if err := tx.live(); err != nil {
		return pgconn.CommandTag{}, err
	}
	tag, err := tx.tx.Exec(ctx, tx.sql(q), args...)
	if err != nil {
		return tag, tx.fail(ctx, op, err)
	}
	return tag, nil
}

// row is what a scan function reads one row from: pgx.Row or pgx.Rows.
type row interface {
	Scan(dest ...any) error
}

// queryOne runs a statement that returns at most one row; false when it
// returns none.
func queryOne[T any](ctx context.Context, tx *pgTx, op, q string, scan func(row) (T, error), args ...any) (T, bool, error) {
	var zero T
	if err := tx.live(); err != nil {
		return zero, false, err
	}
	v, err := scan(tx.tx.QueryRow(ctx, tx.sql(q), args...))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return zero, false, nil
	case err != nil:
		return zero, false, tx.fail(ctx, op, err)
	}
	return v, true, nil
}

// queryAll runs a statement and scans every row it returns.
func queryAll[T any](ctx context.Context, tx *pgTx, op, q string, scan func(row) (T, error), args ...any) ([]T, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	rows, err := tx.tx.Query(ctx, tx.sql(q), args...)
	if err != nil {
		return nil, tx.fail(ctx, op, err)
	}
	defer rows.Close()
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
func count(ctx context.Context, tx *pgTx, op, q string, args ...any) (int, error) {
	n, _, err := queryOne(ctx, tx, op, q, func(r row) (int, error) {
		var n int
		err := r.Scan(&n)
		return n, err
	}, args...)
	return n, err
}
