package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/store"
)

const (
	// maxNotifyQueue is the most events that wait for the notify command;
	// past it the oldest is dropped.
	maxNotifyQueue = 1000
	// notifyStderrMax is how much of the command's stderr is logged.
	notifyStderrMax = 2 << 10
	// notifyDropEvery is how often, at most, dropped events are logged.
	notifyDropEvery = time.Minute
	// notifyWaitDelay is how long the command's output may stay open
	// after it exits or is killed, as when it left a process behind that
	// holds its stderr.
	notifyWaitDelay = time.Second
)

// The notify events.
const (
	EventGateOpened   = "gate_opened"
	EventGateReminder = "gate_reminder"
	EventHandoff      = "handoff"
	EventRunEnded     = "run_ended"
)

// NotifyEvent is what the notify command reads on its stdin, as one JSON
// object: the event, the run, and what the event is about.
type NotifyEvent struct {
	Event string `json:"event"`
	Run   string `json:"run"`
	// Stage is the gate's stage, the stage that handed off, or the end
	// stage the run ended in; StageRun is that stage's stage run.
	Stage    string `json:"stage,omitempty"`
	StageRun string `json:"stage_run,omitempty"`
	// Prompt, Outcomes and TimeoutAt describe the gate: when it times out
	// or first reminds. Reminder counts a gate's reminders from 1.
	Prompt    *string    `json:"prompt,omitempty"`
	Outcomes  []string   `json:"outcomes,omitempty"`
	TimeoutAt *time.Time `json:"timeout_at,omitempty"`
	Reminder  int        `json:"reminder,omitempty"`
	// Supervisor, Ending, Outcome and Reason describe a hand-off: the
	// supervisor's stage, and the ending or outcome of the stage that
	// handed off, with its reason.
	Supervisor string `json:"supervisor,omitempty"`
	Ending     string `json:"ending,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	Reason     string `json:"reason,omitempty"`
	// Status is how the run ended.
	Status string `json:"status,omitempty"`

	// fill completes the event from the store before the command runs; it
	// returns false when the event turns out not to be one.
	fill func(ctx context.Context, ev *NotifyEvent) (bool, error)
	// supervisorRun is the supervisor's new stage run a possible hand-off
	// entered; fillHandoff reads the move that made it.
	supervisorRun string
}

// notifyResult is how one run of the command went.
type notifyResult struct {
	err      error
	timedOut bool
	stderr   []byte
}

// Notifier runs the notify command once per event, one at a time, in the
// order Send got them, from a queue of at most 1000; Send never blocks.
// The command gets the event as JSON on stdin, nothing on its command line,
// a working folder of /, and serve's environment without any variable
// whose name holds TOKEN, SECRET, PASSWORD or KEY. It runs at most the
// timeout, then is killed with every process it started. Its exit status
// and the first 2 KiB of its stderr are logged; a failure is not retried.
type Notifier struct {
	cmd     []string
	timeout time.Duration
	log     *slog.Logger

	// exec runs the command; now is the clock of the drop lines.
	exec func(ctx context.Context, ev NotifyEvent, body []byte) notifyResult
	now  func() time.Time

	mu     sync.Mutex
	queue  []NotifyEvent
	busy   bool // a goroutine is running the queue
	closed bool
	idle   sync.WaitGroup
	// dropped counts the events dropped since the last drop line; told is
	// when that line was written, and firstDrop the oldest of those
	// dropped since.
	dropped   int
	told      time.Time
	firstDrop NotifyEvent
}

// NewNotifier returns a Notifier for the command cmd, its program an
// absolute path; timeout bounds each run. Logs go to logw.
func NewNotifier(cmd []string, timeout time.Duration, logw io.Writer) *Notifier {
	n := &Notifier{cmd: cmd, timeout: timeout, log: newLogger(logw), now: time.Now}
	n.exec = n.run
	return n
}

// Send queues ev for the command. It never blocks: when 1000 events wait,
// the oldest is dropped, and the drops are logged at most once a minute.
// After Close it does nothing.
func (n *Notifier) Send(ev NotifyEvent) {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return
	}
	n.queue = append(n.queue, ev)
	var line func()
	if len(n.queue) > maxNotifyQueue {
		line = n.drop(n.queue[0])
		n.queue[0] = NotifyEvent{} // let the dropped event's fill go
		n.queue = n.queue[1:]
	}
	start := !n.busy
	if start {
		n.busy = true
		n.idle.Add(1)
	}
	n.mu.Unlock()
	if line != nil {
		line()
	}
	if start {
		go n.drain()
	}
}

// drop counts ev as dropped and returns the log line to write, nil when
// one was written less than a minute ago. The caller holds mu.
func (n *Notifier) drop(ev NotifyEvent) func() {
	if n.dropped == 0 {
		n.firstDrop = ev
	}
	n.dropped++
	now := n.now()
	if !n.told.IsZero() && now.Sub(n.told) < notifyDropEvery {
		return nil
	}
	return n.dropLine(now, "the queue holds "+fmt.Sprint(maxNotifyQueue)+" events")
}

// dropLine returns the line that logs the drops counted, and resets the
// count. The caller holds mu.
func (n *Notifier) dropLine(now time.Time, why string) func() {
	count, first := n.dropped, n.firstDrop
	n.dropped, n.told, n.firstDrop = 0, now, NotifyEvent{}
	what := "notify events were"
	if count == 1 {
		what = "notify event was"
	}
	return func() {
		n.log.Warn(fmt.Sprintf("%d %s dropped: %s", count, what, why),
			"oldest_event", first.Event, "oldest_run", first.Run)
	}
}

// drain runs the queued events in order until none is left.
func (n *Notifier) drain() {
	defer n.idle.Done()
	for {
		n.mu.Lock()
		if len(n.queue) == 0 {
			n.busy = false
			n.mu.Unlock()
			return
		}
		ev := n.queue[0]
		n.queue[0] = NotifyEvent{}
		n.queue = n.queue[1:]
		n.mu.Unlock()
		n.one(ev)
	}
}

// one completes ev, runs the command for it and logs how that went.
func (n *Notifier) one(ev NotifyEvent) {
	if ev.fill != nil {
		ctx, cancel := context.WithTimeout(context.Background(), n.timeout)
		ok, err := ev.fill(ctx, &ev)
		cancel()
		switch {
		case err != nil:
			n.log.Warn("notify: the event could not be read in full; it is sent as it is",
				"event", ev.Event, "run", ev.Run, "err", err.Error())
		case !ok:
			return
		}
	}
	body, err := json.Marshal(ev)
	if err != nil { // a NotifyEvent always encodes; kept for the log's sake
		n.log.Warn("notify: the event cannot be encoded", "event", ev.Event, "run", ev.Run, "err", err.Error())
		return
	}
	body = append(body, '\n')
	ctx, cancel := context.WithTimeout(context.Background(), n.timeout)
	start := time.Now()
	res := n.exec(ctx, ev, body)
	cancel()
	attrs := []any{"event", ev.Event, "run", ev.Run, "took", time.Since(start).Round(time.Millisecond).String()}
	switch {
	case res.timedOut:
		attrs = append(attrs, "exit", fmt.Sprintf("timed out after %s; its process group was killed", n.timeout))
	case res.err != nil:
		attrs = append(attrs, "exit", res.err.Error())
	default:
		attrs = append(attrs, "exit", "0")
	}
	if len(res.stderr) > 0 {
		attrs = append(attrs, "stderr", string(res.stderr))
	}
	if res.err != nil || res.timedOut {
		n.log.Warn("notify failed", attrs...)
		return
	}
	n.log.Info("notify ran", attrs...)
}

// run runs the command once with body on its stdin.
func (n *Notifier) run(ctx context.Context, _ NotifyEvent, body []byte) notifyResult {
	//nolint:gosec // the operator's notify command, an absolute path from the configuration
	cmd := exec.CommandContext(ctx, n.cmd[0], n.cmd[1:]...)
	cmd.Dir = "/"
	cmd.Env = filterEnv(os.Environ())
	cmd.Stdin = bytes.NewReader(body)
	stderr := &headWriter{max: notifyStderrMax}
	cmd.Stderr = stderr
	// Its own process group, so a timeout kills whatever it started too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = notifyWaitDelay
	err := cmd.Run()
	res := notifyResult{err: err, stderr: stderr.buf}
	if ctx.Err() != nil && err != nil {
		res.timedOut = true
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// It exited, but left a process behind that holds its stderr.
		res.err = nil
	}
	return res
}

// filterEnv is env without the variables whose name holds TOKEN, SECRET,
// PASSWORD or KEY, in any case.
func filterEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		if strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") ||
			strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "KEY") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// headWriter keeps the first max bytes written to it and discards the
// rest, so the command never blocks on a full pipe.
type headWriter struct {
	max int
	buf []byte
}

func (w *headWriter) Write(p []byte) (int, error) {
	if room := w.max - len(w.buf); room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// Close stops the Notifier: the events still waiting are dropped and
// logged, the command in flight runs to its end or its timeout, and Close
// returns then. Later Sends do nothing.
func (n *Notifier) Close() {
	n.mu.Lock()
	var lines []func()
	if !n.closed {
		n.closed = true
		if n.dropped > 0 {
			lines = append(lines, n.dropLine(n.now(), "the queue was full"))
		}
		if waiting := len(n.queue); waiting > 0 {
			n.dropped, n.firstDrop = waiting, n.queue[0]
			lines = append(lines, n.dropLine(n.now(), "serve is stopping"))
			n.queue = nil
		}
	}
	n.mu.Unlock()
	for _, l := range lines {
		l()
	}
	n.idle.Wait()
}

// notifyBridge turns the engine's events into notify events.
type notifyBridge struct {
	n  *Notifier
	st store.Store
	f  *Folder
}

// listen is the engine's listener. It runs on the goroutine that
// committed, so it only queues: what needs the store is read later, by
// the Notifier, before the command runs.
func (b *notifyBridge) listen(ev engine.Event) {
	switch ev := ev.(type) {
	case engine.GateOpened:
		b.n.Send(NotifyEvent{
			Event: EventGateOpened, Run: ev.RunID, Stage: ev.Stage, StageRun: ev.StageRunID,
			Prompt: ev.Prompt, Outcomes: ev.Outcomes, fill: b.fillGate,
		})
	case engine.GateReminder:
		b.n.Send(NotifyEvent{
			Event: EventGateReminder, Run: ev.RunID, Stage: ev.Stage, StageRun: ev.StageRunID,
			Prompt: ev.Prompt, Outcomes: ev.Outcomes, Reminder: ev.Reminder, fill: b.fillGate,
		})
	case engine.RunEnded:
		b.n.Send(NotifyEvent{Event: EventRunEnded, Run: ev.RunID, Stage: ev.Stage, Status: string(ev.Status)})
	case engine.StageChanged:
		// A new stage run of a supervisor's stage may be a hand-off; the
		// move that made it says whether it is.
		if ev.From == "" && b.isSupervisor(ev.Stage) {
			b.n.Send(NotifyEvent{Event: EventHandoff, Run: ev.RunID, Supervisor: ev.Stage, supervisorRun: ev.StageRunID, fill: b.fillHandoff})
		}
	}
}

// isSupervisor reports whether stage is the supervisor's stage of a
// pipeline of the folder, as new runs start on it.
func (b *notifyBridge) isSupervisor(stage string) bool {
	for _, s := range b.f.States() {
		if l, ok := b.f.Current(s.ID); ok && l.Def.Supervisor != nil && l.Def.Supervisor.Stage == stage {
			return true
		}
	}
	return false
}

// fillGate adds when the gate times out, or first reminds.
func (b *notifyBridge) fillGate(ctx context.Context, ev *NotifyEvent) (bool, error) {
	return true, b.st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		sr, ok, err := tx.StageRun(ctx, ev.StageRun)
		if err != nil || !ok || sr.DeadlineAt.IsZero() {
			return err
		}
		at := sr.DeadlineAt.UTC()
		ev.TimeoutAt = &at
		return nil
	})
}

// fillHandoff finds the move that entered the supervisor's stage run
// ev.supervisorRun. It is a hand-off when its detail records one; ev then names
// the stage that handed off, its stage run, its ending or outcome, and the
// reason, as the brief's handoff.reason reads it: the reason field of the
// stage's outcome, else the error the move recorded.
func (b *notifyBridge) fillHandoff(ctx context.Context, ev *NotifyEvent) (bool, error) {
	found := false
	err := b.st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		ts, err := tx.Transitions(ctx, ev.Run, 0)
		if err != nil {
			return err
		}
		i := 0
		for i < len(ts) && (ts[i].StageRunID != ev.supervisorRun || ts[i].From != "") {
			i++
		}
		if i == 0 || i == len(ts) {
			return nil
		}
		var d struct {
			Handoff *struct {
				Stage    string  `json:"stage"`
				StageRun string  `json:"stage_run"`
				Ending   *string `json:"ending"`
				Outcome  *string `json:"outcome"`
			} `json:"handoff"`
			Error string `json:"error"`
		}
		if json.Unmarshal(ts[i-1].Detail, &d) != nil || d.Handoff == nil {
			return nil
		}
		h := d.Handoff
		found = true
		ev.Stage, ev.StageRun, ev.Ending, ev.Outcome, ev.Reason = h.Stage, h.StageRun, deref(h.Ending), deref(h.Outcome), d.Error
		from, ok, err := tx.StageRun(ctx, h.StageRun)
		if err != nil || !ok {
			return err
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(from.Fields, &fields) != nil {
			return nil
		}
		if raw, ok := fields["reason"]; ok {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				ev.Reason = s
			} else {
				var c bytes.Buffer
				if json.Compact(&c, raw) == nil {
					ev.Reason = c.String()
				}
			}
		}
		return nil
	})
	return found || err != nil, err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
