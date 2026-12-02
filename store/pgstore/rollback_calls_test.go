package pgstore_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// rollbackTracer records the ctx of every rollback a pool's connections
// send, and calls cancel when a statement containing cancelAt starts.
type rollbackTracer struct {
	mu        sync.Mutex
	cancelAt  string
	cancel    context.CancelFunc
	rollbacks []rollbackCtx
}

// rollbackCtx is what a rollback's ctx was when the rollback started, at.
type rollbackCtx struct {
	at       time.Time
	err      error
	deadline time.Time
	bounded  bool
}

func (r *rollbackTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case strings.EqualFold(strings.TrimSpace(d.SQL), "rollback"):
		deadline, bounded := ctx.Deadline()
		r.rollbacks = append(r.rollbacks, rollbackCtx{at: time.Now(), err: ctx.Err(), deadline: deadline, bounded: bounded})
	case r.cancelAt != "" && strings.Contains(d.SQL, r.cancelAt):
		r.cancel()
	}
	return ctx
}

func (r *rollbackTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// arm cancels with cancel once a statement containing at starts, and
// forgets the rollbacks seen so far.
func (r *rollbackTracer) arm(at string, cancel context.CancelFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancelAt, r.cancel, r.rollbacks = at, cancel, nil
}

// one is the one rollback seen since arm; the test fails when there was
// not exactly one, or when its ctx had ended or had no deadline within
// ten seconds of the rollback's start.
func (r *rollbackTracer) one(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.rollbacks) != 1 {
		t.Fatalf("rollbacks sent: %d, want 1", len(r.rollbacks))
	}
	rb := r.rollbacks[0]
	if rb.err != nil {
		t.Errorf("the rollback ran on the caller's ended ctx: %v", rb.err)
	}
	if !rb.bounded || rb.deadline.Sub(rb.at) > 10*time.Second || !rb.deadline.After(rb.at) {
		t.Errorf("the rollback's deadline is %v (set %v), want within 10 s of its start at %v", rb.deadline, rb.bounded, rb.at)
	}
}

// tracedPool is a pool on the container's database whose statements tr
// sees, closed when the test ends.
func tracedPool(t *testing.T, tr *rollbackTracer) *pgxpool.Pool {
	t.Helper()
	cfg := pgPool(t).Config()
	cfg.ConnConfig.Tracer = tr
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// The rollback of a transaction whose caller's ctx ended runs on a ctx of
// its own, which outlives the caller's and ends within ten seconds: both in
// InTx and in Open.
func TestRollbackCalls(t *testing.T) {
	t.Run("InTx", func(t *testing.T) {
		tr := &rollbackTracer{}
		s := openOn(t, tracedPool(t, tr), newSchema(t), harnessA)
		ctx, cancel := context.WithCancel(testCtx(t))
		defer cancel()
		tr.arm("", nil)
		err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			if _, _, err := tx.Run(ctx, "r1"); err != nil {
				return err
			}
			cancel()
			return errors.New("roll back")
		})
		if err == nil {
			t.Fatal("InTx committed")
		}
		tr.one(t)
	})

	t.Run("Open", func(t *testing.T) {
		tr := &rollbackTracer{}
		pool := tracedPool(t, tr)
		ctx, cancel := context.WithCancel(testCtx(t))
		defer cancel()
		// The caller gives up as Open asks for the schema's lock.
		tr.arm("pg_advisory_xact_lock", cancel)
		s, err := pgstore.Open(ctx, pool, pgstore.Options{Schema: newSchema(t), Harness: harnessA})
		if err == nil {
			_ = s.Close()
			t.Fatal("Open went on past its ended ctx")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Open = %v, want the caller's ended ctx", err)
		}
		tr.one(t)
	})
}

// Attach returns the error of each statement it sends, naming what it was
// doing, and goes no further.
func TestAttachStatementFails(t *testing.T) {
	schema := newSchema(t)
	open(t, schema, harnessA)
	o := pgstore.Options{Schema: schema, Harness: harnessA, Owner: adminRole()}
	for _, c := range []struct{ at, want string }{
		{"", "pgstore: attach: begin"},
		{"current_setting('server_version_num')", "read server settings"},
		{"pg_advisory_xact_lock_shared", "pgstore: attach: lock"},
		{"SELECT EXISTS (SELECT 1 FROM pg_namespace", "pgstore: attach: look for schema"},
		{"pg_get_userbyid", "pgstore: attach: check owners"},
		{"to_regclass", "look for meta"},
		{"SELECT key, value FROM", "read meta"},
	} {
		t.Run(c.want, func(t *testing.T) {
			tr := &rollbackTracer{}
			pool := tracedPool(t, tr)
			ctx, cancel := context.WithCancel(testCtx(t))
			defer cancel()
			if c.at == "" {
				cancel() // before the transaction begins
			} else {
				tr.arm(c.at, cancel)
			}
			s, err := pgstore.Attach(ctx, pool, o)
			if err == nil {
				_ = s.Close()
				t.Fatal("Attach went on past its ended ctx")
			}
			if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Attach = %v, want the ended ctx and %q", err, c.want)
			}
		})
	}
}
