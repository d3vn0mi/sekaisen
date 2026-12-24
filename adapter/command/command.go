// Package command is a harness that runs each turn as one run of a
// command: it starts the process, gives it the turn on stdin, caps and
// kills it, and reads how it ended. The command finishes its stage by
// calling stage_complete through sekaisen-mcp, or, with Stdout "result", by
// printing the result, which the harness completes for it.
//
// A turn's process belongs to the harness: it runs in its own process
// group, which is killed when the turn's cap passes, when it is aborted,
// when it exits (so nothing it started runs on) and when the harness is
// closed. Run ids carry a nonce of the harness, so an id from another
// harness value, as before a restart, reads unknown.
package command

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/brief"
)

const (
	// DefaultTurnCap is the longest turn when Options.TurnCap is zero.
	DefaultTurnCap = 90 * time.Minute
	// StdoutIgnore discards a turn's stdout.
	StdoutIgnore = "ignore"
	// StdoutResult reads a turn's stdout as its result.
	StdoutResult = "result"

	// resultMax is the most a result printed on stdout may hold.
	resultMax = 64 << 10
	// stderrMax is how much of a turn's stderr is kept.
	stderrMax = 2 << 10
	// stderrLineMax is the most of the first stderr line an error carries.
	stderrLineMax = 200
	// waitDelay is how long a turn's output may stay open after it exits,
	// as when it left a process behind that holds it.
	waitDelay = time.Second
	// completeTimeout bounds the completion of a printed result.
	completeTimeout = 30 * time.Second
	// keepEnded is how long an ended turn stays readable.
	keepEnded = 24 * time.Hour
)

// Options configure a Harness.
type Options struct {
	// Command is the program, an absolute path, and its arguments. Nothing
	// passes through a shell.
	Command []string
	// Dir is the turns' working folder; "/" when empty.
	Dir string
	// PassEnv names environment variables kept although their name holds
	// TOKEN, SECRET, PASSWORD or KEY, which are otherwise removed.
	PassEnv []string
	// TurnCap is the longest a turn may run; DefaultTurnCap when zero. A
	// turn's own cap, when shorter, applies.
	TurnCap time.Duration
	// MaxConcurrent is the lanes the harness reports; 1 when zero. It
	// starts every turn it is asked to: the engine bounds how many.
	MaxConcurrent int
	// Stdout is StdoutIgnore (when empty) or StdoutResult.
	Stdout string
	// OnTurnEnd, when not nil, is told how each turn ended.
	OnTurnEnd func(TurnEnd)
}

// TurnEnd is how a turn ended.
type TurnEnd struct {
	// Key is the turn's idempotency key.
	Key    string
	Ending adapter.Ending
	// Error is why it did not end ok; empty when it did.
	Error string
}

// Result is a result a turn printed, with the token and agent it is
// completed with.
type Result struct {
	Token     string
	Agent     string
	Outcome   string
	Fields    json.RawMessage
	Artifacts []string
}

// Completer records a printed result: it returns why the result was
// refused, empty when it was recorded, or an error when it could not be
// asked.
type Completer func(ctx context.Context, r Result) (refused string, err error)

// Harness runs turns as processes. Its methods are safe for concurrent
// use.
type Harness struct {
	o     Options
	nonce string
	now   func() time.Time // guarded by mu

	mu       sync.Mutex
	n        int
	turns    map[string]*turn
	byKey    map[string]string
	complete Completer
	closed   bool
	wg       sync.WaitGroup
}

type turn struct {
	key string
	pid int
	// Guarded by Harness.mu.
	outcome adapter.RunOutcome
	ended   time.Time
	// exited is set once the process has been waited for: its pid may be
	// reused from then on, so nothing signals its group any more.
	exited   bool
	aborted  bool
	timedOut bool
}

var (
	_ adapter.Harness = (*Harness)(nil)
	_ adapter.Aborter = (*Harness)(nil)
)

// New returns a Harness for o, or why o is not one.
func New(o Options) (*Harness, error) {
	switch {
	case len(o.Command) == 0 || o.Command[0] == "":
		return nil, errors.New("command: Options.Command must name a program")
	case !filepath.IsAbs(o.Command[0]):
		return nil, errors.New("command: Options.Command[0] must be an absolute path")
	case o.Dir != "" && !filepath.IsAbs(o.Dir):
		return nil, errors.New("command: Options.Dir must be an absolute path")
	case o.Stdout != "" && o.Stdout != StdoutIgnore && o.Stdout != StdoutResult:
		return nil, fmt.Errorf("command: Options.Stdout must be %q or %q", StdoutIgnore, StdoutResult)
	case o.TurnCap < 0:
		return nil, errors.New("command: Options.TurnCap must not be negative")
	case o.MaxConcurrent < 0:
		return nil, errors.New("command: Options.MaxConcurrent must not be negative")
	}
	if o.Dir == "" {
		o.Dir = "/"
	}
	if o.Stdout == "" {
		o.Stdout = StdoutIgnore
	}
	if o.TurnCap == 0 {
		o.TurnCap = DefaultTurnCap
	}
	if o.MaxConcurrent == 0 {
		o.MaxConcurrent = 1
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("command: a nonce: %w", err)
	}
	return &Harness{o: o, nonce: hex.EncodeToString(b[:]), now: time.Now, turns: map[string]*turn{}, byKey: map[string]string{}}, nil
}

// SetCompleter gives the harness what records a printed result. A result
// printed while there is none ends its turn as error.
func (h *Harness) SetCompleter(c Completer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.complete = c
}

// Capabilities reports the turn cap, the lanes and an abort. A command
// reports no runtime and no tools.
func (h *Harness) Capabilities(context.Context) (adapter.Capabilities, error) {
	return adapter.Capabilities{TurnCap: h.o.TurnCap, MaxConcurrent: h.o.MaxConcurrent, CanAbort: true}, nil
}

// OpenSession does nothing: a command has no session.
func (h *Harness) OpenSession(context.Context, string, string) error { return nil }

// Deliver is not supported: a command has no session to tell.
func (h *Harness) Deliver(context.Context, string, string) error {
	return errors.New("command: a command harness has no session to tell anything")
}

// turnInput is what a turn's command reads on stdin.
type turnInput struct {
	Agent          string   `json:"agent"`
	SessionKey     string   `json:"session_key"`
	IdempotencyKey string   `json:"idempotency_key"`
	Message        string   `json:"message"`
	CapMS          int64    `json:"cap_ms"`
	Tools          []string `json:"tools"`
}

// StartTurn starts the turn's process and returns its run id at once. A
// key seen before returns the run id it was given then and starts nothing.
func (h *Harness) StartTurn(_ context.Context, p adapter.StartTurn) (string, error) {
	if p.IdempotencyKey == "" {
		return "", errors.New("command: a turn needs an idempotency key")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return "", errors.New("command: the harness is closed")
	}
	h.prune(h.now())
	if id, ok := h.byKey[p.IdempotencyKey]; ok {
		return id, nil
	}

	limit := h.o.TurnCap
	if p.Cap > 0 && p.Cap < limit {
		limit = p.Cap
	}
	tools := p.Tools
	if tools == nil {
		tools = []string{}
	}
	//nolint:gosec // G117: the session key names a session, it is no secret; the token travels in the message, on stdin only
	in, err := json.Marshal(turnInput{
		Agent: p.Agent, SessionKey: p.SessionKey, IdempotencyKey: p.IdempotencyKey,
		Message: p.Message, CapMS: limit.Milliseconds(), Tools: tools,
	})
	if err != nil {
		return "", fmt.Errorf("command: turn %s: the input cannot be encoded: %w", p.IdempotencyKey, err)
	}

	//nolint:gosec // the operator's command, an absolute path from the configuration
	cmd := exec.Command(h.o.Command[0], h.o.Command[1:]...)
	cmd.Dir = h.o.Dir
	cmd.Env = append(filterEnv(os.Environ(), h.o.PassEnv), "SEKAISEN_AGENT="+p.Agent, "SEKAISEN_TURN="+p.IdempotencyKey)
	cmd.Stdin = bytes.NewReader(append(in, '\n'))
	stdout := &headWriter{}
	if h.o.Stdout == StdoutResult {
		stdout.max = resultMax
		cmd.Stdout = stdout
	}
	stderr := &headWriter{max: stderrMax}
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitDelay
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("command: turn %s: %w", p.IdempotencyKey, err)
	}

	h.n++
	id := h.nonce + "-" + strconv.Itoa(h.n)
	t := &turn{key: p.IdempotencyKey, pid: cmd.Process.Pid, outcome: adapter.RunOutcome{State: adapter.StateRunning}}
	h.turns[id] = t
	h.byKey[p.IdempotencyKey] = id
	h.wg.Go(func() { h.watch(t, cmd, limit, stdout, stderr, p) })
	return id, nil
}

// watch waits for the turn's process, kills its group, and records how it
// ended.
func (h *Harness) watch(t *turn, cmd *exec.Cmd, limit time.Duration, stdout, stderr *headWriter, p adapter.StartTurn) {
	timer := time.AfterFunc(limit, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if !t.exited && !t.aborted {
			t.timedOut = true
			killGroup(t.pid)
		}
	})
	err := cmd.Wait()
	timer.Stop()
	// Every signal to the group is sent with h.mu held and before exited is
	// set, so none reaches a process that has taken the pid since.
	h.mu.Lock()
	killGroup(t.pid) // whatever it left behind in its group
	t.exited = true
	h.mu.Unlock()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // it exited, but left a process behind that holds its output
	}

	h.mu.Lock()
	aborted, timedOut, complete := t.aborted, t.timedOut, h.complete
	h.mu.Unlock()
	end := adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK}
	switch {
	case aborted:
		end.Ending = adapter.EndingKilled
	case timedOut:
		end.Ending, end.Error = adapter.EndingTimeout, fmt.Sprintf("the turn ran past its cap of %s; its process group was killed", limit)
	case err != nil:
		end.Ending, end.Error = adapter.EndingError, err.Error()
		if line := stderrLine(stderr.buf); line != "" {
			end.Error += ": " + line
		}
	case h.o.Stdout == StdoutResult:
		if msg := h.completeResult(complete, stdout, p); msg != "" {
			end.Ending, end.Error = adapter.EndingError, msg
		}
	}

	h.mu.Lock()
	t.outcome, t.ended = end, h.now()
	onEnd := h.o.OnTurnEnd
	h.mu.Unlock()
	if onEnd != nil {
		onEnd(TurnEnd{Key: t.key, Ending: end.Ending, Error: end.Error})
	}
}

// printed is the result a turn prints with Stdout "result".
type printed struct {
	Outcome   string          `json:"outcome"`
	Fields    json.RawMessage `json:"fields"`
	Artifacts []string        `json:"artifacts"`
}

// completeResult completes the stage with the result the turn printed, if
// any, and returns why the turn ends as error, empty when it does not.
func (h *Harness) completeResult(complete Completer, stdout *headWriter, p adapter.StartTurn) string {
	if stdout.over {
		return fmt.Sprintf("its result is larger than %d KiB", resultMax>>10)
	}
	if len(bytes.TrimSpace(stdout.buf)) == 0 {
		return "" // no result: the engine reads the turn's end
	}
	var r printed
	dec := json.NewDecoder(bytes.NewReader(stdout.buf))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return "its stdout is not a result {outcome, fields, artifacts}: " + err.Error()
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "its stdout holds more than one JSON value"
	}
	if r.Outcome == "" {
		return "its result has no outcome"
	}
	if len(r.Fields) > 0 && (r.Fields[0] != '{' || string(r.Fields) == "null") {
		return "its result's fields must be an object"
	}
	tok, ok := brief.TokenFromMessage(p.Message)
	if !ok {
		return "its brief carries no completion token"
	}
	if complete == nil {
		return "the harness cannot record a result"
	}
	ctx, cancel := context.WithTimeout(context.Background(), completeTimeout)
	defer cancel()
	refused, err := complete(ctx, Result{Token: tok, Agent: p.Agent, Outcome: r.Outcome, Fields: r.Fields, Artifacts: r.Artifacts})
	switch {
	case err != nil:
		return "its result could not be recorded: " + err.Error()
	case refused != "":
		return "the result was refused: " + refused
	}
	return ""
}

// ReadRunOutcome reports the turn: running, ended, or unknown for an id
// this harness did not give or has forgotten.
func (h *Harness) ReadRunOutcome(_ context.Context, runID string) (adapter.RunOutcome, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.turns[runID]
	if !ok {
		return adapter.RunOutcome{State: adapter.StateUnknown}, nil
	}
	return t.outcome, nil
}

// AbortTurn kills the turn's process group, and reports whether its
// process was still running. A turn whose process has exited, and whose
// result is being recorded, is not aborted.
func (h *Harness) AbortTurn(_ context.Context, runID string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.turns[runID]
	if !ok || t.exited {
		return false, nil
	}
	t.aborted = true
	killGroup(t.pid)
	return true, nil
}

// Close kills every running turn and waits until each has been recorded.
// It starts no turn afterwards.
func (h *Harness) Close() {
	h.mu.Lock()
	h.closed = true
	for _, t := range h.turns {
		if !t.exited {
			t.aborted = true
			killGroup(t.pid)
		}
	}
	h.mu.Unlock()
	h.wg.Wait()
}

// prune forgets the turns that ended more than keepEnded before now. It
// runs with h.mu held.
func (h *Harness) prune(now time.Time) {
	for id, t := range h.turns {
		if !t.ended.IsZero() && now.Sub(t.ended) > keepEnded {
			delete(h.turns, id)
			delete(h.byKey, t.key)
		}
	}
}

// killGroup kills the process group pid leads. The group may be gone
// already, which is not an error worth telling.
func killGroup(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL) // the group may be gone already
}

// filterEnv is env without the variables whose name holds TOKEN, SECRET,
// PASSWORD or KEY, in any case, unless keep names them.
func filterEnv(env, keep []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		secret := strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") ||
			strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "KEY")
		if secret && !slices.Contains(keep, name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// headWriter keeps the first max bytes written to it and discards the
// rest, so the process never blocks on a full pipe; over reports that some
// were discarded.
type headWriter struct {
	max  int
	buf  []byte
	over bool
}

func (w *headWriter) Write(p []byte) (int, error) {
	room := w.max - len(w.buf)
	if room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
	}
	if len(p) > max(room, 0) {
		w.over = true
	}
	return len(p), nil
}

// stderrLine is the first line of stderr that is not blank, without control
// characters, at most 200 bytes of valid UTF-8.
func stderrLine(stderr []byte) string {
	var line string
	for l := range strings.Lines(string(stderr)) {
		if strings.TrimSpace(l) != "" {
			line = l
			break
		}
	}
	line = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, line)
	if len(line) > stderrLineMax {
		line = line[:stderrLineMax]
		for !utf8.ValidString(line) {
			line = line[:len(line)-1]
		}
	}
	return strings.TrimSpace(line)
}
