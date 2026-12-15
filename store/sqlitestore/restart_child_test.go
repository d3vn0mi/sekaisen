package sqlitestore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

const (
	childPointEnv   = "SEKAISEN_SQLITE_RESTART_POINT"
	childDBPathEnv  = "SEKAISEN_SQLITE_RESTART_DB"
	childMarkerEnv  = "SEKAISEN_SQLITE_RESTART_MARKER"
	childKeysEnv    = "SEKAISEN_SQLITE_RESTART_KEYS"
	childHarnessEnv = "SEKAISEN_SQLITE_RESTART_HARNESS"
)

const (
	killBeforeStart  = 1
	killAfterAccept  = 2
	killWhileRunning = 3
	killForgotten    = 4
	killInTx         = 5
)

const (
	restartPipeline  = "../pgstore/testdata/restart/pipeline.yaml"
	childCallTimeout = time.Hour
)

var (
	restartSecret = []byte(strings.Repeat("r", token.MinSecretBytes))
	restartInputs = map[string]any{"topic": "restart"}
)

type markerRecord struct {
	Point        int    `json:"point"`
	TurnKey      string `json:"turn_key"`
	AdapterRunID string `json:"adapter_run_id"`
	TransitionID int64  `json:"transition_id"`
}

type keyRecord struct {
	TurnKey      string `json:"turn_key"`
	AdapterRunID string `json:"adapter_run_id"`
}

func childFail(msg string, args ...any) {
	fmt.Fprintf(os.Stderr, "restart child: "+msg+"\n", args...)
	os.Exit(3)
}

func hang() {
	select {}
}

func appendJSONLine(path string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		childFail("marshal: %v", err)
	}
	b = append(b, '\n')
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|os.O_SYNC, 0o600) //nolint:gosec // test scratch file path from env
	if err != nil {
		childFail("open %s: %v", path, err)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		childFail("write %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		childFail("close %s: %v", path, err)
	}
}

type recordingHarness struct {
	*fakeharness.Harness
	point      int
	markerPath string
	keysPath   string
}

func (h *recordingHarness) StartTurn(ctx context.Context, p adapter.StartTurn) (string, error) {
	runID, err := h.Harness.StartTurn(ctx, p)
	if err != nil {
		return runID, err
	}
	appendJSONLine(h.keysPath, keyRecord{TurnKey: p.IdempotencyKey, AdapterRunID: runID})
	if h.point == killAfterAccept {
		appendJSONLine(h.markerPath, markerRecord{Point: h.point, TurnKey: p.IdempotencyKey, AdapterRunID: runID})
		hang()
	}
	return runID, nil
}

type killStore struct {
	store.Store
	point      int
	markerPath string
	once       atomic.Bool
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
		appendJSONLine(tx.s.markerPath, markerRecord{Point: tx.s.point, TransitionID: id})
		hang()
	}
	return id, err
}

func TestRestartChild(_ *testing.T) {
	pointText := os.Getenv(childPointEnv)
	if pointText == "" {
		return
	}
	point, err := strconv.Atoi(pointText)
	if err != nil || point < killBeforeStart || point > killInTx {
		childFail("kill point %q", pointText)
	}
	ctx := context.Background()
	dbPath := os.Getenv(childDBPathEnv)
	markerPath := os.Getenv(childMarkerEnv)
	keysPath := os.Getenv(childKeysEnv)

	st, err := sqlitestore.Open(ctx, dbPath, sqlitestore.Options{Harness: os.Getenv(childHarnessEnv)})
	if err != nil {
		childFail("open: %v", err)
	}
	var s store.Store = st
	if point == killInTx {
		s = &killStore{Store: st, point: point, markerPath: markerPath}
	}
	h := &recordingHarness{Harness: fakeharness.New(), point: point, markerPath: markerPath, keysPath: keysPath}
	switch point {
	case killBeforeStart:
		h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
			appendJSONLine(markerPath, markerRecord{Point: point, TurnKey: p.IdempotencyKey})
			hang()
			return nil
		})
	case killWhileRunning, killForgotten:
		h.BeforeRead(func(_ context.Context, runID string) error {
			appendJSONLine(markerPath, markerRecord{Point: point, AdapterRunID: runID})
			hang()
			return nil
		})
	}
	def, err := format.Load(restartPipeline)
	if err != nil || len(def.Problems) > 0 {
		childFail("load %s: %v %q", restartPipeline, err, def.Problems)
	}
	e, err := engine.New(engine.Options{
		Store: s, Harness: h, Definitions: oneDefinition{def},
		TickInterval: 20 * time.Millisecond, CallTimeout: childCallTimeout, TokenSecret: restartSecret,
		OnError: func(msg string, err error) { fmt.Fprintln(os.Stderr, "restart child reported:", msg, err) },
	})
	if err != nil {
		childFail("engine: %v", err)
	}
	if _, err := e.StartRun(ctx, "restart", restartInputs, engine.StartOptions{}); err != nil {
		childFail("start run: %v", err)
	}
	err = e.Run(ctx)
	childFail("Run returned before kill point: %v", err)
}
