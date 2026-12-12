package sqlitestore_test

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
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

type aheadClock struct {
	by atomic.Int64
}

func (c *aheadClock) Now() time.Time { return time.Now().Add(time.Duration(c.by.Load())) }

const childLease = 3 * childCallTimeout

func waitForMarker(t *testing.T, path string, timeout time.Duration) markerRecord {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path) //nolint:gosec // test temp file
		if err == nil && len(b) > 0 {
			line, _, ok := strings.Cut(string(b), "\n")
			if ok && len(line) > 0 {
				var m markerRecord
				if err := json.Unmarshal([]byte(line), &m); err != nil {
					t.Fatalf("unmarshal marker %q: %v", line, err)
				}
				return m
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for marker file %s", path)
	return markerRecord{}
}

func readKeyRecords(t *testing.T, path string) []keyRecord {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // test temp file
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("open keys file: %v", err)
	}
	defer func() { _ = f.Close() }()
	var out []keyRecord
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r keyRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("unmarshal key record: %v", err)
		}
		out = append(out, r)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan keys: %v", err)
	}
	return out
}

func runAndKillChild(t *testing.T, dbPath, markerPath, keysPath, harness string, point int) markerRecord {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRestartChild$") //nolint:gosec // re-executes current test binary
	cmd.Env = append(os.Environ(),
		childPointEnv+"="+strconv.Itoa(point),
		childDBPathEnv+"="+dbPath,
		childMarkerEnv+"="+markerPath,
		childKeysEnv+"="+keysPath,
		childHarnessEnv+"="+harness,
	)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	m := waitForMarker(t, markerPath, 15*time.Second)
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL child: %v", err)
	}
	_ = cmd.Wait()
	if m.Point != point {
		t.Fatalf("marker point = %d, want %d (stderr: %s)", m.Point, point, stderr.String())
	}
	return m
}

func TestRestartKillPoints(t *testing.T) {
	def, err := format.Load(restartPipeline)
	if err != nil || len(def.Problems) > 0 {
		t.Fatalf("load %s: %v %q", restartPipeline, err, def.Problems)
	}

	cases := []struct {
		name  string
		point int
	}{
		{"before_start", killBeforeStart},
		{"after_accept", killAfterAccept},
		{"while_running_known", killWhileRunning},
		{"while_running_forgotten", killForgotten},
		{"mid_tx_uncommitted", killInTx},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "restart.db")
			markerPath := filepath.Join(dir, "marker.jsonl")
			keysPath := filepath.Join(dir, "keys.jsonl")
			const harnessName = "restart@sqlite"

			m := runAndKillChild(t, dbPath, markerPath, keysPath, harnessName, tc.point)
			childKeys := readKeyRecords(t, keysPath)

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			st, err := sqlitestore.Open(ctx, dbPath, sqlitestore.Options{Harness: harnessName})
			if err != nil {
				t.Fatalf("reopen after SIGKILL: %v", err)
			}
			defer func() { _ = st.Close() }()

			// For mid_tx_uncommitted, verify the uncommitted turn_started transition did NOT persist.
			if tc.point == killInTx {
				if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
					runs, err := tx.ListRuns(ctx, store.RunFilter{Limit: 10})
					if err != nil || len(runs) != 1 {
						t.Fatalf("runs = %d err=%v, want 1", len(runs), err)
					}
					ts, err := tx.Transitions(ctx, runs[0].ID, 0)
					if err != nil {
						return err
					}
					for _, tr := range ts {
						if tr.ID == m.TransitionID {
							t.Fatalf("uncommitted transition id %d persisted after SIGKILL!", tr.ID)
						}
					}
					return nil
				}); err != nil {
					t.Fatalf("verify rollback: %v", err)
				}
			}

			// Adopt any turn the child's harness accepted, except for
			// killForgotten where the harness lost the turn.
			h := fakeharness.New()
			if tc.point != killForgotten {
				for _, k := range childKeys {
					h.Adopt(k.TurnKey, k.AdapterRunID)
				}
			}

			clock := &aheadClock{}
			if tc.point == killBeforeStart || tc.point == killAfterAccept || tc.point == killInTx {
				// Advance past the dead child's reservation lease so the
				// restarted engine recovers the turn immediately.
				clock.by.Store(int64(childLease + time.Second))
			}
			if tc.point == killForgotten {
				// Advance past one call timeout so a turn the next harness
				// does not know is classified as lost rather than re-polled.
				clock.by.Store(int64(engine.DefaultCallTimeout))
			}

			e, err := engine.New(engine.Options{
				Store: st, Harness: h, Definitions: oneDefinition{def},
				Clock: clock, TickInterval: 20 * time.Millisecond, TokenSecret: restartSecret,
			})
			if err != nil {
				t.Fatalf("new engine: %v", err)
			}
			engDone := make(chan struct{})
			go func() {
				defer close(engDone)
				_ = e.Run(ctx)
			}()

			// Drive the single run to completion.
			var runID string
			if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
				runs, err := tx.ListRuns(ctx, store.RunFilter{Limit: 10})
				if err != nil || len(runs) != 1 {
					t.Fatalf("runs = %d err=%v, want 1", len(runs), err)
				}
				runID = runs[0].ID
				return nil
			}); err != nil {
				t.Fatalf("find run: %v", err)
			}

			completed := map[string]bool{}
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				v, err := e.Status(ctx, runID)
				if err != nil {
					t.Fatalf("Status: %v", err)
				}
				if v.Run.Status == store.RunCompleted {
					break
				}
				if v.Live != nil && v.Live.State == store.StateInputRequired && v.Gate != nil && v.Gate.ResolvedBy == "" && !completed[v.Live.ID] {
					if err := e.ResolveGate(ctx, engine.GateAnswer{StageRunID: v.Live.ID, Outcome: "approve", By: "op"}); err != nil {
						t.Fatalf("ResolveGate: %v", err)
					}
					completed[v.Live.ID] = true
				} else if v.Live != nil && v.Live.State == store.StateWorking && v.Live.AdapterRunID != "" && !completed[v.Live.ID] && !(tc.point == killForgotten && v.Live.Stage == "draft" && v.Live.Attempt == 1) {
					res, err := e.Complete(ctx, engine.CompleteParams{
						Token:       token.Derive(restartSecret, v.Live.IdempotencyKey),
						Outcome:     stageOutcomes[v.Live.Stage],
						CallerAgent: stageAgents[v.Live.Stage],
					})
					if err != nil {
						t.Fatalf("Complete: %v", err)
					}
					if res.OK {
						h.SetOutcome(v.Live.AdapterRunID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
						completed[v.Live.ID] = true
					}
				}
				select {
				case <-ctx.Done():
					t.Fatalf("timed out finishing run %s (last status %s)", runID, v.Run.Status)
				case <-ticker.C:
				}
			}
			cancel()
			<-engDone
		})
	}
}
