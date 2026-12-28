package serve

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/host"
)

// jobFix is a registry holding the job deploy, whose commands are shell
// script bodies, and the folder its state is kept in. A body may use $D, a
// scratch folder for counters and captured requests.
type jobFix struct {
	d     string
	reg   *host.Registry
	jobs  *jobStore
	state string
}

func newJobFix(t *testing.T, start, poll, cancel string) *jobFix {
	t.Helper()
	f := &jobFix{d: t.TempDir(), state: filepath.Join(t.TempDir(), "jobs")}
	cmd := func(body string) HookConfig {
		return HookConfig{Command: script(t, t.TempDir(), "D="+f.d+"\n"+body)}
	}
	j := JobConfig{Start: cmd(start), Poll: cmd(poll)}
	if cancel != "" {
		c := cmd(cancel)
		j.Cancel = &c
	}
	h := &HooksConfig{StateDir: f.state, Jobs: map[string]JobConfig{"deploy": j}}
	reg, _, jobs, err := newHooks(h, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	f.reg, f.jobs = reg, jobs
	return f
}

func (f *jobFix) start(t *testing.T, run, key string) error {
	t.Helper()
	fn, ok := f.reg.Action("deploy.start")
	if !ok {
		t.Fatal("deploy.start is not registered")
	}
	return fn(context.Background(), hookCtx(run), key)
}

func (f *jobFix) done(t *testing.T, run string) (bool, error) {
	t.Helper()
	fn, ok := f.reg.Fact("deploy.done")
	if !ok {
		t.Fatal("deploy.done is not registered")
	}
	return fn(context.Background(), hookCtx(run))
}

func (f *jobFix) result(t *testing.T, run string) (string, error) {
	t.Helper()
	fn, ok := f.reg.Check("deploy.result")
	if !ok {
		t.Fatal("deploy.result is not registered")
	}
	return fn(context.Background(), hookCtx(run))
}

func (f *jobFix) cancel(t *testing.T, name, run string) error {
	t.Helper()
	fn, ok := f.reg.Action(name)
	if !ok {
		t.Fatalf("%s is not registered", name)
	}
	return fn(context.Background(), hookCtx(run), run+":cancel")
}

// count is how many lines a script appended to $D/name.
func (f *jobFix) count(t *testing.T, name string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.d, name)) //nolint:gosec // the test's own temporary file
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func (f *jobFix) kept(t *testing.T, run string) jobState {
	t.Helper()
	st, ok, err := f.jobs.load(run, "deploy")
	if err != nil || !ok {
		t.Fatalf("state of %s: ok %v, err %v", run, ok, err)
	}
	return st
}

const (
	startH1  = `cat > /dev/null; echo x >> $D/start; echo '{"handle": "h1"}'`
	running  = `cat > /dev/null; echo x >> $D/poll; echo '{"done": false}'`
	finished = `cat > /dev/null; echo x >> $D/poll; echo '{"done": true, "outcome": "succeeded"}'`
	cancels  = `cat >> $D/cancel.in; echo >> $D/cancel.in; echo x >> $D/cancel`
)

func TestJobNames(t *testing.T) {
	f := newJobFix(t, startH1, running, cancels)
	if _, ok := f.reg.Action("deploy.start"); !ok {
		t.Error("no deploy.start")
	}
	if _, ok := f.reg.Fact("deploy.done"); !ok {
		t.Error("no deploy.done")
	}
	if _, ok := f.reg.Check("deploy.result"); !ok {
		t.Error("no deploy.result")
	}
	if _, ok := f.reg.Action("deploy.cancel"); !ok {
		t.Error("no deploy.cancel")
	}
	if _, ok := f.reg.Action("jobs.cancel"); !ok {
		t.Error("no jobs.cancel")
	}
	f = newJobFix(t, startH1, running, "")
	if _, ok := f.reg.Action("deploy.cancel"); ok {
		t.Error("deploy.cancel without a cancel command")
	}
	if _, ok := f.reg.Action("jobs.cancel"); ok {
		t.Error("jobs.cancel without a cancel command")
	}
}

func TestJobStartKeepsHandle(t *testing.T) {
	f := newJobFix(t, startH1, running, "")
	if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	st := f.kept(t, "r1")
	if st.Run != "r1" || st.Job != "deploy" || st.Key != "r1:deploy:1" || st.Handle != "h1" || st.Outcome != "" || st.Canceled ||
		!st.Started.Equal(hookCtx("r1").Now) {
		t.Fatalf("state %+v", st)
	}
	for path, want := range map[string]os.FileMode{
		f.state:                     0o700,
		f.jobs.runDir("r1"):         0o700,
		f.jobs.path("r1", "deploy"): 0o600,
	} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s mode %o, want %o", path, got, want)
		}
	}
	// The file names are hashes: neither the run id nor the job name is a path.
	if strings.Contains(f.jobs.path("r1", "deploy"), "deploy") || strings.Contains(f.jobs.path("r1", "../x"), "..") {
		t.Error("a name forms the path")
	}
}

func TestJobStartRepeat(t *testing.T) {
	f := newJobFix(t, startH1, running, cancels)
	for range 2 {
		if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.count(t, "start"); n != 1 {
		t.Fatalf("start ran %d times", n)
	}
	if n := f.count(t, "cancel"); n != 0 {
		t.Fatalf("cancel ran %d times", n)
	}
}

func TestJobStartReplaces(t *testing.T) {
	f := newJobFix(t, `cat > /dev/null; echo x >> $D/start; echo "{\"handle\": \"h$(wc -l < $D/start | tr -d ' ')\"}"`, running, cancels)
	if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if err := f.start(t, "r1", "r1:deploy:2"); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, "start"); n != 2 {
		t.Fatalf("start ran %d times", n)
	}
	if st := f.kept(t, "r1"); st.Key != "r1:deploy:2" || st.Handle != "h2" {
		t.Fatalf("state %+v", st)
	}
	var req map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(readFile(t, filepath.Join(f.d, "cancel.in")))), &req); err != nil {
		t.Fatal(err)
	}
	if req["kind"] != "job" || req["name"] != "deploy" || req["step"] != "cancel" || req["handle"] != "h1" || req["idempotency_key"] != "r1:deploy:1" {
		t.Fatalf("cancel request %v", req)
	}

	// An earlier job that has ended is not canceled.
	g := newJobFix(t, startH1, finished, cancels)
	if err := g.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.done(t, "r1"); err != nil {
		t.Fatal(err)
	}
	if err := g.start(t, "r1", "r1:deploy:2"); err != nil {
		t.Fatal(err)
	}
	if n := g.count(t, "cancel"); n != 0 {
		t.Fatalf("cancel ran %d times on an ended job", n)
	}

	// A cancel that fails does not stop the new start.
	h := newJobFix(t, startH1, running, `cat > /dev/null; echo x >> $D/cancel; exit 3`)
	if err := h.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if err := h.start(t, "r1", "r1:deploy:2"); err != nil {
		t.Fatal(err)
	}
	if n := h.count(t, "cancel"); n != 1 {
		t.Fatalf("cancel ran %d times", n)
	}
	if st := h.kept(t, "r1"); st.Key != "r1:deploy:2" || st.Canceled {
		t.Fatalf("state %+v", st)
	}
}

// meet is a script body that marks name as running, then waits up to 10s
// for other to run too: two commands that each meet the other finish only
// when they run at the same time.
func meet(name, other string) string {
	return `cat > /dev/null; : > $D/` + name + `.here; i=0
while [ ! -e $D/` + other + `.here ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done
[ -e $D/` + other + `.here ] || { echo "` + other + ` never ran alongside" >&2; exit 1; }`
}

func TestJobStartCancelsAlongside(t *testing.T) {
	f := newJobFix(t, `if [ -e $D/started ]; then `+meet("start", "cancel")+`; fi
: > $D/started; echo '{"handle": "h"}'`, running, meet("cancel", "start"))
	if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if err := f.start(t, "r1", "r1:deploy:2"); err != nil {
		t.Fatal(err)
	}
	if st := f.kept(t, "r1"); st.Key != "r1:deploy:2" {
		t.Fatalf("state %+v", st)
	}
}

func TestJobStartNotKept(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	f := newJobFix(t, startH1, running, cancels)
	if err := os.Chmod(f.state, 0o500); err != nil { //nolint:gosec // a folder the test makes read-only
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.state, 0o700) }) //nolint:gosec // restores the folder so the test can remove it
	err := f.start(t, "r1", "r1:deploy:1")
	if err == nil || !strings.Contains(err.Error(), "job deploy: the handle cannot be kept") {
		t.Fatalf("err %v", err)
	}
	// The job it started is canceled rather than left running unknown.
	if in := readFile(t, filepath.Join(f.d, "cancel.in")); !strings.Contains(in, `"handle":"h1"`) || !strings.Contains(in, `"idempotency_key":"r1:deploy:1"`) {
		t.Fatalf("cancel request %s", in)
	}
}

func TestJobHandleNotLogged(t *testing.T) {
	var log strings.Builder
	cmd := func(body string) HookConfig { return HookConfig{Command: script(t, t.TempDir(), body)} }
	h := &HooksConfig{StateDir: filepath.Join(t.TempDir(), "jobs"), Jobs: map[string]JobConfig{"deploy": {
		Start: cmd(`cat > /dev/null; echo '{"handle": "s3cr3t-handle"}'`),
		Poll:  cmd(`cat > /dev/null; echo 'the system is away' >&2; exit 1`),
	}}}
	reg, _, _, err := newHooks(h, &log)
	if err != nil {
		t.Fatal(err)
	}
	start, _ := reg.Action("deploy.start")
	if err := start(context.Background(), hookCtx("r1"), "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	done, _ := reg.Fact("deploy.done")
	if _, err := done(context.Background(), hookCtx("r1")); err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(log.String(), "the system is away") || !strings.Contains(log.String(), "step=poll") || strings.Contains(log.String(), "s3cr3t") {
		t.Fatalf("log %q", log.String())
	}
}

func TestJobStartBadAnswers(t *testing.T) {
	long := strings.Repeat("a", 4097)
	for _, c := range []struct{ name, out, want string }{
		{"no handle", `{}`, `no value for "handle"`},
		{"empty handle", `{"handle": ""}`, "the handle must be 1 to 4096 bytes"},
		{"long handle", `{"handle": "` + long + `"}`, "the handle must be 1 to 4096 bytes"},
		{"unknown key", `{"handle": "h", "id": 1}`, `unknown key "id"`},
		{"not a string", `{"handle": 7}`, "cannot unmarshal number"},
		{"not JSON", `started`, "it is not a JSON object"},
	} {
		f := newJobFix(t, `cat > /dev/null; cat <<'EOF'
`+c.out+`
EOF`, running, "")
		err := f.start(t, "r1", "r1:deploy:1")
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "hook job deploy start") {
			t.Errorf("%s: err %v, want %q", c.name, err, c.want)
		}
		if _, ok, _ := f.jobs.load("r1", "deploy"); ok {
			t.Errorf("%s: a handle is kept", c.name)
		}
	}
	// A start that exits non-zero keeps nothing.
	f := newJobFix(t, `cat > /dev/null; echo '{"handle": "h1"}'; exit 1`, running, "")
	if err := f.start(t, "r1", "r1:deploy:1"); err == nil {
		t.Fatal("a failed start succeeds")
	}
	if _, ok, _ := f.jobs.load("r1", "deploy"); ok {
		t.Error("a failed start keeps a handle")
	}
}

func TestJobDone(t *testing.T) {
	f := newJobFix(t, startH1, running, "")
	if _, err := f.done(t, "r1"); err == nil || !strings.Contains(err.Error(), "job deploy has not started in run r1") {
		t.Fatalf("not started: err %v", err)
	}
	if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if holds, err := f.done(t, "r1"); err != nil || holds {
		t.Fatalf("running: holds %v, err %v", holds, err)
	}
	if st := f.kept(t, "r1"); st.Outcome != "" {
		t.Fatalf("running keeps %+v", st)
	}

	g := newJobFix(t, startH1, finished, "")
	if err := g.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if holds, err := g.done(t, "r1"); err != nil || !holds {
			t.Fatalf("done: holds %v, err %v", holds, err)
		}
	}
	if n := g.count(t, "poll"); n != 1 {
		t.Fatalf("poll ran %d times", n)
	}
	if st := g.kept(t, "r1"); st.Outcome != "succeeded" {
		t.Fatalf("state %+v", st)
	}
}

func TestJobPollRequest(t *testing.T) {
	f := newJobFix(t, startH1, `cat > $D/poll.in; echo '{"done": false}'`, "")
	if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.done(t, "r1"); err != nil {
		t.Fatal(err)
	}
	const want = `{"kind":"job","name":"deploy","step":"poll","run":"r1","stage":"publish","now":"2026-12-21T09:00:00.000Z",` +
		`"inputs":{"b":1,"a":"é"},"stages":{"build":{"pr_url":"https://example.test/pr/1","meta":{"z":true,"y":["x"]}}},` +
		`"idempotency_key":"r1:deploy:1","handle":"h1"}` + "\n"
	if got := readFile(t, filepath.Join(f.d, "poll.in")); got != want {
		t.Fatalf("poll stdin\n got %s\nwant %s", got, want)
	}
}

func TestJobPollBadAnswers(t *testing.T) {
	for _, c := range []struct{ name, out, want string }{
		{"outcome while running", `{"done": false, "outcome": "x"}`, `"outcome" is given only with "done": true`},
		{"done without outcome", `{"done": true}`, `"done": true needs a non-empty "outcome"`},
		{"done with empty outcome", `{"done": true, "outcome": ""}`, `"done": true needs a non-empty "outcome"`},
		{"no done", `{"outcome": "x"}`, `no value for "done"`},
		{"unknown key", `{"done": false, "eta": 5}`, `unknown key "eta"`},
	} {
		f := newJobFix(t, startH1, `cat > /dev/null; cat <<'EOF'
`+c.out+`
EOF`, "")
		if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
			t.Fatal(err)
		}
		_, err := f.done(t, "r1")
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "hook job deploy poll") {
			t.Errorf("%s: err %v, want %q", c.name, err, c.want)
		}
	}
}

func TestJobResult(t *testing.T) {
	// The outcome kept by the gate's poll, without polling again.
	f := newJobFix(t, startH1, finished, "")
	if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.done(t, "r1"); err != nil {
		t.Fatal(err)
	}
	if got, err := f.result(t, "r1"); err != nil || got != "succeeded" {
		t.Fatalf("got %q, err %v", got, err)
	}
	if n := f.count(t, "poll"); n != 1 {
		t.Fatalf("poll ran %d times", n)
	}

	// Without a kept outcome, it polls and keeps what it reads.
	g := newJobFix(t, startH1, finished, "")
	if err := g.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if got, err := g.result(t, "r1"); err != nil || got != "succeeded" {
		t.Fatalf("got %q, err %v", got, err)
	}
	if st := g.kept(t, "r1"); st.Outcome != "succeeded" {
		t.Fatalf("state %+v", st)
	}

	h := newJobFix(t, startH1, running, "")
	if _, err := h.result(t, "r1"); err == nil || !strings.Contains(err.Error(), "job deploy has not started in run r1") {
		t.Fatalf("not started: err %v", err)
	}
	if err := h.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.result(t, "r1"); err == nil || !strings.Contains(err.Error(), "job deploy is still running") {
		t.Fatalf("running: err %v", err)
	}
}

func TestJobCancel(t *testing.T) {
	f := newJobFix(t, startH1, running, cancels)
	if err := f.cancel(t, "deploy.cancel", "r0"); err != nil {
		t.Fatalf("nothing started: %v", err)
	}
	if n := f.count(t, "cancel"); n != 0 {
		t.Fatalf("cancel ran %d times with nothing started", n)
	}
	if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.cancel(t, "deploy.cancel", "r1"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.count(t, "cancel"); n != 1 {
		t.Fatalf("cancel ran %d times", n)
	}
	if st := f.kept(t, "r1"); !st.Canceled {
		t.Fatalf("state %+v", st)
	}
	if _, err := f.done(t, "r1"); err == nil || !strings.Contains(err.Error(), "job deploy was canceled") {
		t.Fatalf("done after cancel: err %v", err)
	}

	// A job that has ended is not canceled.
	g := newJobFix(t, startH1, finished, cancels)
	if err := g.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.done(t, "r1"); err != nil {
		t.Fatal(err)
	}
	if err := g.cancel(t, "deploy.cancel", "r1"); err != nil {
		t.Fatal(err)
	}
	if n := g.count(t, "cancel"); n != 0 {
		t.Fatalf("cancel ran %d times on an ended job", n)
	}

	// A cancel that fails is the action failing, and leaves the job live.
	h := newJobFix(t, startH1, running, `cat > /dev/null; echo nope >&2; exit 2`)
	if err := h.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if err := h.cancel(t, "deploy.cancel", "r1"); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("err %v", err)
	}
	if st := h.kept(t, "r1"); st.Canceled {
		t.Fatalf("state %+v", st)
	}
}

// TestJobCancelWhileStarting: a cancel that finds no handle, because start
// is still running, leaves a mark; the start that ends after it cancels the
// job it started.
func TestJobCancelWhileStarting(t *testing.T) {
	f := newJobFix(t, startH1, running, cancels)
	if err := f.cancel(t, "jobs.cancel", "r1"); err != nil {
		t.Fatal(err)
	}
	if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, "cancel"); n != 1 {
		t.Fatalf("cancel ran %d times", n)
	}
	if in := readFile(t, filepath.Join(f.d, "cancel.in")); !strings.Contains(in, `"handle":"h1"`) {
		t.Fatalf("cancel request %s", in)
	}
	if st := f.kept(t, "r1"); st.Key != "r1:deploy:1" || !st.Canceled {
		t.Fatalf("state %+v", st)
	}
	if _, err := f.done(t, "r1"); err == nil || !strings.Contains(err.Error(), "job deploy was canceled") {
		t.Fatalf("done: err %v", err)
	}

	// A cancel that fails leaves the job live, kept, and fails the start; a
	// repeat of the start tries the cancel again.
	g := newJobFix(t, startH1, running, `cat > /dev/null; echo x >> $D/cancel
[ "$(wc -l < $D/cancel)" -ge 2 ] || { echo refused >&2; exit 1; }`)
	if err := g.cancel(t, "deploy.cancel", "r1"); err != nil {
		t.Fatal(err)
	}
	if err := g.start(t, "r1", "r1:deploy:1"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("start: err %v", err)
	}
	if st := g.kept(t, "r1"); st.Canceled || !st.CancelRequested || st.Handle != "h1" {
		t.Fatalf("state %+v", st)
	}
	if err := g.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if n, m := g.count(t, "start"), g.count(t, "cancel"); n != 1 || m != 2 {
		t.Fatalf("start ran %d times, cancel %d", n, m)
	}
	if st := g.kept(t, "r1"); !st.Canceled {
		t.Fatalf("state %+v", st)
	}
}

// TestJobCancelDuringALaterStart: a run whose job already has a state, live
// or ended, is canceled while a later start runs; that start cancels the
// job it started too.
func TestJobCancelDuringALaterStart(t *testing.T) {
	const numbered = `cat > /dev/null; echo x >> $D/start; echo "{\"handle\": \"h$(wc -l < $D/start | tr -d ' ')\"}"`
	for _, earlier := range []string{"live", "ended"} {
		poll := running
		if earlier == "ended" {
			poll = finished
		}
		f := newJobFix(t, numbered, poll, cancels)
		if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
			t.Fatal(err)
		}
		if earlier == "ended" {
			if _, err := f.done(t, "r1"); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.cancel(t, "jobs.cancel", "r1"); err != nil {
			t.Fatal(err)
		}
		if err := f.start(t, "r1", "r1:deploy:2"); err != nil {
			t.Fatal(err)
		}
		in := readFile(t, filepath.Join(f.d, "cancel.in"))
		if !strings.Contains(in, `"handle":"h2"`) || strings.Contains(in, `"handle":"h1"`) != (earlier == "live") {
			t.Errorf("%s: cancel requests %s", earlier, in)
		}
		if st := f.kept(t, "r1"); st.Key != "r1:deploy:2" || !st.Canceled {
			t.Errorf("%s: state %+v", earlier, st)
		}
	}
}

func TestJobsCancelAll(t *testing.T) {
	d := t.TempDir()
	cmd := func(body string) HookConfig { return HookConfig{Command: script(t, t.TempDir(), "D="+d+"\n"+body)} }
	start := func(h string) HookConfig {
		return cmd(`cat > /dev/null; echo '{"handle": "` + h + `"}'`)
	}
	ok, failing := cmd(`cat >> $D/cancel.in; echo >> $D/cancel.in`), cmd(`cat > /dev/null; echo refused >&2; exit 1`)
	h := &HooksConfig{StateDir: filepath.Join(t.TempDir(), "jobs"), Jobs: map[string]JobConfig{
		"deploy": {Start: start("d1"), Poll: cmd(running), Cancel: &ok},
		"backup": {Start: start("b1"), Poll: cmd(running), Cancel: &failing},
		"index":  {Start: start("i1"), Poll: cmd(running)},
		"report": {Start: start("p1"), Poll: cmd(running), Cancel: &ok},
	}}
	reg, _, jobs, err := newHooks(h, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"deploy", "backup", "index"} {
		fn, _ := reg.Action(name + ".start")
		if err := fn(context.Background(), hookCtx("r1"), "r1:"+name+":1"); err != nil {
			t.Fatal(err)
		}
	}
	// report runs in another run only.
	fn, _ := reg.Action("report.start")
	if err := fn(context.Background(), hookCtx("r2"), "r2:report:1"); err != nil {
		t.Fatal(err)
	}
	all, found := reg.Action("jobs.cancel")
	if !found {
		t.Fatal("no jobs.cancel")
	}
	err = all(context.Background(), hookCtx("r1"), "r1:cancel")
	if err == nil || !strings.Contains(err.Error(), "hook job backup cancel") || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err %v", err)
	}
	in := readFile(t, filepath.Join(d, "cancel.in"))
	if strings.Count(in, `"step":"cancel"`) != 1 || !strings.Contains(in, `"handle":"d1"`) {
		t.Fatalf("cancel requests %s", in)
	}
	if st, _, _ := jobs.load("r1", "deploy"); !st.Canceled {
		t.Errorf("deploy %+v", st)
	}
	if st, _, _ := jobs.load("r1", "backup"); st.Canceled {
		t.Errorf("backup %+v", st)
	}
	if st, _, _ := jobs.load("r2", "report"); st.Canceled {
		t.Errorf("report, of another run, %+v", st)
	}
	// Again: deploy is over, backup still fails.
	if err := all(context.Background(), hookCtx("r1"), "r1:cancel"); err == nil || strings.Contains(err.Error(), "deploy") {
		t.Fatalf("again: err %v", err)
	}
	if strings.Count(readFile(t, filepath.Join(d, "cancel.in")), `"step":"cancel"`) != 1 {
		t.Fatal("deploy canceled twice")
	}
	// A run with no job is canceled without a call.
	if err := all(context.Background(), hookCtx("r9"), "r9:cancel"); err != nil {
		t.Fatal(err)
	}
	// One job's state that cannot be read stops no other's cancel.
	fn, _ = reg.Action("report.start")
	if err := fn(context.Background(), hookCtx("r3"), "r3:report:1"); err != nil {
		t.Fatal(err)
	}
	fn, _ = reg.Action("deploy.start")
	if err := fn(context.Background(), hookCtx("r3"), "r3:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jobs.path("r3", "deploy"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = all(context.Background(), hookCtx("r3"), "r3:cancel")
	if err == nil || !strings.Contains(err.Error(), "job deploy: the state of run r3") {
		t.Fatalf("r3: err %v", err)
	}
	if st, _, _ := jobs.load("r3", "report"); !st.Canceled {
		t.Errorf("report %+v", st)
	}
}

func TestJobsCancelAlongside(t *testing.T) {
	d := t.TempDir()
	cmd := func(body string) HookConfig { return HookConfig{Command: script(t, t.TempDir(), "D="+d+"\n"+body)} }
	a, b := cmd(meet("a", "b")), cmd(meet("b", "a"))
	h := &HooksConfig{StateDir: filepath.Join(t.TempDir(), "jobs"), Jobs: map[string]JobConfig{
		"a": {Start: cmd(startH1), Poll: cmd(running), Cancel: &a},
		"b": {Start: cmd(startH1), Poll: cmd(running), Cancel: &b},
	}}
	reg, _, _, err := newHooks(h, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		fn, _ := reg.Action(name + ".start")
		if err := fn(context.Background(), hookCtx("r1"), "r1:"+name+":1"); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := reg.Action("jobs.cancel")
	if err := all(context.Background(), hookCtx("r1"), "r1:cancel"); err != nil {
		t.Fatal(err)
	}
}

func TestJobStateUnreadable(t *testing.T) {
	f := newJobFix(t, startH1, running, "")
	if err := f.start(t, "r1", "r1:deploy:1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.jobs.path("r1", "deploy"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.done(t, "r1"); err == nil || !strings.Contains(err.Error(), "job deploy: the state of run r1") {
		t.Fatalf("err %v", err)
	}
}

func TestJobStateDir(t *testing.T) {
	// Created when missing; refused when it cannot be written.
	dir := filepath.Join(t.TempDir(), "a", "jobs")
	j := JobConfig{Start: HookConfig{Command: []string{"/bin/true"}}, Poll: HookConfig{Command: []string{"/bin/true"}}}
	if _, _, _, err := newHooks(&HooksConfig{StateDir: dir, Jobs: map[string]JobConfig{"deploy": j}}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("state dir %v, err %v", fi, err)
	}
	// No jobs: no folder.
	none := filepath.Join(t.TempDir(), "none")
	reg, _, jobs, err := newHooks(&HooksConfig{StateDir: none}, io.Discard)
	if err != nil || reg == nil || jobs != nil {
		t.Fatalf("reg %v, jobs %v, err %v", reg, jobs, err)
	}
	if _, err := os.Stat(none); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a folder without jobs: %v", err)
	}
	// A link, or a file, is refused.
	target := filepath.Join(t.TempDir(), "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{link, link + "/", link + "/."} {
		_, _, _, err = newHooks(&HooksConfig{StateDir: name, Jobs: map[string]JobConfig{"deploy": j}}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "is a link; name the folder itself") {
			t.Fatalf("a link named %s: err %v", name, err)
		}
	}
	file := filepath.Join(t.TempDir(), "file")
	write(t, file, "x")
	_, _, _, err = newHooks(&HooksConfig{StateDir: file, Jobs: map[string]JobConfig{"deploy": j}}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "hooks.state_dir") {
		t.Fatalf("a file: err %v", err)
	}
	// A folder others can open is refused.
	open := t.TempDir()
	if err := os.Chmod(open, 0o750); err != nil { //nolint:gosec // a folder the test opens to its group
		t.Fatal(err)
	}
	_, _, _, err = newHooks(&HooksConfig{StateDir: open, Jobs: map[string]JobConfig{"deploy": j}}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "has mode 0750: it must be closed to other users (0700)") {
		t.Fatalf("an open folder: err %v", err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	ro := t.TempDir()
	if err := os.Chmod(ro, 0o500); err != nil { //nolint:gosec // a folder the test makes read-only
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) }) //nolint:gosec // restores the folder so the test can remove it
	_, _, _, err = newHooks(&HooksConfig{StateDir: ro, Jobs: map[string]JobConfig{"deploy": j}}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "hooks.state_dir cannot be written") {
		t.Fatalf("err %v", err)
	}
}

func TestJobSweep(t *testing.T) {
	f := newJobFix(t, startH1, running, "")
	for _, run := range []string{"old", "recent", "live", "unknown"} {
		if err := f.start(t, run, run+":deploy:1"); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ended := func(_ context.Context, run string) (time.Time, bool, error) {
		switch run {
		case "old":
			return now.Add(-25 * time.Hour), true, nil
		case "recent":
			return now.Add(-time.Hour), true, nil
		}
		return time.Time{}, false, nil
	}
	f.jobs.sweep(context.Background(), ended, now.Add(-24*time.Hour), newLogger(io.Discard))
	if _, ok, _ := f.jobs.load("old", "deploy"); ok {
		t.Error("the state of a run that ended a day ago stays")
	}
	if _, err := os.Stat(f.jobs.runDir("old")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("its folder stays: %v", err)
	}
	for _, run := range []string{"recent", "live", "unknown"} {
		if _, ok, _ := f.jobs.load(run, "deploy"); !ok {
			t.Errorf("the state of %s is gone", run)
		}
	}

	// A run the store cannot be asked about is left, and the sweep goes on.
	failing := func(_ context.Context, run string) (time.Time, bool, error) {
		if run == "recent" {
			return time.Time{}, false, errors.New("the store is away")
		}
		return now.Add(-48 * time.Hour), true, nil
	}
	var log strings.Builder
	f.jobs.sweep(context.Background(), failing, now.Add(-24*time.Hour), newLogger(&log))
	if _, ok, _ := f.jobs.load("recent", "deploy"); !ok {
		t.Error("a run the store could not answer for is gone")
	}
	if _, ok, _ := f.jobs.load("live", "deploy"); ok {
		t.Error("the sweep stopped at the error")
	}
	if !strings.Contains(log.String(), "the store is away") {
		t.Errorf("log %q", log.String())
	}
}
