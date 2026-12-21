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
	var outcome string
	if err := h.call(ctx, sc, "", "outcome", &outcome); err != nil {
		return "", err
	}
	return outcome, nil
}

func (h *hook) action(ctx context.Context, sc host.StageCtx, key string) error {
	return h.call(ctx, sc, key, "", nil)
}

func (h *hook) fact(ctx context.Context, sc host.StageCtx) (bool, error) {
	var holds bool
	if err := h.call(ctx, sc, "", "holds", &holds); err != nil {
		return false, err
	}
	return holds, nil
}

// call runs the hook once for sc and, when answer is not nil, reads its
// stdout as the one-key object {"<field>": <answer>}. A failure is logged,
// with the head of the hook's stderr, and returned as an error that names
// the hook.
func (h *hook) call(ctx context.Context, sc host.StageCtx, key, field string, answer any) error {
	stderr, err := h.run(ctx, sc, key, field, answer)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("hook %s %s: %w", h.kind, h.name, err)
	attrs := []any{"kind", h.kind, "name", h.name, "run", sc.RunID, "stage", sc.Stage, "err", err.Error()}
	if len(stderr) > 0 {
		attrs = append(attrs, "stderr", string(stderr))
	}
	h.log.Warn("hook failed", attrs...)
	return err
}

func (h *hook) run(ctx context.Context, sc host.StageCtx, key, field string, answer any) ([]byte, error) {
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
		return nil, fmt.Errorf("the request cannot be encoded: %w", err)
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
		return res.stderr, fmt.Errorf("timed out after %s; its process group was killed", h.timeout)
	case res.timedOut:
		return res.stderr, context.Cause(ctx)
	case res.err != nil:
		if line := stderrLine(res.stderr); line != "" {
			return res.stderr, fmt.Errorf("%w: %s", res.err, line)
		}
		return res.stderr, res.err
	case answer == nil:
		return nil, nil
	case res.overflow:
		return res.stderr, fmt.Errorf("it printed more than %d KiB", hookStdoutMax>>10)
	}
	if err := decodeAnswer(res.stdout, field, answer); err != nil {
		return res.stderr, fmt.Errorf("its answer is not {%q: ...}: %w", field, err)
	}
	return nil, nil
}

// decodeAnswer reads data as exactly one JSON object with the one key
// field, spelled exactly so and given once, and its value, not null, into
// answer.
func decodeAnswer(data []byte, field string, answer any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errors.New("it is not a JSON object")
	}
	var raw json.RawMessage
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		k, _ := tok.(string)
		if k != field {
			return fmt.Errorf("unknown key %q", k)
		}
		if raw != nil {
			return fmt.Errorf("key %q given twice", k)
		}
		if err := dec.Decode(&raw); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("more than one JSON value")
	}
	if raw == nil || string(raw) == "null" {
		return fmt.Errorf("no value for %q", field)
	}
	return json.Unmarshal(raw, answer)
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
	if len(line) > hookStderrLine {
		line = line[:hookStderrLine]
		for !utf8.ValidString(line) {
			line = line[:len(line)-1]
		}
	}
	return strings.TrimSpace(line)
}
