package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const runsBody = `{"runs":[` +
	`{"id":"r_2","pipeline":"demo","def_hash":"h","status":"input_required","stage":"review","priority":0,"created_at":"2026-12-30T10:00:00Z","updated_at":"2026-12-30T10:05:00.5Z"},` +
	`{"id":"r_1","pipeline":"demo\u001b[2J","def_hash":"h","status":"completed","stage":"done","priority":0,"created_at":"2026-12-30T09:00:00Z","updated_at":"2026-12-30T09:30:00Z","ended_at":"2026-12-30T09:30:00Z"}]}`

func TestRunsOverSocket(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{"GET /v1/runs": {200, runsBody}})
	code, out, errs := runCmd("runs", "--control", f.socket)
	want := "r_2 demo input_required review 2026-12-30T10:05:00.500Z\n" +
		"r_1 demo[2J completed done 2026-12-30T09:30:00.000Z\n"
	if code != 0 || errs != "" || out != want {
		t.Fatalf("exit %d, out %q, err %q", code, out, errs)
	}
	code, out, _ = runCmd("runs", "--control", f.socket, "--json", "--status", "working,input_required", "--limit", "200")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 2 {
		t.Fatalf("json %q: %v", out, err)
	}
	if rows[0]["run_id"] != "r_2" || rows[0]["current_stage"] != "review" || rows[0]["updated_at"] != "2026-12-30T10:05:00.500Z" ||
		len(rows[0]) != 5 {
		t.Errorf("row = %v", rows[0])
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) != 2 {
		t.Fatalf("calls %v", f.seen)
	}
}

// The query carries the statuses and the limit; the CLI's own default limit
// is sent, so both forms list as many runs.
func TestRunsOverSocketQuery(t *testing.T) {
	var got []string
	var mu sync.Mutex
	sock := serveFunc(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.URL.RawQuery)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"runs":[]}`)
	})
	if code, out, errs := runCmd("runs", "--control", sock); code != 0 || out != "" || errs != "" {
		t.Fatalf("exit %d, %q, %q", code, out, errs)
	}
	if code, _, _ := runCmd("runs", "--control", sock, "--status", "working", "--status", "failed", "--limit", "007"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != "limit=20" || got[1] != "limit=7&status=working%2Cfailed" {
		t.Errorf("queries %q", got)
	}
}

func TestRunsOverSocketUsage(t *testing.T) {
	for _, c := range []struct {
		argv []string
		want string
	}{
		{[]string{"runs", "--control", "s", "--store", "x"}, "--control excludes --store, --schema and --owner\nusage: " + runsUsage + "\n"},
		{[]string{"runs", "--control", "s", "--schema", "x"}, "--control excludes --store, --schema and --owner\nusage: " + runsUsage + "\n"},
		{[]string{"runs", "--control", "s", "--owner", "x"}, "--control excludes --store, --schema and --owner\nusage: " + runsUsage + "\n"},
		{[]string{"runs", "--control", "s", "--limit", "201"}, "--limit must be at most 200 with --control\nusage: " + runsUsage + "\n"},
		{[]string{"runs", "--control", "s", "--status", "nope"}, "unknown status \"nope\"; one of working, input_required, completed, failed, canceled\nusage: " + runsUsage + "\n"},
		{[]string{"runs", "--control", "s", "x"}, "usage: " + runsUsage + "\n"},
		{[]string{"runs", "--control", ""}, "usage: " + runsUsage + "\n"},
	} {
		code, out, errs := runCmd(c.argv...)
		if code != 2 || out != "" || errs != c.want {
			t.Errorf("%q: exit %d, out %q, err %q", c.argv, code, out, errs)
		}
	}
}

func TestRunsOverSocketFails(t *testing.T) {
	code, out, errs := runCmd("runs", "--control", filepath.Join(t.TempDir(), "none.sock"))
	if code != 1 || out != "" || !strings.HasPrefix(errs, "sekaisen: serve: the control socket ") {
		t.Errorf("exit %d, %q, %q", code, out, errs)
	}
}

const viewBody = `{"run":{"id":"r_1","pipeline":"demo","def_hash":"0123456789abcdef","status":"input_required","stage":"review",` +
	`"priority":0,"created_at":"2026-12-30T10:00:00Z","updated_at":"2026-12-30T10:05:00Z"},` +
	`"live":{"id":"s_2","stage":"review","attempt":1,"visit":1,"state":"input_required","wait_reason":"gate","created_at":"2026-12-30T10:04:00Z"},` +
	`"gate":{"kind":"operator","prompt":"Ship\u001b[31m?","outcomes":["approve","reject"]},` +
	`"transitions":[` +
	`{"id":1,"to":"working","event":"run_created","actor":"api","at":"2026-12-30T10:00:00Z"},` +
	`{"id":2,"stage_run_id":"s_1","from":"working","to":"completed","event":"stage_completed","outcome":"built","actor":"agent:builder","at":"2026-12-30T10:04:00Z"},` +
	`{"id":3,"stage_run_id":"s_2","to":"input_required","event":"gate_opened","actor":"engine","at":"2026-12-30T10:04:00Z"}]}`

func TestStatusOverSocket(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{"GET /v1/runs/r_1": {200, viewBody}})
	code, out, errs := runCmd("status", "r_1", "--control", f.socket)
	want := `run: r_1
pipeline: demo (0123456789ab)
status: input_required
stage: review
created: 2026-12-30T10:00:00.000Z
updated: 2026-12-30T10:05:00.000Z

live: review input_required attempt 1 visit 1
  wait_reason: gate
  deadline: -

gate: Ship[31m?
  outcomes: approve, reject
  remind_at: -

transitions (last 3):
  run: - → working run_created api
  s_1: working → completed stage_completed [built] agent:builder
  review: - → input_required gate_opened engine
`
	if code != 0 || errs != "" || out != want {
		t.Fatalf("exit %d, err %q, out:\n%s", code, errs, out)
	}
	code, out, _ = runCmd("status", "r_1", "--control", f.socket, "--json")
	var v map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &v) != nil {
		t.Fatalf("exit %d, %q", code, out)
	}
	if run, _ := v["run"].(map[string]any); run["id"] != "r_1" || len(v["transitions"].([]any)) != 3 {
		t.Errorf("json = %v", v)
	}
}

func TestStatusOverSocketQuestion(t *testing.T) {
	body := strings.Replace(viewBody, `"gate":{"kind":"operator","prompt":"Ship\u001b[31m?","outcomes":["approve","reject"]},`,
		`"question":"Which branch?",`, 1)
	f := newFakeServe(t, map[string][2]any{"GET /v1/runs/r_1": {200, body}})
	code, out, _ := runCmd("status", "r_1", "--control", f.socket)
	if code != 0 || !strings.Contains(out, "  deadline: -\n  question: Which branch?\n\ntransitions") || strings.Contains(out, "gate:") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

func TestStatusOverSocketUnknown(t *testing.T) {
	f := newFakeServe(t, nil)
	code, out, errs := runCmd("status", "r_9", "--control", f.socket)
	if code != 1 || out != "" || errs != "run r_9 not found\n" {
		t.Errorf("exit %d, %q, %q", code, out, errs)
	}
}

func TestStatusOverSocketUsage(t *testing.T) {
	for _, c := range []struct {
		argv []string
		want string
	}{
		{[]string{"status", "r", "--control", "s", "--store", "x"}, "--control excludes --store, --schema and --owner\n"},
		{[]string{"status", "r", "--control", "s", "--owner", "x"}, "--control excludes --store, --schema and --owner\n"},
		{[]string{"status", "r", "--control", "s", "--mermaid"}, "sekaisen: --mermaid needs --store\n"},
		{[]string{"status", "--control", "s"}, ""},
		{[]string{"status", "r", "--control", "s", "--interval", "5s"}, "sekaisen: --interval needs --follow\n"},
	} {
		code, out, errs := runCmd(c.argv...)
		if code != 2 || out != "" || errs != c.want+"usage: "+statusUsage+"\n" {
			t.Errorf("%q: exit %d, out %q, err %q", c.argv, code, out, errs)
		}
	}
}

// serveFunc serves h on a fresh Unix socket and returns its path.
func serveFunc(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "c.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: time.Minute, Handler: h}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// followServe answers GET /v1/runs/r_1 with the views in turn, the last one
// for every read after it.
func followServe(t *testing.T, views ...string) string {
	t.Helper()
	var mu sync.Mutex
	n := 0
	return serveFunc(t, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		v := views[min(n, len(views)-1)]
		n++
		mu.Unlock()
		_, _ = io.WriteString(w, v)
	})
}

// view is a run view with the status and the transitions numbered ids.
func view(status string, ended bool, ids ...int) string {
	var ts []string
	for _, id := range ids {
		ts = append(ts, fmt.Sprintf(`{"id":%d,"stage_run_id":"s_1","to":"working","event":"e%d","actor":"engine","at":"2026-12-30T10:00:00Z"}`, id, id))
	}
	end := ""
	if ended {
		end = `,"ended_at":"2026-12-30T11:00:00Z"`
	}
	return `{"run":{"id":"r_1","pipeline":"demo","def_hash":"h","status":"` + status + `","stage":"build","priority":0,` +
		`"created_at":"2026-12-30T10:00:00Z","updated_at":"2026-12-30T10:00:00Z"` + end + `},"transitions":[` + strings.Join(ts, ",") + `]}`
}

func TestStatusOverSocketFollow(t *testing.T) {
	fastFollow(t)
	sock := followServe(t, view("working", false, 1, 2), view("working", false, 1, 2, 3), view("completed", true, 2, 3, 4))
	code, out, errs := runCmd("status", "r_1", "--control", sock, "--follow")
	if code != 0 || errs != "" {
		t.Fatalf("exit %d, %q", code, errs)
	}
	if !strings.HasSuffix(out, "transitions (last 2):\n  s_1: - → working e1 engine\n  s_1: - → working e2 engine\n"+
		"  s_1: - → working e3 engine\n  s_1: - → working e4 engine\n") {
		t.Errorf("out:\n%s", out)
	}
	code, out, _ = runCmd("status", "r_1", "--control", sock, "--follow", "--json")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 0 || len(lines) != 1 {
		// The server is at its last view now: the run has ended, and the
		// follow prints the view only.
		t.Fatalf("exit %d, %q", code, out)
	}
	sock = followServe(t, view("working", false, 1), view("completed", true, 1, 2))
	code, out, _ = runCmd("status", "r_1", "--control", sock, "--follow", "--json")
	lines = strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	var tr map[string]any
	if code != 0 || len(lines) != 2 || json.Unmarshal([]byte(lines[1]), &tr) != nil || tr["event"] != "e2" {
		t.Errorf("exit %d, %q", code, out)
	}
}

// Between two reads more transitions came than one view holds: the follow
// says some are not shown.
func TestStatusOverSocketFollowGap(t *testing.T) {
	fastFollow(t)
	ids := make([]int, 0, 20)
	for i := 30; i < 50; i++ {
		ids = append(ids, i)
	}
	sock := followServe(t, view("working", false, 1, 2), view("completed", true, ids...))
	code, out, errs := runCmd("status", "r_1", "--control", sock, "--follow")
	if code != 0 || errs != "sekaisen: more transitions came between two reads than a view holds; some are not shown\n" ||
		!strings.HasSuffix(out, "e49 engine\n") {
		t.Errorf("exit %d, err %q, out:\n%s", code, errs, out)
	}
}

func TestStatusOverSocketFollowFails(t *testing.T) {
	fastFollow(t)
	var mu sync.Mutex
	n := 0
	sock := serveFunc(t, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		n++
		first := n == 1
		mu.Unlock()
		if first {
			_, _ = io.WriteString(w, view("working", false, 1))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"kind":"refused","message":"the store is unavailable"}}`)
	})
	code, out, errs := runCmd("status", "r_1", "--control", sock, "--follow")
	if code != 1 || !strings.HasSuffix(out, "e1 engine\n") || errs != "refused: the store is unavailable\n" {
		t.Errorf("exit %d, err %q, out:\n%s", code, errs, out)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sock = followServe(t, view("working", false, 1))
	if code := Main(ctx, []string{"status", "r_1", "--control", sock, "--follow"}, IO{Out: io.Discard, Err: io.Discard}, Options{}); code != 1 && code != exitInterrupted {
		t.Errorf("canceled: exit %d", code)
	}
}

func TestStartInputsFromStdin(t *testing.T) {
	f := newFakeServe(t, map[string][2]any{"POST /v1/runs": {200, `{"run_id":"r_1"}`}})
	var out, errOut bytes.Buffer
	std := IO{In: strings.NewReader(`{"issue": 7}`), Out: &out, Err: &errOut}
	if code := Main(context.Background(), []string{"start", "demo", "--control", f.socket, "--inputs-file", "-", "--actor", "ops"}, std, Options{}); code != 0 {
		t.Fatalf("exit %d, %q", code, errOut.String())
	}
	if got := f.last(t).body["inputs"]; fmt.Sprint(got) != "map[issue:7]" {
		t.Errorf("inputs = %v", got)
	}
	std = IO{In: strings.NewReader(`not json`), Out: &out, Err: &errOut}
	errOut.Reset()
	if code := Main(context.Background(), []string{"start", "demo", "--control", f.socket, "--inputs-file", "-"}, std, Options{}); code != 1 ||
		!strings.HasPrefix(errOut.String(), "sekaisen: standard input: not JSON: ") {
		t.Errorf("exit %d, %q", code, errOut.String())
	}
	errOut.Reset()
	if code := Main(context.Background(), []string{"start", "demo", "--control", f.socket, "--inputs-file", "-"}, IO{Out: &out, Err: &errOut}, Options{}); code != 1 ||
		errOut.String() != "sekaisen: --inputs-file -: no standard input\n" {
		t.Errorf("no stdin: exit %d, %q", code, errOut.String())
	}
}

// Exactly a view's worth of new transitions is not a gap: the newest one
// printed is still in the view.
func TestStatusOverSocketFollowNoGap(t *testing.T) {
	fastFollow(t)
	ids := []int{2}
	for i := 3; i < 22; i++ {
		ids = append(ids, i)
	}
	sock := followServe(t, view("working", false, 1, 2), view("completed", true, ids...))
	code, out, errs := runCmd("status", "r_1", "--control", sock, "--follow")
	if code != 0 || errs != "" || !strings.HasSuffix(out, "e21 engine\n") {
		t.Errorf("exit %d, err %q, out:\n%s", code, errs, out)
	}
}
