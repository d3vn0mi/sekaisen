package main

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

type singleDef struct{ l *format.Loaded }

func (d singleDef) Current(id string) (*format.Loaded, bool) {
	return d.l, id == d.l.Def.ID
}

func TestSQLiteFlagValidation(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.db")
	dbPath := filepath.Join(dir, "state.db")

	st, err := sqlitestore.Open(context.Background(), dbPath, sqlitestore.Options{Harness: "mcp@test"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = st.Close()

	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{"empty path", []string{"--store", "sqlite:", "--harness", "mcp@test"}, 2, "must not be empty"},
		{"memory", []string{"--store", "sqlite::memory:", "--harness", "mcp@test"}, 2, "in-memory"},
		{"missing harness", []string{"--store", "sqlite:" + dbPath}, 2, "usage:"},
		{"schema refused", []string{"--store", "sqlite:" + dbPath, "--harness", "mcp@test", "--schema", "s"}, 2, "--schema and --owner"},
		{"owner refused", []string{"--store", "sqlite:" + dbPath, "--harness", "mcp@test", "--owner", "o"}, 2, "--schema and --owner"},
		{"empty schema refused", []string{"--store", "sqlite:" + dbPath, "--harness", "mcp@test", "--schema", ""}, 2, "--schema and --owner"},
		{"empty owner refused", []string{"--store", "sqlite:" + dbPath, "--harness", "mcp@test", "--owner", ""}, 2, "--schema and --owner"},
		{"missing file", []string{"--store", "sqlite:" + missing, "--harness", "mcp@test"}, 1, "does not exist"},
		{"harness mismatch", []string{"--store", "sqlite:" + dbPath, "--harness", "wrong@test"}, 1, "bound to harness"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errBuf bytes.Buffer
			code := run(context.Background(), tc.args, strings.NewReader(""), io.Discard, &errBuf)
			if code != tc.wantCode {
				t.Fatalf("exit %d, want %d (stderr: %s)", code, tc.wantCode, errBuf.String())
			}
			if !strings.Contains(errBuf.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want substring %q", errBuf.String(), tc.wantErr)
			}
		})
	}
}

func TestSQLiteEndToEndMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dir := t.TempDir()
	bin := filepath.Join(dir, "sekaisen-mcp")
	build := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".") //nolint:gosec // test builds local binary
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	for _, tc := range []struct {
		name  string
		agent string
	}{
		{"without_agent", ""},
		{"with_agent", "drafter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "state.db")
			const harnessName = "mcp@sqlite"
			secret := []byte(strings.Repeat("m", token.MinSecretBytes))

			st, err := sqlitestore.Open(ctx, dbPath, sqlitestore.Options{Harness: harnessName})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			def, err := format.Load("../../store/pgstore/testdata/engines/pipeline.yaml")
			if err != nil || len(def.Problems) > 0 {
				t.Fatalf("Load: %v %q", err, def.Problems)
			}
			h := fakeharness.New()
			e, err := engine.New(engine.Options{
				Store: st, Harness: h, Definitions: singleDef{def},
				TickInterval: 20 * time.Millisecond, TokenSecret: secret,
			})
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}
			runID, err := e.StartRun(ctx, "engines", map[string]any{"topic": "mcp"}, engine.StartOptions{})
			if err != nil {
				t.Fatalf("StartRun: %v", err)
			}
			// Run one tick to dispatch draft.
			if err := e.Tick(ctx); err != nil {
				t.Fatalf("Tick: %v", err)
			}
			v, err := e.Status(ctx, runID)
			if err != nil || v.Live == nil {
				t.Fatalf("Status: %v live=%v", err, v.Live)
			}
			tok := token.Derive(secret, v.Live.IdempotencyKey)

			args := []string{"--store", "sqlite:" + dbPath, "--harness", harnessName}
			if tc.agent != "" {
				args = append(args, "--agent", tc.agent)
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			session, err := client.Connect(ctx, &mcp.CommandTransport{
				Command: exec.Command(bin, args...), //nolint:gosec // test runs built local binary
			}, nil)
			if err != nil {
				t.Fatalf("mcp Connect: %v", err)
			}
			defer func() { _ = session.Close() }()

			res, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      "stage_complete",
				Arguments: map[string]any{"token": tok, "outcome": "drafted"},
			})
			if err != nil {
				t.Fatalf("CallTool stage_complete: %v", err)
			}
			if res.IsError {
				t.Fatalf("stage_complete returned error: %+v", res.Content)
			}
			tc0, ok := res.Content[0].(*mcp.TextContent)
			if !ok || !strings.Contains(tc0.Text, "Recorded outcome drafted") {
				t.Fatalf("unexpected stage_complete result: %+v", res.Content)
			}

			// Tick once so the dispatching engine opens the review gate.
			if err := e.Tick(ctx); err != nil {
				t.Fatalf("Tick after complete: %v", err)
			}
			// Verify the run advanced past draft (to review gate).
			v2, err := e.Status(ctx, runID)
			if err != nil {
				t.Fatalf("Status after complete: %v", err)
			}
			if v2.Run.CurrentStage != "review" || v2.Run.Status != store.RunInputRequired {
				t.Fatalf("run after complete = %s at %s, want input_required at review", v2.Run.Status, v2.Run.CurrentStage)
			}
		})
	}
}
