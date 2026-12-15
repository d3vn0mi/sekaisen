package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/cli"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

type singleDef struct{ l *format.Loaded }

func (d singleDef) Current(id string) (*format.Loaded, bool) {
	return d.l, id == d.l.Def.ID
}

func buildCLI(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "sekaisen")
	cmd := exec.Command("go", "build", "-o", bin, "../cmd/sekaisen") //nolint:gosec // test builds local cmd
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/sekaisen: %v\n%s", err, out)
	}
	return bin
}

func seedSQLiteRun(t *testing.T) (dbPath, runID string) {
	t.Helper()
	ctx := context.Background()
	dbPath = filepath.Join(t.TempDir(), "state.db")

	st, err := sqlitestore.Open(ctx, dbPath, sqlitestore.Options{Harness: "cli@test"})
	if err != nil {
		t.Fatalf("sqlitestore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	def, err := format.Load("../store/pgstore/testdata/engines/pipeline.yaml")
	if err != nil || len(def.Problems) > 0 {
		t.Fatalf("format.Load: %v %q", err, def.Problems)
	}
	secret := []byte(strings.Repeat("c", token.MinSecretBytes))
	e, err := engine.New(engine.Options{
		Store: st, Harness: fakeharness.New(), Definitions: singleDef{def},
		TickInterval: 20 * time.Millisecond, TokenSecret: secret,
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	runID, err = e.StartRun(ctx, "engines", map[string]any{"topic": "cli"}, engine.StartOptions{})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	return dbPath, runID
}

func runBin(bin string, args ...string) (stdout, stderr string, code int) {
	cmd := exec.Command(bin, args...) //nolint:gosec // test runs built local binary
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	return outBuf.String(), errBuf.String(), code
}

func TestCLISQLiteEndToEnd(t *testing.T) {
	bin := buildCLI(t)
	dbPath, runID := seedSQLiteRun(t)
	storeArg := "sqlite:" + dbPath

	// runs text
	out, errOut, code := runBin(bin, "runs", "--store", storeArg)
	if code != 0 {
		t.Fatalf("runs exit %d, stderr=%s", code, errOut)
	}
	if !strings.Contains(out, runID) || !strings.Contains(out, "engines") {
		t.Fatalf("runs output missing run: %q", out)
	}

	// runs JSON
	out, errOut, code = runBin(bin, "runs", "--store", storeArg, "--json")
	if code != 0 {
		t.Fatalf("runs --json exit %d, stderr=%s", code, errOut)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("runs --json unmarshal: %v (%s)", err, out)
	}
	if len(rows) != 1 || rows[0]["run_id"] != runID {
		t.Fatalf("runs --json = %+v, want [%s]", rows, runID)
	}

	// status text
	out, errOut, code = runBin(bin, "status", runID, "--store", storeArg)
	if code != 0 {
		t.Fatalf("status exit %d, stderr=%s", code, errOut)
	}
	if !strings.Contains(out, runID) || !strings.Contains(out, "draft") {
		t.Fatalf("status output unexpected: %q", out)
	}

	// status JSON + Mermaid
	out, errOut, code = runBin(bin, "status", runID, "--store", storeArg, "--json", "--mermaid")
	if code != 0 {
		t.Fatalf("status --json --mermaid exit %d, stderr=%s", code, errOut)
	}
	var view map[string]any
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatalf("status --json unmarshal: %v (%s)", err, out)
	}
	if m, _ := view["mermaid"].(string); !strings.Contains(m, "stateDiagram-v2") {
		t.Fatalf("status --mermaid missing stateDiagram-v2: %q", m)
	}

	// sqlite:// prefix also works.
	out, errOut, code = runBin(bin, "runs", "--store", "sqlite://"+dbPath)
	if code != 0 || !strings.Contains(out, runID) {
		t.Fatalf("runs sqlite:// exit %d out=%q err=%q", code, out, errOut)
	}
}

// The same commands in process, where the SQLite branch counts for coverage.
func TestCLISQLiteInProcess(t *testing.T) {
	dbPath, runID := seedSQLiteRun(t)
	missing := filepath.Join(t.TempDir(), "missing.db")
	run := func(cmd func(context.Context, []string, cli.IO, cli.Options) int, args ...string) (string, string, int) {
		var out, errOut bytes.Buffer
		code := cmd(t.Context(), args, cli.IO{Out: &out, Err: &errOut}, cli.Options{})
		return out.String(), errOut.String(), code
	}

	out, errOut, code := run(cli.Runs, "--store", "sqlite:"+dbPath)
	if code != 0 || !strings.Contains(out, runID) {
		t.Fatalf("runs exit %d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = run(cli.Status, runID, "--store", "sqlite:"+dbPath)
	if code != 0 || !strings.Contains(out, runID) {
		t.Fatalf("status exit %d out=%q err=%q", code, out, errOut)
	}

	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"--store", "sqlite:"}, 2, "must not be empty"},
		{[]string{"--store", "sqlite:" + missing, "--schema", "s"}, 2, "--schema and --owner"},
		{[]string{"--store", "sqlite:" + missing, "--owner", ""}, 2, "--schema and --owner"},
		{[]string{"--store", "sqlite:" + missing}, 1, missing + ": error store "},
	} {
		if _, errOut, code := run(cli.Runs, tc.args...); code != tc.code || !strings.Contains(errOut, tc.want) {
			t.Errorf("runs %q: exit %d stderr %q, want %d and %q", tc.args, code, errOut, tc.code, tc.want)
		}
	}
}

func TestCLISQLiteRefusals(t *testing.T) {
	bin := buildCLI(t)
	missing := filepath.Join(t.TempDir(), "missing.db")

	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{"empty path", []string{"runs", "--store", "sqlite:"}, 2, "must not be empty"},
		{"empty url", []string{"runs", "--store", "sqlite://"}, 2, "must not be empty"},
		{"memory", []string{"runs", "--store", "sqlite::memory:"}, 2, "in-memory"},
		{"schema refused", []string{"runs", "--store", "sqlite:" + missing, "--schema", "s"}, 2, "--schema and --owner"},
		{"owner refused", []string{"runs", "--store", "sqlite:" + missing, "--owner", "o"}, 2, "--schema and --owner"},
		{"missing file", []string{"runs", "--store", "sqlite:" + missing}, 1, missing + ": error store "},
		{"status schema refused", []string{"status", "r1", "--store", "sqlite:" + missing, "--schema", "s"}, 2, "--schema and --owner"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errOut, code := runBin(bin, tc.args...)
			if code != tc.wantCode {
				t.Fatalf("exit %d, want %d (stderr: %s)", code, tc.wantCode, errOut)
			}
			if !strings.Contains(errOut, tc.wantErr) {
				t.Fatalf("stderr = %q, want substring %q", errOut, tc.wantErr)
			}
		})
	}
}
