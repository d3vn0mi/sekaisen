package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/d3vn0mi/sekaisen/host"
)

const (
	// hookStdoutMax is the most a hook may print on stdout.
	hookStdoutMax = 64 << 10
	// hookStderrLine is the most of a failed hook's first stderr line its
	// error carries.
	hookStderrLine = 200
)

// hookRequest is what a hook reads on its stdin, as one JSON object.
type hookRequest struct {
	Kind           string         `json:"kind"`
	Name           string         `json:"name"`
	Run            string         `json:"run"`
	Stage          string         `json:"stage"`
	Now            string         `json:"now"`
	Inputs         any            `json:"inputs"`
	Stages         map[string]any `json:"stages"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
}

// hook is one configured command, run once per call.
type hook struct {
	kind, name string
	argv       []string
	timeout    time.Duration // zero: the engine's call timeout alone
	log        *slog.Logger
}

// errHookTimeout is the cause of a call ctx whose hook's own timeout passed.
var errHookTimeout = errors.New("the hook's timeout passed")

// NewHookRegistry returns a registry holding every hook of h as a check, an
// action or a fact of its name; a nil h gives an empty registry. A failed
// call is logged to logw.
func NewHookRegistry(h *HooksConfig, logw io.Writer) (*host.Registry, error) {
	reg := host.NewRegistry()
	if h == nil {
		return reg, nil
	}
	log := newLogger(logw)
	mk := func(kind, name string, c HookConfig) *hook {
		return &hook{kind: kind, name: name, argv: c.Command, timeout: c.Timeout, log: log}
	}
	for name, c := range h.Checks {
		hk := mk("check", name, c)
		if err := reg.RegisterCheck(name, hk.check); err != nil {
			return nil, err
		}
	}
	for name, c := range h.Actions {
		hk := mk("action", name, c)
		if err := reg.RegisterAction(name, hk.action); err != nil {
			return nil, err
		}
	}
	for name, c := range h.Facts {
		hk := mk("fact", name, c)
		if err := reg.RegisterFact(name, hk.fact); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

func (h *hook) check(ctx context.Context, sc host.StageCtx) (string, error) {
	var a struct {
		Outcome *string `json:"outcome"`
	}
	if err := h.call(ctx, sc, "", &a, func() bool { return a.Outcome != nil }); err != nil {
		return "", err
	}
	return *a.Outcome, nil
}

func (h *hook) action(ctx context.Context, sc host.StageCtx, key string) error {
	return h.call(ctx, sc, key, nil, nil)
}

func (h *hook) fact(ctx context.Context, sc host.StageCtx) (bool, error) {
	var a struct {
		Holds *bool `json:"holds"`
	}
	if err := h.call(ctx, sc, "", &a, func() bool { return a.Holds != nil }); err != nil {
		return false, err
	}
	return *a.Holds, nil
}

// call runs the hook once for sc and, when answer is not nil, reads its
// stdout into answer, which complete then checks. A failure is logged and
// returned as an error that names the hook.
func (h *hook) call(ctx context.Context, sc host.StageCtx, key string, answer any, complete func() bool) error {
	err := h.run(ctx, sc, key, answer, complete)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("hook %s %s: %w", h.kind, h.name, err)
	h.log.Warn("hook failed", "kind", h.kind, "name", h.name, "run", sc.RunID, "stage", sc.Stage, "err", err.Error())
	return err
}

func (h *hook) run(ctx context.Context, sc host.StageCtx, key string, answer any, complete func() bool) error {
	req := hookRequest{
		Kind: h.kind, Name: h.name, Run: sc.RunID, Stage: sc.Stage,
		Now:    sc.Now.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		Inputs: sc.Inputs, Stages: map[string]any{}, IdempotencyKey: key,
	}
	if sc.Stages != nil {
		req.Stages = sc.Stages()
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("the request cannot be encoded: %w", err)
	}
	body = append(body, '\n')

	if h.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, h.timeout, errHookTimeout)
		defer cancel()
	}
	stdoutMax := 0
	if answer != nil {
		stdoutMax = hookStdoutMax
	}
	res := runProc(ctx, h.argv, body, stdoutMax)
	switch {
	case res.timedOut && errors.Is(context.Cause(ctx), errHookTimeout):
		return fmt.Errorf("timed out after %s; its process group was killed", h.timeout)
	case res.timedOut:
		return context.Cause(ctx)
	case res.err != nil:
		if line := stderrLine(res.stderr); line != "" {
			return fmt.Errorf("%w: %s", res.err, line)
		}
		return res.err
	case answer == nil:
		return nil
	case res.overflow:
		return fmt.Errorf("it printed more than %d KiB", hookStdoutMax>>10)
	}
	dec := json.NewDecoder(bytes.NewReader(res.stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(answer); err != nil {
		return fmt.Errorf("its answer is not one JSON object of the expected shape: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("its answer is more than one JSON value")
	}
	if !complete() {
		return errors.New("its answer lacks its value")
	}
	return nil
}

// stderrLine is the first line of stderr, without control characters, at
// most 200 bytes of valid UTF-8.
func stderrLine(stderr []byte) string {
	line, _, _ := strings.Cut(string(stderr), "\n")
	line = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, line)
	if len(line) > hookStderrLine {
		line = line[:hookStderrLine]
		for !utf8.ValidString(line) {
			line = line[:len(line)-1]
		}
	}
	return strings.TrimSpace(line)
}
