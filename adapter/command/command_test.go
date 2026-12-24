package command_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/adapter/command"
)

// script writes an executable shell script and returns its path.
func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "turn.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o700); err != nil { //nolint:gosec // a script the test runs must be executable
		t.Fatal(err)
	}
	return p
}

func newHarness(t *testing.T, o command.Options) *command.Harness {
	t.Helper()
	h, err := command.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h
}

// turn is a turn of agent a under key, its message ending in the footer's
// token line.
func turn(key string) adapter.StartTurn {
	return adapter.StartTurn{
		Agent: "checker", SessionKey: "run:r1:checker", IdempotencyKey: key, Cap: time.Minute,
		Message: "Test it.\n\nYour completion token is: tok-1\n", Tools: []string{"stage_complete", "stage_progress"},
	}
}

// waitEnded reads the turn until it has ended.
func waitEnded(t *testing.T, h *command.Harness, id string) adapter.RunOutcome {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		o, err := h.ReadRunOutcome(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if o.State == adapter.StateEnded {
			return o
		}
		if time.Now().After(deadline) {
			t.Fatalf("turn %s still %s", id, o.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTurnEndsOK(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PLAIN_VALUE", "kept")
	t.Setenv("API_TOKEN", "dropped")
	t.Setenv("AGENT_API_KEY", "passed")
	var ends []command.TurnEnd
	var mu sync.Mutex
	h := newHarness(t, command.Options{
		Command: []string{script(t, `cat > "$1/in.json"; env > "$1/env"; pwd > "$1/pwd"`), dir},
		Dir:     dir, PassEnv: []string{"AGENT_API_KEY"},
		OnTurnEnd: func(e command.TurnEnd) { mu.Lock(); ends = append(ends, e); mu.Unlock() },
	})
	id, err := h.StartTurn(context.Background(), turn("r1:test:1"))
	if err != nil {
		t.Fatal(err)
	}
	if again, err := h.StartTurn(context.Background(), turn("r1:test:1")); err != nil || again != id {
		t.Fatalf("a repeated key gave %q, %v; want %q", again, err, id)
	}
	if o := waitEnded(t, h, id); o.Ending != adapter.EndingOK || o.Error != "" {
		t.Fatalf("outcome %+v", o)
	}
	in, _ := os.ReadFile(filepath.Join(dir, "in.json")) //nolint:gosec // the test's own temporary file
	var got map[string]any
	if err := json.Unmarshal(in, &got); err != nil {
		t.Fatalf("stdin %q: %v", in, err)
	}
	want := map[string]any{
		"agent": "checker", "session_key": "run:r1:checker", "idempotency_key": "r1:test:1",
		"message": "Test it.\n\nYour completion token is: tok-1\n", "cap_ms": float64(60000),
		"tools": []any{"stage_complete", "stage_progress"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stdin %v", got)
	}
	env, _ := os.ReadFile(filepath.Join(dir, "env")) //nolint:gosec // the test's own temporary file
	for _, line := range []string{"PLAIN_VALUE=kept", "AGENT_API_KEY=passed", "SEKAISEN_AGENT=checker", "SEKAISEN_TURN=r1:test:1"} {
		if !strings.Contains(string(env), line+"\n") {
			t.Errorf("no %s in the environment", line)
		}
	}
	if strings.Contains(string(env), "API_TOKEN") || strings.Contains(string(env), "tok-1") {
		t.Error("a secret or the token reached the environment")
	}
	if pwd, _ := os.ReadFile(filepath.Join(dir, "pwd")); strings.TrimSpace(string(pwd)) != dir { //nolint:gosec // the test's own temporary file
		t.Errorf("working folder %q", pwd)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(ends, []command.TurnEnd{{Key: "r1:test:1", Ending: adapter.EndingOK}}) {
		t.Errorf("ends %+v", ends)
	}
}

func TestTurnEndsError(t *testing.T) {
	h := newHarness(t, command.Options{Command: []string{script(t, "echo '\tno network\x1b[2J' >&2\necho more >&2\nexit 3\n")}})
	id, err := h.StartTurn(context.Background(), turn("k"))
	if err != nil {
		t.Fatal(err)
	}
	if o := waitEnded(t, h, id); o.Ending != adapter.EndingError || o.Error != "exit status 3: no network[2J" {
		t.Errorf("outcome %+v", o)
	}
}

func TestTurnCapKillsTheGroup(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, command.Options{
		Command: []string{script(t, `sleep 60 & echo $! > "$1/child"; wait`), dir}, TurnCap: 300 * time.Millisecond,
	})
	id, err := h.StartTurn(context.Background(), turn("k"))
	if err != nil {
		t.Fatal(err)
	}
	o := waitEnded(t, h, id)
	if o.Ending != adapter.EndingTimeout || o.Error != "the turn ran past its cap of 300ms; its process group was killed" {
		t.Errorf("outcome %+v", o)
	}
	assertGone(t, dir)
}

func TestAbortKillsTheGroup(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, command.Options{Command: []string{script(t, `sleep 60 & echo $! > "$1/child"; wait`), dir}})
	ctx := context.Background()
	id, err := h.StartTurn(ctx, turn("k"))
	if err != nil {
		t.Fatal(err)
	}
	waitFile(t, filepath.Join(dir, "child"))
	if o, _ := h.ReadRunOutcome(ctx, id); o.State != adapter.StateRunning {
		t.Fatalf("not running: %+v", o)
	}
	if ok, err := h.AbortTurn(ctx, id); !ok || err != nil {
		t.Fatalf("abort %v %v", ok, err)
	}
	if o := waitEnded(t, h, id); o.Ending != adapter.EndingKilled {
		t.Errorf("outcome %+v", o)
	}
	assertGone(t, dir)
	if ok, _ := h.AbortTurn(ctx, id); ok {
		t.Error("an ended turn was aborted again")
	}
	if ok, _ := h.AbortTurn(ctx, "nope"); ok {
		t.Error("an unknown turn was aborted")
	}
}

func TestCloseKillsEveryTurn(t *testing.T) {
	dir := t.TempDir()
	h, err := command.New(command.Options{Command: []string{script(t, `sleep 60 & echo $! > "$1/child"; wait`), dir}})
	if err != nil {
		t.Fatal(err)
	}
	id, err := h.StartTurn(context.Background(), turn("k"))
	if err != nil {
		t.Fatal(err)
	}
	waitFile(t, filepath.Join(dir, "child"))
	h.Close()
	if o, _ := h.ReadRunOutcome(context.Background(), id); o.State != adapter.StateEnded || o.Ending != adapter.EndingKilled {
		t.Errorf("after Close: %+v", o)
	}
	assertGone(t, dir)
	if _, err := h.StartTurn(context.Background(), turn("k2")); err == nil {
		t.Error("a closed harness started a turn")
	}
}

func TestUnknownRunAndOtherHarness(t *testing.T) {
	sh := script(t, "exit 0\n")
	a := newHarness(t, command.Options{Command: []string{sh}})
	b := newHarness(t, command.Options{Command: []string{sh}})
	id, err := a.StartTurn(context.Background(), turn("k"))
	if err != nil {
		t.Fatal(err)
	}
	waitEnded(t, a, id)
	// Another harness value, as after a restart, does not know the id.
	if o, _ := b.ReadRunOutcome(context.Background(), id); o.State != adapter.StateUnknown {
		t.Errorf("another harness read %+v", o)
	}
}

func TestPrintedResult(t *testing.T) {
	var got []command.Result
	var mu sync.Mutex
	completer := func(_ context.Context, r command.Result) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r)
		switch r.Outcome {
		case "wrong":
			return "outcome wrong is not declared", nil
		case "broken":
			return "", errors.New("the store is down")
		}
		return "", nil
	}
	for _, c := range []struct {
		name, out string
		ending    adapter.Ending
		err       string
		completes bool
	}{
		{"a result", `{"outcome":"passed","fields":{"n":1},"artifacts":["a/1"]}`, adapter.EndingOK, "", true},
		{"no result", "  \n", adapter.EndingOK, "", false},
		{"refused", `{"outcome":"wrong"}`, adapter.EndingError, "the result was refused: outcome wrong is not declared", true},
		{"not recorded", `{"outcome":"broken"}`, adapter.EndingError, "its result could not be recorded: the store is down", true},
		{"not JSON", "all done", adapter.EndingError, "its stdout is not a result {outcome, fields, artifacts}: invalid character 'a' looking for beginning of value", false},
		{"unknown key", `{"outcome":"passed","extra":1}`, adapter.EndingError, `its stdout is not a result {outcome, fields, artifacts}: json: unknown field "extra"`, false},
		{"two values", `{"outcome":"passed"} {}`, adapter.EndingError, "its stdout holds more than one JSON value", false},
		{"no outcome", `{"fields":{}}`, adapter.EndingError, "its result has no outcome", false},
		{"fields not an object", `{"outcome":"passed","fields":[1]}`, adapter.EndingError, "its result's fields must be an object", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			mu.Lock()
			got = nil
			mu.Unlock()
			out := filepath.Join(t.TempDir(), "out")
			if err := os.WriteFile(out, []byte(c.out), 0o600); err != nil {
				t.Fatal(err)
			}
			h := newHarness(t, command.Options{Command: []string{script(t, `cat "$1"`), out}, Stdout: command.StdoutResult})
			h.SetCompleter(completer)
			id, err := h.StartTurn(context.Background(), turn("k"))
			if err != nil {
				t.Fatal(err)
			}
			if o := waitEnded(t, h, id); o.Ending != c.ending || o.Error != c.err {
				t.Errorf("outcome %+v", o)
			}
			mu.Lock()
			defer mu.Unlock()
			if c.completes != (len(got) == 1) {
				t.Fatalf("completed %+v", got)
			}
			if c.name == "a result" {
				want := command.Result{Token: "tok-1", Agent: "checker", Outcome: "passed", Fields: json.RawMessage(`{"n":1}`), Artifacts: []string{"a/1"}}
				if !reflect.DeepEqual(got[0], want) {
					t.Errorf("result %+v", got[0])
				}
			}
		})
	}
}

func TestPrintedResultProblems(t *testing.T) {
	big := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(big, []byte(strings.Repeat("x", 64<<10+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	ok := filepath.Join(t.TempDir(), "ok")
	if err := os.WriteFile(ok, []byte(`{"outcome":"passed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	none := func(context.Context, command.Result) (string, error) { return "", nil }
	for _, c := range []struct {
		name      string
		file      string
		message   string
		completer command.Completer
		err       string
	}{
		{"too big", big, "x\nYour completion token is: t\n", none, "its result is larger than 64 KiB"},
		{"no token", ok, "no footer", none, "its brief carries no completion token"},
		{"no completer", ok, "x\nYour completion token is: t\n", nil, "the harness cannot record a result"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, command.Options{Command: []string{script(t, `cat "$1"`), c.file}, Stdout: command.StdoutResult})
			if c.completer != nil {
				h.SetCompleter(c.completer)
			}
			p := turn("k")
			p.Message = c.message
			id, err := h.StartTurn(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			if o := waitEnded(t, h, id); o.Ending != adapter.EndingError || o.Error != c.err {
				t.Errorf("outcome %+v", o)
			}
		})
	}
}

func TestStdoutIgnored(t *testing.T) {
	h := newHarness(t, command.Options{Command: []string{script(t, "echo not a result\n")}})
	id, err := h.StartTurn(context.Background(), turn("k"))
	if err != nil {
		t.Fatal(err)
	}
	if o := waitEnded(t, h, id); o.Ending != adapter.EndingOK {
		t.Errorf("outcome %+v", o)
	}
}

func TestStartProblems(t *testing.T) {
	h := newHarness(t, command.Options{Command: []string{filepath.Join(t.TempDir(), "missing")}})
	if _, err := h.StartTurn(context.Background(), turn("k")); err == nil || !strings.HasPrefix(err.Error(), "command: turn k: ") {
		t.Errorf("a missing program: %v", err)
	}
	if _, err := h.StartTurn(context.Background(), adapter.StartTurn{Agent: "a"}); err == nil {
		t.Error("a turn without a key started")
	}
}

func TestCapabilitiesAndSessions(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, command.Options{Command: []string{"/bin/true"}})
	caps, err := h.Capabilities(ctx)
	if err != nil || caps.TurnCap != command.DefaultTurnCap || caps.MaxConcurrent != 1 || !caps.CanAbort || caps.ReportsRuntime || caps.AgentTools != nil {
		t.Errorf("caps %+v, %v", caps, err)
	}
	h2 := newHarness(t, command.Options{Command: []string{"/bin/true"}, TurnCap: time.Minute, MaxConcurrent: 3})
	if caps, _ := h2.Capabilities(ctx); caps.TurnCap != time.Minute || caps.MaxConcurrent != 3 {
		t.Errorf("caps %+v", caps)
	}
	if err := h.OpenSession(ctx, "a", "k"); err != nil {
		t.Error(err)
	}
	if err := h.Deliver(ctx, "k", "hello"); err == nil {
		t.Error("Deliver did not refuse")
	}
}

func TestNewRefuses(t *testing.T) {
	for _, c := range []struct {
		o    command.Options
		want string
	}{
		{command.Options{}, "command: Options.Command must name a program"},
		{command.Options{Command: []string{"agent"}}, "command: Options.Command[0] must be an absolute path"},
		{command.Options{Command: []string{"/bin/true"}, Dir: "work"}, "command: Options.Dir must be an absolute path"},
		{command.Options{Command: []string{"/bin/true"}, Stdout: "json"}, `command: Options.Stdout must be "ignore" or "result"`},
		{command.Options{Command: []string{"/bin/true"}, TurnCap: -1}, "command: Options.TurnCap must not be negative"},
		{command.Options{Command: []string{"/bin/true"}, MaxConcurrent: -1}, "command: Options.MaxConcurrent must not be negative"},
	} {
		if _, err := command.New(c.o); err == nil || err.Error() != c.want {
			t.Errorf("%+v: %v, want %q", c.o, err, c.want)
		}
	}
}

// waitFile waits until path exists.
func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 { //nolint:gosec // the test's own temporary file
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// assertGone checks that the child the script recorded in dir no longer
// runs.
func assertGone(t *testing.T, dir string) {
	t.Helper()
	waitFile(t, filepath.Join(dir, "child"))
	raw, _ := os.ReadFile(filepath.Join(dir, "child")) //nolint:gosec // the test's own temporary file
	var pid int
	for _, r := range strings.TrimSpace(string(raw)) {
		pid = pid*10 + int(r-'0')
	}
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("the turn's child %d still runs", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestExitKillsTheGroup: what a turn leaves behind in its group when it
// exits is killed, and the turn still ends ok.
func TestExitKillsTheGroup(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, command.Options{Command: []string{script(t, `sleep 60 & echo $! > "$1/child"; exit 0`), dir}})
	id, err := h.StartTurn(context.Background(), turn("k"))
	if err != nil {
		t.Fatal(err)
	}
	if o := waitEnded(t, h, id); o.Ending != adapter.EndingOK || o.Error != "" {
		t.Errorf("outcome %+v", o)
	}
	assertGone(t, dir)
}

// TestAbortAfterExit: once the process has exited, while its result is
// being recorded, an abort kills nothing and reports false, and the turn
// ends as its result says.
func TestAbortAfterExit(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	h := newHarness(t, command.Options{Command: []string{script(t, `printf '{"outcome":"passed"}'`)}, Stdout: command.StdoutResult})
	h.SetCompleter(func(context.Context, command.Result) (string, error) {
		close(entered)
		<-release
		return "", nil
	})
	ctx := context.Background()
	id, err := h.StartTurn(ctx, turn("k"))
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	if ok, err := h.AbortTurn(ctx, id); ok || err != nil {
		t.Errorf("abort after exit: %v %v", ok, err)
	}
	close(release)
	if o := waitEnded(t, h, id); o.Ending != adapter.EndingOK {
		t.Errorf("outcome %+v", o)
	}
}

// TestEndedTurnsAreForgotten: a turn that ended more than a day before a
// new turn starts reads unknown, and its key starts a new turn.
func TestEndedTurnsAreForgotten(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	h := newHarness(t, command.Options{Command: []string{"/bin/true"}})
	command.SetClock(h, func() time.Time { mu.Lock(); defer mu.Unlock(); return now })
	ctx := context.Background()
	old, err := h.StartTurn(ctx, turn("k"))
	if err != nil {
		t.Fatal(err)
	}
	waitEnded(t, h, old)
	mu.Lock()
	now = now.Add(23 * time.Hour)
	mu.Unlock()
	if _, err := h.StartTurn(ctx, turn("other")); err != nil {
		t.Fatal(err)
	}
	if o, _ := h.ReadRunOutcome(ctx, old); o.State != adapter.StateEnded {
		t.Errorf("a turn ended 23h before was forgotten: %+v", o)
	}
	mu.Lock()
	now = now.Add(2 * time.Hour)
	mu.Unlock()
	again, err := h.StartTurn(ctx, turn("k"))
	if err != nil {
		t.Fatal(err)
	}
	if again == old {
		t.Error("the key of a forgotten turn gave its old run id")
	}
	if o, _ := h.ReadRunOutcome(ctx, old); o.State != adapter.StateUnknown {
		t.Errorf("a turn ended 25h before reads %+v", o)
	}
}
