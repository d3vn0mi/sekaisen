package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// syncBuffer is a log the test reads while serve writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// lines are the log lines holding sub.
func (s *syncBuffer) lines(sub string) []string {
	var out []string
	for _, l := range strings.Split(s.String(), "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return out
}

// waitFor polls cond for up to five seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// script writes a shell script to dir and returns the command that runs
// it; the shell reads the file, so it is never executed while still open
// for writing.
func script(t *testing.T, dir, body string) []string {
	t.Helper()
	path := filepath.Join(dir, "notify.sh")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{"/bin/sh", path}
}

// seenEvents reads the events a recording script appended, one JSON object
// per line.
func seenEvents(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test's own temporary file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

const watchedPipeline = `format: 1
id: watched
version: 1
supervisor: operate
start: ask
stages:
  ask:
    type: gate
    who: operator
    prompt: "Build it?"
    timeout: 1h
    outcomes:
      approve: { next: build }
      reject: { next: failed }
  build:
    type: agent
    agent: builder
    brief: briefs/build.md
    outcomes:
      built: { next: done }
      blocked: { fields: { reason: string }, next: $supervisor }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      give_up: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

var tokenLine = regexp.MustCompile(`Your completion token is: (\S+)`)

// complete completes the stage of the agent's last turn with outcome.
func complete(t *testing.T, e *engine.Engine, h *fakeharness.Harness, agent, outcome, fields string) {
	t.Helper()
	calls := h.Calls()
	var msg string
	for _, c := range calls {
		if c.Agent == agent {
			msg = c.Message
		}
	}
	m := tokenLine.FindStringSubmatch(msg)
	if m == nil {
		t.Fatalf("no turn of %s carries a token", agent)
	}
	res, err := e.Complete(context.Background(), engine.CompleteParams{Token: m[1], Outcome: outcome, Fields: json.RawMessage(fields)})
	if err != nil || !res.OK {
		t.Fatalf("complete %s: %+v, %v", outcome, res, err)
	}
}

func TestNotifyPayloads(t *testing.T) {
	dir := pipelinesCopy(t)
	write(t, filepath.Join(dir, "watched", "pipeline.yaml"), watchedPipeline)
	write(t, filepath.Join(dir, "watched", "briefs", "build.md"), "Build the thing.\n")
	write(t, filepath.Join(dir, "watched", "briefs", "operate.md"), "Decide.\n")
	f, err := OpenFolder(dir, nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := f.State("watched"); !st.Ready {
		t.Fatalf("watched refused: %+v", st.Findings)
	}
	st := memstore.New()
	h := fakeharness.New()
	h.SetCapabilities(testCaps)
	t0 := time.Date(2026, 3, 4, 10, 0, 0, 0, time.UTC)
	clock := engine.NewManualClock(t0)
	e, err := engine.New(engine.Options{Store: st, Harness: h, Definitions: f, Clock: clock, OnError: func(string, error) {}})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	seen := filepath.Join(work, "seen")
	var logs syncBuffer
	n := NewNotifier(script(t, work, "cat >> "+seen+"\necho >> "+seen+"\n"), 5*time.Second, &logs)
	defer n.Close()
	b := &notifyBridge{n: n, st: st}
	defer e.Subscribe(b.listen)()

	ctx := context.Background()
	tick := func() {
		t.Helper()
		if err := e.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	runID, err := e.StartRun(ctx, "watched", nil, engine.StartOptions{Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	tick() // the gate opens
	if err := clock.Advance(time.Hour); err != nil {
		t.Fatal(err)
	}
	tick() // its first reminder
	v, err := e.Status(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	gateRun := v.Live.ID
	if err := e.ResolveGate(ctx, engine.GateAnswer{StageRunID: gateRun, Outcome: "approve", By: "operator"}); err != nil {
		t.Fatal(err)
	}
	tick() // build's turn
	complete(t, e, h, "builder", "blocked", `{"reason":"The build server is down."}`)
	tick() // operate's turn
	v, err = e.Status(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	var buildRun string
	for _, tr := range v.Transitions {
		if tr.Event == "stage_completed" && tr.Outcome == "blocked" {
			buildRun = tr.StageRunID
		}
	}
	complete(t, e, h, "operator", "give_up", `{}`)
	tick()

	waitFor(t, "four events", func() bool { return len(seenEvents(t, seen)) >= 4 })
	n.Close()
	got := seenEvents(t, seen)
	timeoutAt := t0.Add(time.Hour).Format(time.RFC3339Nano)
	want := []map[string]any{
		{"event": "gate_opened", "run": runID, "stage": "ask", "stage_run": gateRun, "prompt": "Build it?",
			"outcomes": []any{"approve", "reject"}, "timeout_at": timeoutAt},
		{"event": "gate_reminder", "run": runID, "stage": "ask", "stage_run": gateRun, "prompt": "Build it?",
			"outcomes": []any{"approve", "reject"}, "timeout_at": timeoutAt, "reminder": float64(1)},
		{"event": "handoff", "run": runID, "stage": "build", "stage_run": buildRun, "supervisor": "operate",
			"outcome": "blocked", "reason": "The build server is down."},
		{"event": "run_ended", "run": runID, "stage": "failed", "status": "failed"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events\n got %v\nwant %v", got, want)
	}
	if l := logs.lines("notify"); len(l) != 4 || !strings.Contains(l[0], "exit=0") {
		t.Fatalf("notify log lines %q", l)
	}
}

// TestNotifyHandoffByEnding: a hand-off of a failed attempt carries its
// ending; a stage run of the supervisor's stage that no hand-off entered
// (a retry of it) is no hand-off.
func TestNotifyHandoffByEnding(t *testing.T) {
	const src = `format: 1
id: ended
version: 1
supervisor: operate
start: build
stages:
  build:
    type: agent
    agent: builder
    brief: briefs/build.md
    outcomes:
      built: { next: done }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    retry: { max: 1, on: [no_result] }
    outcomes:
      give_up: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	dir := pipelinesCopy(t)
	write(t, filepath.Join(dir, "ended", "pipeline.yaml"), src)
	write(t, filepath.Join(dir, "ended", "briefs", "build.md"), "Build.\n")
	write(t, filepath.Join(dir, "ended", "briefs", "operate.md"), "Decide.\n")
	f, err := OpenFolder(dir, nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	st := memstore.New()
	h := fakeharness.New()
	h.SetCapabilities(testCaps)
	e, err := engine.New(engine.Options{Store: st, Harness: h, Definitions: f, OnError: func(string, error) {}})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	seen := filepath.Join(work, "seen")
	n := NewNotifier(script(t, work, "cat >> "+seen+"\necho >> "+seen+"\n"), 5*time.Second, &syncBuffer{})
	defer n.Close()
	b := &notifyBridge{n: n, st: st}
	defer e.Subscribe(b.listen)()

	ctx := context.Background()
	runID, err := e.StartRun(ctx, "ended", nil, engine.StartOptions{Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	h.OnRead(func(context.Context, string) (adapter.RunOutcome, error) {
		return adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK}, nil // ended without completing: no_result
	})
	for range 6 {
		if err := e.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "two events", func() bool { return len(seenEvents(t, seen)) >= 2 })
	n.Close()
	got := seenEvents(t, seen)
	if len(got) != 2 {
		t.Fatalf("events %v", got)
	}
	h0 := got[0]
	if h0["event"] != "handoff" || h0["run"] != runID || h0["stage"] != "build" || h0["ending"] != "no_result" ||
		h0["supervisor"] != "operate" || h0["outcome"] != nil {
		t.Fatalf("hand-off %v", h0)
	}
	if got[1]["event"] != "run_ended" || got[1]["status"] != "failed" {
		t.Fatalf("end %v", got[1])
	}
}

func TestNotifyEnvironment(t *testing.T) {
	t.Setenv("DEMO_TOKEN", "x")
	t.Setenv("demo_secret_file", "x")
	t.Setenv("DEMO_PASSWORD", "x")
	t.Setenv("DEMO_API_KEY", "x")
	t.Setenv("DEMO_PLAIN", "kept")
	work := t.TempDir()
	out := filepath.Join(work, "env")
	n := NewNotifier(script(t, work, "pwd > "+out+".dir\nenv > "+out+"\necho \"$#\" > "+out+".args\n"), 5*time.Second, &syncBuffer{})
	n.Send(NotifyEvent{Event: "run_ended", Run: "r_1"})
	waitFor(t, "the command", func() bool { _, err := os.Stat(out + ".args"); return err == nil })
	n.Close()
	env, err := os.ReadFile(out) //nolint:gosec // the test's own temporary file
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"DEMO_TOKEN", "demo_secret_file", "DEMO_PASSWORD", "DEMO_API_KEY"} {
		if strings.Contains(string(env), name+"=") {
			t.Errorf("%s reached the command", name)
		}
	}
	if !strings.Contains(string(env), "DEMO_PLAIN=kept") {
		t.Error("DEMO_PLAIN did not reach the command")
	}
	if d, _ := os.ReadFile(out + ".dir"); strings.TrimSpace(string(d)) != "/" { //nolint:gosec // the test's own temporary file
		t.Errorf("working folder %q, want /", d)
	}
	if a, _ := os.ReadFile(out + ".args"); strings.TrimSpace(string(a)) != "0" { //nolint:gosec // the test's own temporary file
		t.Errorf("%s arguments after the script, want 0", a)
	}
	if got := filterEnv([]string{"A=1", "MY_KEY=2", "keyring=3", "B=4", "NOEQUALS"}); fmt.Sprint(got) != "[A=1 B=4 NOEQUALS]" {
		t.Errorf("filterEnv = %v", got)
	}
}

// alive reports whether pid runs and is not a zombie.
func alive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// The state follows the command name, which is in parentheses.
	s := string(data)
	i := strings.LastIndexByte(s, ')')
	return i < 0 || i+2 >= len(s) || s[i+2] != 'Z'
}

func readPid(t *testing.T, path string) int {
	t.Helper()
	var pid int
	waitFor(t, path, func() bool {
		data, err := os.ReadFile(path) //nolint:gosec // the test's own temporary file
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil
	})
	return pid
}

// TestNotifyTimeoutKillsGroup: a command past the timeout is killed with
// everything it started, and the next event runs.
func TestNotifyTimeoutKillsGroup(t *testing.T) {
	work := t.TempDir()
	seen := filepath.Join(work, "seen")
	body := `read -r line
case "$line" in
*'"run":"r_slow"'*)
	sleep 60 &
	echo $! > ` + work + `/child
	echo $$ > ` + work + `/parent
	wait
	;;
esac
printf '%s\n' "$line" >> ` + seen + "\n"
	var logs syncBuffer
	n := NewNotifier(script(t, work, body), 300*time.Millisecond, &logs)
	defer n.Close()
	start := time.Now()
	n.Send(NotifyEvent{Event: "run_ended", Run: "r_slow"})
	n.Send(NotifyEvent{Event: "run_ended", Run: "r_next"})
	parent := readPid(t, filepath.Join(work, "parent"))
	child := readPid(t, filepath.Join(work, "child"))
	waitFor(t, "the next event", func() bool { return len(seenEvents(t, seen)) == 1 })
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("the next event ran after %v", took)
	}
	if got := seenEvents(t, seen); got[0]["run"] != "r_next" {
		t.Fatalf("seen %v", got)
	}
	waitFor(t, "the group to die", func() bool { return !alive(parent) && !alive(child) })
	if l := logs.lines("r_slow"); len(l) != 1 || !strings.Contains(l[0], "timed out after 300ms") {
		t.Fatalf("log of the slow event %q", l)
	}
}

// TestNotifyFailureLogged: a failing command is logged with its exit
// status and the first 2 KiB of its stderr, and not run again.
func TestNotifyFailureLogged(t *testing.T) {
	work := t.TempDir()
	count := filepath.Join(work, "count")
	body := "echo run >> " + count + "\nprintf 'first line\\nsecond line\\n' >&2\nhead -c 5000 /dev/zero | tr '\\0' x >&2\nexit 3\n"
	var logs syncBuffer
	n := NewNotifier(script(t, work, body), 5*time.Second, &logs)
	n.Send(NotifyEvent{Event: "gate_opened", Run: "r_1"})
	waitFor(t, "the log line", func() bool { return len(logs.lines("r_1")) > 0 })
	n.Close()
	if c, _ := os.ReadFile(count); string(c) != "run\n" { //nolint:gosec // the test's own temporary file
		t.Fatalf("ran %q, want once", c)
	}
	l := logs.lines("r_1")
	if len(l) != 1 {
		t.Fatalf("log lines %q", l)
	}
	if !strings.Contains(l[0], "exit status 3") || !strings.Contains(l[0], `first line\nsecond line\n`) {
		t.Fatalf("log line %q", l[0])
	}
	pad := 2048 - len("first line\nsecond line\n")
	if !strings.Contains(l[0], `second line\n`+strings.Repeat("x", pad)+`"`) {
		t.Fatalf("the log line does not end its stderr after 2 KiB, with %d bytes of padding: %q", pad, l[0])
	}
	if strings.Count(logs.String(), "\n") != 1 {
		t.Fatalf("more than one line: %q", logs.String())
	}
}

// TestNotifyQueueDropsOldest: past 1000 events waiting, the oldest is
// dropped; drops are logged at most once a minute, with their count.
func TestNotifyQueueDropsOldest(t *testing.T) {
	var logs syncBuffer
	n := NewNotifier([]string{"/bin/true"}, time.Second, &logs)
	release := make(chan struct{})
	var mu sync.Mutex
	var ran []string
	n.exec = func(_ context.Context, ev NotifyEvent, _ []byte) notifyResult {
		if ev.Run == "r_0" {
			<-release
		}
		mu.Lock()
		ran = append(ran, ev.Run)
		mu.Unlock()
		return notifyResult{}
	}
	now := time.Date(2026, 3, 4, 10, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	n.now = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }

	n.Send(NotifyEvent{Event: "run_ended", Run: "r_0"})
	waitFor(t, "the first event to run", func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		return len(n.queue) == 0
	})
	for i := 1; i <= maxNotifyQueue+3; i++ {
		start := time.Now()
		n.Send(NotifyEvent{Event: "run_ended", Run: fmt.Sprintf("r_%d", i)})
		if took := time.Since(start); took > time.Second {
			t.Fatalf("Send took %v", took)
		}
	}
	if l := logs.lines("dropped"); len(l) != 1 || !strings.Contains(l[0], "1 notify event") || !strings.Contains(l[0], "r_1") {
		t.Fatalf("drop lines %q", l)
	}
	nowMu.Lock()
	now = now.Add(time.Minute)
	nowMu.Unlock()
	n.Send(NotifyEvent{Event: "run_ended", Run: "r_last"})
	if l := logs.lines("dropped"); len(l) != 2 || !strings.Contains(l[1], "3 notify events") || !strings.Contains(l[1], "oldest_run=r_2") {
		t.Fatalf("drop lines %q", l)
	}
	close(release)
	waitFor(t, "the queue to run", func() bool { mu.Lock(); defer mu.Unlock(); return len(ran) == maxNotifyQueue+1 })
	n.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != maxNotifyQueue+1 || ran[0] != "r_0" || ran[1] != "r_5" || ran[len(ran)-1] != "r_last" {
		t.Fatalf("ran %d events: first %v, last %v", len(ran), ran[:min(3, len(ran))], ran[len(ran)-1])
	}
}

// TestNotifyClose: Close drops what still waits, says so, and lets the
// command in flight finish; a Send after Close runs nothing.
func TestNotifyClose(t *testing.T) {
	var logs syncBuffer
	n := NewNotifier([]string{"/bin/true"}, time.Second, &logs)
	release := make(chan struct{})
	var mu sync.Mutex
	var ran []string
	n.exec = func(_ context.Context, ev NotifyEvent, _ []byte) notifyResult {
		if ev.Run == "r_0" {
			<-release
		}
		mu.Lock()
		ran = append(ran, ev.Run)
		mu.Unlock()
		return notifyResult{}
	}
	n.Send(NotifyEvent{Event: "run_ended", Run: "r_0"})
	waitFor(t, "the first event to run", func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		return len(n.queue) == 0
	})
	n.Send(NotifyEvent{Event: "run_ended", Run: "r_1"})
	n.Send(NotifyEvent{Event: "run_ended", Run: "r_2"})
	closed := make(chan struct{})
	go func() { n.Close(); close(closed) }()
	waitFor(t, "the drop line", func() bool { return len(logs.lines("2 notify events")) == 1 })
	close(release)
	<-closed
	n.Send(NotifyEvent{Event: "run_ended", Run: "r_3"})
	n.Close()
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(ran) != "[r_0]" {
		t.Fatalf("ran %v", ran)
	}
}

// TestNotifyNeverSlowsTick: a notify command that hangs never holds up the
// engine: its passes keep coming, and starts stay quick, while gates open
// faster than the command takes them.
func TestNotifyNeverSlowsTick(t *testing.T) {
	work := t.TempDir()
	n := NewNotifier(script(t, work, "sleep 60\n"), 2*time.Second, &syncBuffer{})
	defer n.Close()
	dir := pipelinesCopy(t)
	write(t, filepath.Join(dir, "gated", "pipeline.yaml"), gatedPipeline)
	f, err := OpenFolder(dir, nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	st := memstore.New()
	h := fakeharness.New()
	h.SetCapabilities(testCaps)
	e, err := engine.New(engine.Options{Store: st, Harness: h, Definitions: f, TickInterval: 10 * time.Millisecond, OnError: func(string, error) {}})
	if err != nil {
		t.Fatal(err)
	}
	b := &notifyBridge{n: n, st: st}
	defer e.Subscribe(b.listen)()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	waitFor(t, "the first pass", func() bool { return !e.LastTick().IsZero() })

	var worst time.Duration
	for i := range 200 {
		start := time.Now()
		if _, err := e.StartRun(ctx, "gated", nil, engine.StartOptions{Actor: "operator"}); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took > 500*time.Millisecond {
			t.Fatalf("start %d took %v", i, took)
		}
		if age := time.Since(e.LastTick()); age > worst {
			worst = age
		}
		time.Sleep(time.Millisecond)
	}
	waitFor(t, "every gate to open", func() bool {
		runs, err := e.Runs(ctx, store.RunFilter{Status: []store.RunStatus{store.RunInputRequired}, Limit: 200})
		return err == nil && len(runs) == 200
	})
	if age := time.Since(e.LastTick()); age > worst {
		worst = age
	}
	if worst > time.Second {
		t.Fatalf("the engine's tick age reached %v while notify hung", worst)
	}
	n.mu.Lock()
	waiting := len(n.queue)
	n.mu.Unlock()
	if waiting < 150 {
		t.Fatalf("%d events wait; the hung command should hold nearly all 200", waiting)
	}
}

// TestNotifyHandoffByGate: a gate answer that leads to the supervisor is a
// hand-off with the gate's stage and the answer as its outcome.
func TestNotifyHandoffByGate(t *testing.T) {
	const src = `format: 1
id: asked
version: 1
supervisor: operate
start: ask
stages:
  ask:
    type: gate
    who: operator
    prompt: "Ship it?"
    timeout: 1h
    outcomes:
      approve: { next: done }
      escalate: { next: $supervisor }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      give_up: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	dir := pipelinesCopy(t)
	write(t, filepath.Join(dir, "asked", "pipeline.yaml"), src)
	write(t, filepath.Join(dir, "asked", "briefs", "operate.md"), "Decide.\n")
	f, err := OpenFolder(dir, nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := f.State("asked"); !st.Ready {
		t.Fatalf("asked refused: %+v", st.Findings)
	}
	st := memstore.New()
	h := fakeharness.New()
	h.SetCapabilities(testCaps)
	e, err := engine.New(engine.Options{Store: st, Harness: h, Definitions: f, OnError: func(string, error) {}})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	seen := filepath.Join(work, "seen")
	n := NewNotifier(script(t, work, "cat >> "+seen+"\necho >> "+seen+"\n"), 5*time.Second, &syncBuffer{})
	defer n.Close()
	b := &notifyBridge{n: n, st: st}
	defer e.Subscribe(b.listen)()

	ctx := context.Background()
	runID, err := e.StartRun(ctx, "asked", nil, engine.StartOptions{Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := e.Status(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	gateRun := v.Live.ID
	if err := e.ResolveGate(ctx, engine.GateAnswer{StageRunID: gateRun, Outcome: "escalate", By: "operator"}); err != nil {
		t.Fatal(err)
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "two events", func() bool { return len(seenEvents(t, seen)) >= 2 })
	n.Close()
	got := seenEvents(t, seen)
	want := []map[string]any{
		{"event": "gate_opened", "run": runID, "stage": "ask", "stage_run": gateRun, "prompt": "Ship it?",
			"outcomes": []any{"approve", "escalate"}, "timeout_at": got[0]["timeout_at"]},
		{"event": "handoff", "run": runID, "stage": "ask", "stage_run": gateRun, "supervisor": "operate", "outcome": "escalate"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events\n got %v\nwant %v", got, want)
	}
}

// TestNotifyHandoffFillFails: when the store cannot give the reason, the
// hand-off goes out with what the engine's event said.
func TestNotifyHandoffFillFails(t *testing.T) {
	st := &switchStore{Store: memstore.New()}
	st.fail(errors.New("the store is down"))
	b := &notifyBridge{st: st}
	var logs syncBuffer
	n := NewNotifier([]string{"/bin/true"}, time.Second, &logs)
	b.n = n
	var sent []byte
	n.exec = func(_ context.Context, _ NotifyEvent, body []byte) notifyResult { sent = body; return notifyResult{} }
	b.listen(engine.StageChanged{RunID: "r_1", StageRunID: "s_2", Stage: "operate", To: store.StateSubmitted,
		Handoff: &engine.Handoff{Stage: "build", StageRun: "s_1", Ending: "turn_error"}})
	waitFor(t, "the event", func() bool { return len(logs.lines("notify ran")) == 1 })
	n.Close()
	want := `{"event":"handoff","run":"r_1","stage":"build","stage_run":"s_1","supervisor":"operate","ending":"turn_error"}` + "\n"
	if string(sent) != want {
		t.Fatalf("sent %s", sent)
	}
	if l := logs.lines("could not be read in full"); len(l) != 1 {
		t.Fatalf("no line of the failed read:\n%s", logs.String())
	}
}

// TestNotifyTurnInputRequired: a turn waiting on a person goes out with
// its question.
func TestNotifyTurnInputRequired(t *testing.T) {
	b := &notifyBridge{st: memstore.New()}
	var logs syncBuffer
	n := NewNotifier([]string{"/bin/true"}, time.Second, &logs)
	b.n = n
	var sent []byte
	n.exec = func(_ context.Context, _ NotifyEvent, body []byte) notifyResult { sent = body; return notifyResult{} }
	b.listen(engine.TurnInputRequired{RunID: "r_1", StageRunID: "s_1", Stage: "draft", Question: "Which branch?"})
	waitFor(t, "the event", func() bool { return len(logs.lines("notify ran")) == 1 })
	want := `{"event":"turn_input_required","run":"r_1","stage":"draft","stage_run":"s_1","question":"Which branch?"}` + "\n"
	if string(sent) != want {
		t.Fatalf("sent %s", sent)
	}
	b.listen(engine.TurnInputRequired{RunID: "r_1", StageRunID: "s_1", Stage: "draft"})
	waitFor(t, "the empty question", func() bool { return len(logs.lines("notify ran")) == 2 })
	n.Close()
	if want := `{"event":"turn_input_required","run":"r_1","stage":"draft","stage_run":"s_1","question":""}` + "\n"; string(sent) != want {
		t.Fatalf("sent %s", sent)
	}
}

// TestNotifyHandoffOfRemovedPipeline: a run whose pipeline left the folder
// still reports its hand-off.
func TestNotifyHandoffOfRemovedPipeline(t *testing.T) {
	const src = `format: 1
id: gone
version: 1
supervisor: operate
start: build
stages:
  build:
    type: agent
    agent: builder
    brief: briefs/build.md
    outcomes:
      built: { next: done }
  operate:
    type: agent
    agent: operator
    brief: briefs/operate.md
    outcomes:
      give_up: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
	dir := pipelinesCopy(t)
	write(t, filepath.Join(dir, "gone", "pipeline.yaml"), src)
	write(t, filepath.Join(dir, "gone", "briefs", "build.md"), "Build.\n")
	write(t, filepath.Join(dir, "gone", "briefs", "operate.md"), "Decide.\n")
	f, err := OpenFolder(dir, nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	st := memstore.New()
	h := fakeharness.New()
	h.SetCapabilities(testCaps)
	e, err := engine.New(engine.Options{Store: st, Harness: h, Definitions: f, OnError: func(string, error) {}})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	seen := filepath.Join(work, "seen")
	n := NewNotifier(script(t, work, "cat >> "+seen+"\necho >> "+seen+"\n"), 5*time.Second, &syncBuffer{})
	defer n.Close()
	b := &notifyBridge{n: n, st: st}
	defer e.Subscribe(b.listen)()
	ctx := context.Background()
	runID, err := e.StartRun(ctx, "gone", nil, engine.StartOptions{Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "gone")); err != nil {
		t.Fatal(err)
	}
	f.Reload()
	if _, ok := f.Current("gone"); ok {
		t.Fatal("the pipeline is still in the folder")
	}
	h.OnRead(func(context.Context, string) (adapter.RunOutcome, error) {
		return adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError, Error: "the build server is down"}, nil
	})
	for range 3 {
		if err := e.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the hand-off", func() bool { return len(seenEvents(t, seen)) >= 1 })
	n.Close()
	got := seenEvents(t, seen)[0]
	if got["event"] != "handoff" || got["run"] != runID || got["stage"] != "build" || got["supervisor"] != "operate" ||
		got["ending"] != "turn_error" || got["reason"] != "the build server is down" {
		t.Fatalf("hand-off %v", got)
	}
}

// TestNotifyGateAnsweredFirst: the gate's timeout is in its event even when
// the gate is answered before the command runs: a gate's deadline does not
// change once it opens.
func TestNotifyGateAnsweredFirst(t *testing.T) {
	dir := pipelinesCopy(t)
	write(t, filepath.Join(dir, "gated", "pipeline.yaml"), gatedPipeline)
	f, err := OpenFolder(dir, nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	st := memstore.New()
	h := fakeharness.New()
	h.SetCapabilities(testCaps)
	t0 := time.Date(2026, 3, 4, 10, 0, 0, 0, time.UTC)
	e, err := engine.New(engine.Options{Store: st, Harness: h, Definitions: f, Clock: engine.NewManualClock(t0), OnError: func(string, error) {}})
	if err != nil {
		t.Fatal(err)
	}
	var logs syncBuffer
	n := NewNotifier([]string{"/bin/true"}, 5*time.Second, &logs)
	release := make(chan struct{})
	var mu sync.Mutex
	var sent []NotifyEvent
	n.exec = func(_ context.Context, ev NotifyEvent, _ []byte) notifyResult {
		if ev.Run == "r_hold" {
			<-release
		}
		mu.Lock()
		sent = append(sent, ev)
		mu.Unlock()
		return notifyResult{}
	}
	b := &notifyBridge{n: n, st: st}
	defer e.Subscribe(b.listen)()
	n.Send(NotifyEvent{Event: EventRunEnded, Run: "r_hold"}) // holds the queue
	ctx := context.Background()
	runID, err := e.StartRun(ctx, "gated", nil, engine.StartOptions{Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := e.Status(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ResolveGate(ctx, engine.GateAnswer{StageRunID: v.Live.ID, Outcome: "approve", By: "operator"}); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitFor(t, "three events", func() bool { mu.Lock(); defer mu.Unlock(); return len(sent) == 3 })
	n.Close()
	mu.Lock()
	defer mu.Unlock()
	if g := sent[1]; g.Event != EventGateOpened || g.TimeoutAt == nil || !g.TimeoutAt.Equal(t0.Add(24*time.Hour)) {
		t.Fatalf("gate_opened %+v", g)
	}
}

// TestNotifyKillsWhatACommandLeft: a command that exits leaving a process
// behind has that process killed.
func TestNotifyKillsWhatACommandLeft(t *testing.T) {
	work := t.TempDir()
	n := NewNotifier(script(t, work, "sleep 60 >/dev/null 2>&1 &\necho $! > "+work+"/child\n"), 5*time.Second, &syncBuffer{})
	defer n.Close()
	n.Send(NotifyEvent{Event: EventRunEnded, Run: "r_1"})
	child := readPid(t, filepath.Join(work, "child"))
	waitFor(t, "the child to die", func() bool { return !alive(child) })
}
