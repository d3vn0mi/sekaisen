package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
)

// hookCtx is a stage context as the engine builds one: inputs, the fields
// of a completed stage, and a fixed clock.
func hookCtx(run string) host.StageCtx {
	inputs := format.NewObject()
	inputs.Set("b", 1.0)
	inputs.Set("a", "é")
	build := format.NewObject()
	build.Set("pr_url", "https://example.test/pr/1")
	meta := format.NewObject()
	meta.Set("z", true)
	meta.Set("y", []any{"x"})
	build.Set("meta", meta)
	return host.StageCtx{
		RunID:  run,
		Stage:  "publish",
		Inputs: inputs,
		Now:    time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC),
		Field:  func(string, string) (any, bool) { return nil, false },
		Stages: func() map[string]any { return map[string]any{"build": build} },
	}
}

// hooks builds a registry from hooks of one kind, each a shell script body
// in its own folder.
func hooks(t *testing.T, kind string, logw io.Writer, bodies map[string]string, timeout time.Duration) *host.Registry {
	t.Helper()
	m := map[string]HookConfig{}
	for name, body := range bodies {
		m[name] = HookConfig{Command: script(t, t.TempDir(), body), Timeout: timeout}
	}
	h := &HooksConfig{}
	switch kind {
	case "check":
		h.Checks = m
	case "action":
		h.Actions = m
	case "fact":
		h.Facts = m
	}
	if logw == nil {
		logw = io.Discard
	}
	reg, err := NewHookRegistry(h, logw)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func checkHook(t *testing.T, body string) host.CheckFunc {
	t.Helper()
	fn, ok := hooks(t, "check", nil, map[string]string{"ci.green": body}, 0).Check("ci.green")
	if !ok {
		t.Fatal("ci.green is not registered")
	}
	return fn
}

func actionHook(t *testing.T, logw io.Writer, body string, timeout time.Duration) host.ActionFunc {
	t.Helper()
	fn, ok := hooks(t, "action", logw, map[string]string{"demo.publish": body}, timeout).Action("demo.publish")
	if !ok {
		t.Fatal("demo.publish is not registered")
	}
	return fn
}

func factHook(t *testing.T, body string) host.FactFunc {
	t.Helper()
	fn, ok := hooks(t, "fact", nil, map[string]string{"pr.merged": body}, 0).Fact("pr.merged")
	if !ok {
		t.Fatal("pr.merged is not registered")
	}
	return fn
}

func TestHookRegistryNil(t *testing.T) {
	reg, err := NewHookRegistry(nil, io.Discard)
	if err != nil || reg == nil {
		t.Fatalf("reg %v, err %v", reg, err)
	}
	if _, ok := reg.Check("ci.green"); ok {
		t.Fatal("an empty registry holds a check")
	}
}

func TestHookCheck(t *testing.T) {
	got, err := checkHook(t, `cat > /dev/null; echo '{"outcome": "yes"}'`)(context.Background(), hookCtx("r1"))
	if err != nil || got != "yes" {
		t.Fatalf("got %q, err %v", got, err)
	}
}

func TestHookFact(t *testing.T) {
	for _, want := range []bool{true, false} {
		got, err := factHook(t, fmt.Sprintf(`cat > /dev/null; echo '{"holds": %v}'`, want))(context.Background(), hookCtx("r1"))
		if err != nil || got != want {
			t.Fatalf("want %v: got %v, err %v", want, got, err)
		}
	}
}

func TestHookAction(t *testing.T) {
	err := actionHook(t, nil, `cat > /dev/null; echo 'anything at all'`, 0)(context.Background(), hookCtx("r1"), "key-1")
	if err != nil {
		t.Fatal(err)
	}
}

func TestHookRequest(t *testing.T) {
	out := filepath.Join(t.TempDir(), "stdin")
	if err := actionHook(t, nil, `cat > `+out, 0)(context.Background(), hookCtx("r1"), "key-1"); err != nil {
		t.Fatal(err)
	}
	const action = `{"kind":"action","name":"demo.publish","run":"r1","stage":"publish","now":"2026-12-21T09:00:00.000Z",` +
		`"inputs":{"b":1,"a":"é"},"stages":{"build":{"pr_url":"https://example.test/pr/1","meta":{"z":true,"y":["x"]}}},` +
		`"idempotency_key":"key-1"}` + "\n"
	if got := readFile(t, out); got != action {
		t.Fatalf("action stdin\n got %s\nwant %s", got, action)
	}

	if _, err := checkHook(t, `cat > `+out+`; echo '{"outcome":"yes"}'`)(context.Background(), hookCtx("r1")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, out); strings.Contains(got, "idempotency_key") || !strings.HasPrefix(got, `{"kind":"check","name":"ci.green",`) {
		t.Fatalf("check stdin %s", got)
	}

	// A run with no inputs and no completed stage.
	sc := hookCtx("r2")
	sc.Inputs = nil
	sc.Stages = func() map[string]any { return map[string]any{} }
	if _, err := checkHook(t, `cat > `+out+`; echo '{"outcome":"yes"}'`)(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, out); !strings.Contains(got, `"inputs":null,"stages":{}}`) {
		t.Fatalf("empty run stdin %s", got)
	}
}

func TestHookBadAnswers(t *testing.T) {
	checks := []struct{ name, print string }{
		{"not json", `echo 'not json'`},
		{"two objects", `echo '{"outcome":"a"}{"outcome":"b"}'`},
		{"unknown key", `echo '{"outcome":"a","x":1}'`},
		{"wrong type", `echo '{"outcome":1}'`},
		{"missing value", `echo '{}'`},
		{"another case", `echo '{"OUTCOME":"yes"}'`},
		{"a repeated key", `echo '{"outcome":"yes","outcome":"no"}'`},
		{"nothing", `true`},
		{"too much", `head -c 71680 /dev/zero`},
	}
	for _, c := range checks {
		_, err := checkHook(t, "cat > /dev/null; "+c.print)(context.Background(), hookCtx("r1"))
		if err == nil || !strings.Contains(err.Error(), "check ci.green") {
			t.Errorf("%s: err = %v", c.name, err)
		}
	}
	for _, print := range []string{`echo '{"holds":"yes"}'`, `echo '{"holds":null}'`, `echo '[true]'`,
		`echo '{"Holds":true}'`, `echo '{"holds":true,"holds":false}'`, `echo '{"holds":true,"Holds":false}'`} {
		if _, err := factHook(t, "cat > /dev/null; "+print)(context.Background(), hookCtx("r1")); err == nil || !strings.Contains(err.Error(), "fact pr.merged") {
			t.Errorf("%s: err = %v", print, err)
		}
	}
}

func TestHookNonZeroAfterAnswer(t *testing.T) {
	_, err := checkHook(t, `cat > /dev/null; echo '{"outcome":"yes"}'; printf 'boom\nmore\n' >&2; exit 3`)(context.Background(), hookCtx("r1"))
	if err == nil || !strings.Contains(err.Error(), "exit status 3: boom") || strings.Contains(err.Error(), "more") {
		t.Fatalf("err = %v", err)
	}
}

func TestHookStderrClipped(t *testing.T) {
	err := actionHook(t, nil, `cat > /dev/null; printf 'x\033[31m%0500d\n' 0 >&2; exit 1`, 0)(context.Background(), hookCtx("r1"), "k")
	if err == nil {
		t.Fatal("no error")
	}
	_, line, _ := strings.Cut(err.Error(), "exit status 1: ")
	if len(line) == 0 || len(line) > 200 || strings.ContainsFunc(line, unicode.IsControl) {
		t.Fatalf("stderr head %q (%d bytes)", line, len(line))
	}
}

func TestHookOwnTimeout(t *testing.T) {
	work := t.TempDir()
	start := time.Now()
	err := actionHook(t, nil, `cat > /dev/null; sleep 60 & echo $! > `+work+`/child; echo $$ > `+work+`/parent; wait`, 200*time.Millisecond)(context.Background(), hookCtx("r1"), "k")
	if err == nil || !strings.Contains(err.Error(), "timed out after 200ms") {
		t.Fatalf("err = %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("returned after %v", took)
	}
	parent, child := readPid(t, filepath.Join(work, "parent")), readPid(t, filepath.Join(work, "child"))
	waitFor(t, "the group to die", func() bool { return !alive(parent) && !alive(child) })
}

func TestHookCtxEnds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := factHook(t, `cat > /dev/null; sleep 60`)(ctx, hookCtx("r1")); err == nil {
		t.Fatal("no error")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("returned after %v", took)
	}
}

func TestHookIgnoresStdin(t *testing.T) {
	sc := hookCtx("r1")
	big := format.NewObject()
	big.Set("text", strings.Repeat("x", 1<<20))
	sc.Inputs = big
	if err := actionHook(t, nil, `exit 0`, 0)(context.Background(), sc, "k"); err != nil {
		t.Fatal(err)
	}
}

func TestHookConcurrent(t *testing.T) {
	fn := checkHook(t, `sed -n 's/.*"run":"\([^"]*\)".*/{"outcome":"\1"}/p'`)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run := fmt.Sprintf("r%d", i)
			got, err := fn(context.Background(), hookCtx(run))
			if err != nil || got != run {
				errs <- fmt.Errorf("%s: got %q, err %w", run, got, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestHookFailureLogged(t *testing.T) {
	var logs syncBuffer
	err := actionHook(t, &logs, `cat > /dev/null; printf '\nnope\n  at line 3\n' >&2; exit 2`, 0)(context.Background(), hookCtx("r9"), "k")
	if err == nil {
		t.Fatal("no error")
	}
	l := logs.lines("hook failed")
	if len(l) != 1 || !strings.Contains(l[0], "level=WARN") || !strings.Contains(l[0], "kind=action") ||
		!strings.Contains(l[0], "name=demo.publish") || !strings.Contains(l[0], "run=r9") ||
		!strings.Contains(l[0], "stage=publish") || !strings.Contains(l[0], "exit status 2: nope") ||
		!strings.Contains(l[0], `stderr="\nnope\n  at line 3\n"`) {
		t.Fatalf("log %q", logs.String())
	}
	var quiet syncBuffer
	if err := actionHook(t, &quiet, `cat > /dev/null`, 0)(context.Background(), hookCtx("r9"), "k"); err != nil || quiet.String() != "" {
		t.Fatalf("a call that worked: err %v, log %q", err, quiet.String())
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test's own temporary file
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestHookStoppedIsNotAFailure(t *testing.T) {
	var logs syncBuffer
	work := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	fn := actionHook(t, &logs, `cat > /dev/null; echo $$ > `+work+`/pid; sleep 60`, 0)
	go func() { done <- fn(ctx, hookCtx("r1"), "k") }()
	waitFor(t, "the hook to start", func() bool { _, err := os.Stat(filepath.Join(work, "pid")); return err == nil })
	cancel()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("err = %v", err)
	}
	if l := logs.lines("hook failed"); len(l) != 0 {
		t.Fatalf("a hook stopped with serve is logged as failed: %q", l)
	}
}

func TestHookCallTimeoutIsAFailure(t *testing.T) {
	var logs syncBuffer
	ctx, cancel := context.WithTimeoutCause(context.Background(), 200*time.Millisecond, errors.New("the call timed out"))
	defer cancel()
	err := actionHook(t, &logs, `cat > /dev/null; sleep 60`, 0)(ctx, hookCtx("r1"), "k")
	if err == nil || err.Error() != "hook action demo.publish: the call timed out" {
		t.Fatalf("err = %v", err)
	}
	if l := logs.lines("hook failed"); len(l) != 1 || !strings.Contains(l[0], "level=WARN") {
		t.Fatalf("log %q", logs.String())
	}
}

func TestHookEnvironment(t *testing.T) {
	t.Setenv("SEKAISEN_HOOK_PLAIN", "plain")
	t.Setenv("SEKAISEN_HOOK_TOKEN", "hunter2")
	work := t.TempDir()
	if err := actionHook(t, nil, `cat > /dev/null; env > `+work+`/env; pwd > `+work+`/dir`, 0)(context.Background(), hookCtx("r1"), "k"); err != nil {
		t.Fatal(err)
	}
	env := readFile(t, filepath.Join(work, "env"))
	if !strings.Contains(env, "SEKAISEN_HOOK_PLAIN=plain\n") || strings.Contains(env, "hunter2") {
		t.Errorf("env:\n%s", env)
	}
	if dir := strings.TrimSpace(readFile(t, filepath.Join(work, "dir"))); dir != "/" {
		t.Errorf("working folder %q, want /", dir)
	}
}

func TestHooksWaitForTheirProcesses(t *testing.T) {
	work := t.TempDir()
	h := &HooksConfig{Actions: map[string]HookConfig{"a": {Command: script(t, t.TempDir(), `cat > /dev/null; echo $$ > `+work+`/pid; sleep 60`)}}}
	reg, hs, _, err := newHooks(h, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	fn, _ := reg.Action("a")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = fn(ctx, hookCtx("r1"), "k") // stopped below; its error is TestHookStoppedIsNotAFailure's
	}()
	waitFor(t, "the hook to start", func() bool { _, err := os.Stat(filepath.Join(work, "pid")); return err == nil })
	waited := make(chan struct{})
	go func() {
		hs.wait()
		close(waited)
	}()
	select {
	case <-waited:
		t.Fatal("wait returned while the hook runs")
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not return once the hook was stopped")
	}
	if pid := readPid(t, filepath.Join(work, "pid")); alive(pid) {
		t.Fatalf("the hook %d still runs after wait", pid)
	}
}
