package pgstore_test

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// The environment the restart test gives the child engine it runs as this
// test binary. With childPointEnv unset the binary is an ordinary test run.
const (
	childPointEnv   = "SEKAISEN_RESTART_POINT"
	childDSNEnv     = "SEKAISEN_RESTART_DSN"
	childSchemaEnv  = "SEKAISEN_RESTART_SCHEMA"
	childHarnessEnv = "SEKAISEN_RESTART_HARNESS"
)

// The kill points, in the order the dispatch of a turn reaches them.
const (
	// killBeforeStart: the dispatch is recorded, the harness has not
	// accepted the turn.
	killBeforeStart = 1
	// killAfterAccept: the harness accepted the turn, the engine has not
	// recorded it.
	killAfterAccept = 2
	// killWhileRunning: the turn is recorded and running; the next harness
	// knows it.
	killWhileRunning = 3
	// killForgotten: the same, but the next harness does not know the turn.
	killForgotten = 4
	// killInTx: inside the transaction that records the turn, after its
	// turn_started transition is written and before it commits.
	killInTx = 5
)

const restartPipeline = "testdata/restart/pipeline.yaml"

// childCallTimeout is the child's call timeout: long, so a call held at a
// kill point is never abandoned.
const childCallTimeout = time.Hour

// restartSecret is the token secret of the child and of the engine that
// takes over from it: one fixed secret, so a turn sent again after the
// restart keeps its turn key.
var restartSecret = []byte(strings.Repeat("r", token.MinSecretBytes))

// restartInputs are the inputs of the run each restart case starts.
var restartInputs = map[string]any{"topic": "restart"}

// restartTables are the tables the restart test adds to its schema: the
// markers a child writes when it reaches its kill point, and every turn the
// child's harness accepted, so both outlive the child.
const restartTables = `
CREATE TABLE %[1]s.markers (
	point int NOT NULL,
	turn_key text NOT NULL,
	adapter_run_id text NOT NULL,
	transition_id bigint NOT NULL
);
CREATE TABLE %[1]s.harness_keys (
	seq bigserial PRIMARY KEY,
	turn_key text NOT NULL,
	adapter_run_id text NOT NULL
)`

// childPanic ends the child at once with the reason, which the parent shows.
func childPanic(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "restart child: "+format+"\n", args...)
	os.Exit(3)
}

// hang blocks forever: the child stays at its kill point until the parent
// kills it, or the binary's own timeout ends it. It never waits on a call's
// context, which the engine bounds, since an abandoned call would record
// more than the kill point allows.
func hang() {
	select {}
}

// marker writes the child's marker row, outside any engine transaction.
type marker struct {
	pool   *pgxpool.Pool
	schema string
	point  int
}

func (m marker) write(turnKey, adapterRunID string, transitionID int64) {
	_, err := m.pool.Exec(context.Background(),
		"INSERT INTO "+m.schema+".markers (point, turn_key, adapter_run_id, transition_id) VALUES ($1, $2, $3, $4)",
		m.point, turnKey, adapterRunID, transitionID)
	if err != nil {
		childPanic("write the marker: %v", err)
	}
}

// recordingHarness is the child's harness: a fake whose every accepted turn
// is written to harness_keys before StartTurn returns it, so the turns the
// child's harness holds survive the child.
type recordingHarness struct {
	*fakeharness.Harness
	m marker
}

func (h *recordingHarness) StartTurn(ctx context.Context, p adapter.StartTurn) (string, error) {
	runID, err := h.Harness.StartTurn(ctx, p)
	if err != nil {
		return runID, err
	}
	if _, err := h.m.pool.Exec(context.Background(),
		"INSERT INTO "+h.m.schema+".harness_keys (turn_key, adapter_run_id) VALUES ($1, $2)",
		p.IdempotencyKey, runID); err != nil {
		childPanic("record the turn %s: %v", p.IdempotencyKey, err)
	}
	if h.m.point == killAfterAccept {
		h.m.write(p.IdempotencyKey, runID, 0)
		hang()
	}
	return runID, nil
}

// killStore is the store of the child at killInTx: inside the first
// transaction that writes a turn_started transition, it writes the marker
// once that transition is in, and hangs before the transaction commits.
type killStore struct {
	store.Store
	m    marker
	once atomic.Bool
}

func (s *killStore) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return s.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		return fn(ctx, &killTx{Tx: tx, s: s})
	})
}

type killTx struct {
	store.Tx
	s *killStore
}

func (tx *killTx) AppendTransition(ctx context.Context, t store.Transition) (int64, error) {
	id, err := tx.Tx.AppendTransition(ctx, t)
	if err == nil && t.Event == "turn_started" && tx.s.once.CompareAndSwap(false, true) {
		tx.s.m.write("", "", id)
		hang()
	}
	return id, err
}

// TestRestartChild is the child engine of TestRestart, run as this test
// binary with the kill point in the environment; without it, it returns at
// once. It starts one run of the restart pipeline and runs the engine until
// it reaches its kill point, where it writes its marker and hangs until the
// parent kills it.
func TestRestartChild(_ *testing.T) {
	pointText := os.Getenv(childPointEnv)
	if pointText == "" {
		return
	}
	point, err := strconv.Atoi(pointText)
	if err != nil || point < killBeforeStart || point > killInTx {
		childPanic("kill point %q", pointText)
	}
	ctx := context.Background()
	schema := os.Getenv(childSchemaEnv)
	st, err := pgstore.Open(ctx, adminPool, pgstore.Options{Schema: schema, Harness: os.Getenv(childHarnessEnv)})
	if err != nil {
		childPanic("open: %v", err)
	}
	m := marker{pool: adminPool, schema: pgx.Identifier{schema}.Sanitize(), point: point}
	var s store.Store = st
	if point == killInTx {
		s = &killStore{Store: st, m: m}
	}
	h := &recordingHarness{Harness: fakeharness.New(), m: m}
	switch point {
	case killBeforeStart:
		h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
			m.write(p.IdempotencyKey, "", 0)
			hang()
			return nil
		})
	case killWhileRunning, killForgotten:
		h.BeforeRead(func(_ context.Context, runID string) error {
			m.write("", runID, 0)
			hang()
			return nil
		})
	}
	def, err := format.Load(restartPipeline)
	if err != nil || len(def.Problems) > 0 {
		childPanic("load %s: %v %q", restartPipeline, err, def.Problems)
	}
	e, err := engine.New(engine.Options{
		Store: s, Harness: h, Definitions: oneDefinition{def},
		TickInterval: 20 * time.Millisecond, CallTimeout: childCallTimeout, TokenSecret: restartSecret,
		OnError: func(msg string, err error) { fmt.Fprintln(os.Stderr, "restart child reported:", msg, err) },
	})
	if err != nil {
		childPanic("engine: %v", err)
	}
	if _, err := e.StartRun(ctx, "restart", restartInputs, engine.StartOptions{}); err != nil {
		childPanic("start the run: %v", err)
	}
	// Run returns only when its ctx ends, which this one never does: the
	// child ends killed at its kill point.
	err = e.Run(ctx)
	childPanic("Run returned before the kill point: %v", err)
}
