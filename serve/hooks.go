package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/internal/proc"
)

const (
	// hookStdoutMax is the most a hook may print on stdout.
	hookStdoutMax = 64 << 10
)

// hookRequest is what a hook reads on its stdin, as one JSON object.
type hookRequest struct {
	Kind           string         `json:"kind"`
	Name           string         `json:"name"`
	Step           string         `json:"step,omitempty"`
	Run            string         `json:"run"`
	Stage          string         `json:"stage"`
	Now            string         `json:"now"`
	Inputs         any            `json:"inputs"`
	Stages         map[string]any `json:"stages"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
	Handle         string         `json:"handle,omitempty"`
}

// hook is one configured command, run once per call.
type hook struct {
	kind, name string
	step       string // a job's step; empty for the other kinds
	argv       []string
	timeout    time.Duration // zero: the engine's call timeout alone
	log        *slog.Logger
	set        *hookSet
}

// hookSet counts the hook processes of one registry that run, so serve can
// wait for them before it exits: a call the engine abandoned at its call
// timeout, or when it stopped, runs on until its process group is killed
// and its output closed. Unlike a sync.WaitGroup, a hook may start while
// wait waits.
type hookSet struct {
	mu   sync.Mutex
	n    int
	idle sync.Cond
}

func newHookSet() *hookSet {
	s := &hookSet{}
	s.idle.L = &s.mu
	return s
}

func (s *hookSet) start() {
	s.mu.Lock()
	s.n++
	s.mu.Unlock()
}

func (s *hookSet) done() {
	s.mu.Lock()
	s.n--
	if s.n == 0 {
		s.idle.Broadcast()
	}
	s.mu.Unlock()
}

// wait returns once no hook process of the set runs.
func (s *hookSet) wait() {
	s.mu.Lock()
	for s.n > 0 {
		s.idle.Wait()
	}
	s.mu.Unlock()
}

// errHookTimeout is the cause of a call ctx whose hook's own timeout passed.
var errHookTimeout = errors.New("the hook's timeout passed")

// NewHookRegistry returns a registry holding every hook of h as a check, an
// action or a fact of its name, and the names of each job; a nil h gives an
// empty registry. A failed call is logged to logw. A caller cannot wait
// here for hook processes an abandoned call left running, nor sweep the
// jobs' state of ended runs; serve itself does both.
func NewHookRegistry(h *HooksConfig, logw io.Writer) (*host.Registry, error) {
	reg, _, _, err := newHooks(h, logw)
	return reg, err
}

// newHooks is NewHookRegistry with the set of its hooks' processes and the
// jobs' state, nil without jobs.
func newHooks(h *HooksConfig, logw io.Writer) (*host.Registry, *hookSet, *jobStore, error) {
	reg, set := host.NewRegistry(), newHookSet()
	if h == nil {
		return reg, set, nil, nil
	}
	log := newLogger(logw)
	mk := func(kind, name string, c HookConfig) *hook {
		return &hook{kind: kind, name: name, argv: c.Command, timeout: c.Timeout, log: log, set: set}
	}
	for name, c := range h.Checks {
		hk := mk("check", name, c)
		if err := reg.RegisterCheck(name, hk.check); err != nil {
			return nil, nil, nil, err
		}
	}
	for name, c := range h.Actions {
		hk := mk("action", name, c)
		if err := reg.RegisterAction(name, hk.action); err != nil {
			return nil, nil, nil, err
		}
	}
	for name, c := range h.Facts {
		hk := mk("fact", name, c)
		if err := reg.RegisterFact(name, hk.fact); err != nil {
			return nil, nil, nil, err
		}
	}
	jobs, err := registerJobs(reg, h, mk, log)
	if err != nil {
		return nil, nil, nil, err
	}
	return reg, set, jobs, nil
}

// callArgs is what one call adds to the request, and how its answer is read.
type callArgs struct {
	key, handle string
	// read reads stdout; nil ignores it. shape names the answer in the
	// error for one read refuses.
	read  func(stdout []byte) error
	shape string
}

// answerOf reads stdout as the one-key object {"<field>": <answer>}.
func answerOf(field string, answer any) callArgs {
	return callArgs{
		read:  func(b []byte) error { return decodeAnswer(b, field, answer) },
		shape: fmt.Sprintf("{%q: ...}", field),
	}
}

func (h *hook) check(ctx context.Context, sc host.StageCtx) (string, error) {
	var outcome string
	if err := h.call(ctx, sc, answerOf("outcome", &outcome)); err != nil {
		return "", err
	}
	return outcome, nil
}

func (h *hook) action(ctx context.Context, sc host.StageCtx, key string) error {
	return h.call(ctx, sc, callArgs{key: key})
}

func (h *hook) fact(ctx context.Context, sc host.StageCtx) (bool, error) {
	var holds bool
	if err := h.call(ctx, sc, answerOf("holds", &holds)); err != nil {
		return false, err
	}
	return holds, nil
}

// label is how errors and the log name the hook: its kind and name, and a
// job's step.
func (h *hook) label() string {
	if h.step != "" {
		return h.kind + " " + h.name + " " + h.step
	}
	return h.kind + " " + h.name
}

// call runs the hook once for sc and reads its stdout with a.read. A
// failure is logged, with the head of the hook's stderr, and returned as an
// error that names the hook. A hook stopped because its caller went away,
// as when serve stops, is returned but not logged: it did not fail.
func (h *hook) call(ctx context.Context, sc host.StageCtx, a callArgs) error {
	h.set.start()
	defer h.set.done()
	stderr, err := h.run(ctx, sc, a)
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		// Killed because its caller went away: a failure of the hook's own,
		// even one as serve stops, is still logged below.
		return fmt.Errorf("hook %s: %w", h.label(), err)
	}
	err = fmt.Errorf("hook %s: %w", h.label(), err)
	attrs := []any{"kind", h.kind, "name", h.name}
	if h.step != "" {
		attrs = append(attrs, "step", h.step)
	}
	attrs = append(attrs, "run", sc.RunID, "stage", sc.Stage, "err", err.Error())
	if len(stderr) > 0 {
		attrs = append(attrs, "stderr", string(stderr))
	}
	h.log.Warn("hook failed", attrs...)
	return err
}

func (h *hook) run(ctx context.Context, sc host.StageCtx, a callArgs) ([]byte, error) {
	req := hookRequest{
		Kind: h.kind, Name: h.name, Step: h.step, Run: sc.RunID, Stage: sc.Stage,
		Now:    sc.Now.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		Inputs: sc.Inputs, Stages: map[string]any{}, IdempotencyKey: a.key, Handle: a.handle,
	}
	if sc.Stages != nil {
		req.Stages = sc.Stages()
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("the request cannot be encoded: %w", err)
	}
	body = append(body, '\n')

	if h.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, h.timeout, errHookTimeout)
		defer cancel()
	}
	stdoutMax := 0
	if a.read != nil {
		stdoutMax = hookStdoutMax
	}
	res := runProc(ctx, h.argv, body, stdoutMax)
	switch {
	case res.timedOut && errors.Is(context.Cause(ctx), errHookTimeout):
		return res.stderr, fmt.Errorf("timed out after %s; its process group was killed", h.timeout)
	case res.timedOut:
		return res.stderr, context.Cause(ctx)
	case res.err != nil:
		if line := proc.StderrLine(res.stderr); line != "" {
			return res.stderr, fmt.Errorf("%w: %s", res.err, line)
		}
		return res.stderr, res.err
	case a.read == nil:
		return nil, nil
	case res.overflow:
		return res.stderr, fmt.Errorf("it printed more than %d KiB", hookStdoutMax>>10)
	}
	if err := a.read(res.stdout); err != nil {
		return res.stderr, fmt.Errorf("its answer is not %s: %w", a.shape, err)
	}
	return nil, nil
}

// decodeAnswer reads data as exactly one JSON object with the one key
// field, spelled exactly so and given once, and its value, not null, into
// answer.
func decodeAnswer(data []byte, field string, answer any) error {
	seen, err := decodeObject(data, map[string]any{field: answer})
	if err != nil {
		return err
	}
	if !seen[field] {
		return fmt.Errorf("no value for %q", field)
	}
	return nil
}

// decodeObject reads data as exactly one JSON object whose keys are keys of
// fields, each spelled exactly so and given once, and decodes each value,
// not null, into its field. It returns the keys given.
func decodeObject(data []byte, fields map[string]any) (map[string]bool, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("it is not a JSON object")
	}
	raw := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := tok.(string)
		if _, ok := fields[k]; !ok {
			return nil, fmt.Errorf("unknown key %q", k)
		}
		if _, ok := raw[k]; ok {
			return nil, fmt.Errorf("key %q given twice", k)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		raw[k] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one JSON value")
	}
	seen := map[string]bool{}
	for _, k := range slices.Sorted(maps.Keys(raw)) {
		v := raw[k]
		if string(v) == "null" {
			return nil, fmt.Errorf("no value for %q", k)
		}
		if err := json.Unmarshal(v, fields[k]); err != nil {
			return nil, err
		}
		seen[k] = true
	}
	return seen, nil
}
