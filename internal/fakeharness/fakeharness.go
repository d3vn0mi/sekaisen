// Package fakeharness is an in-memory harness for tests and the simulator.
// It records every call, hands out run ids fr_1, fr_2, … and, like a real
// harness, starts a turn only once per idempotency key. A turn runs until
// its outcome is set; aborts succeed, and an answer resumes a turn whose
// outcome was set waiting on a person.
//
// Hooks run outside the harness's lock, so a hook may call back into the
// engine, which may call the harness again.
package fakeharness

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
)

// Session is one OpenSession call.
type Session struct {
	Agent string
	Key   string
}

// Answer is one Respond call.
type Answer struct {
	RunID string
	Text  string
}

// Delivery is one Deliver call.
type Delivery struct {
	SessionKey string
	Message    string
}

// Harness is the fake. Its zero value is not ready; use New.
type Harness struct {
	mu        sync.Mutex
	caps      adapter.Capabilities
	calls     []adapter.StartTurn
	opened    []Session
	aborted   []string
	delivered []Delivery
	answers   []Answer
	outcomes  map[string]adapter.RunOutcome
	byKey     map[string]string
	runIDs    map[string]bool
	started   int

	onCapabilities func(ctx context.Context) error
	beforeStart    func(ctx context.Context, p adapter.StartTurn) error
	afterStart     func(ctx context.Context, p adapter.StartTurn, runID string) error
	beforeRead     func(ctx context.Context, runID string) error
	onRead         func(ctx context.Context, runID string) (adapter.RunOutcome, error)
	onAbort        func(ctx context.Context, runID string) (bool, error)
	onRespond      func(ctx context.Context, runID, answer string) error
}

var (
	_ adapter.Harness   = (*Harness)(nil)
	_ adapter.Aborter   = (*Harness)(nil)
	_ adapter.Responder = (*Harness)(nil)
)

// DefaultCapabilities are what a new fake reports: a turn cap of ten
// minutes, eight turns at once, aborts, the runtime of each ended turn
// reported, and no subscription provider.
func DefaultCapabilities() adapter.Capabilities {
	return adapter.Capabilities{TurnCap: 10 * time.Minute, MaxConcurrent: 8, CanAbort: true, ReportsRuntime: true}
}

// New is a fake with DefaultCapabilities and no turns.
func New() *Harness {
	return &Harness{
		caps:     DefaultCapabilities(),
		outcomes: map[string]adapter.RunOutcome{},
		byKey:    map[string]string{},
		runIDs:   map[string]bool{},
	}
}

// SetCapabilities replaces what Capabilities reports.
func (h *Harness) SetCapabilities(c adapter.Capabilities) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.caps = c
}

// OnCapabilities installs fn, which runs before Capabilities answers; an
// error from it is Capabilities' error. nil removes it.
func (h *Harness) OnCapabilities(fn func(ctx context.Context) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onCapabilities = fn
}

// BeforeStart installs fn, which runs inside StartTurn, after the call is
// recorded and before it returns. An error from it refuses the turn; fn may
// also call back into the engine, as a fast agent would. nil removes it.
func (h *Harness) BeforeStart(fn func(ctx context.Context, p adapter.StartTurn) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.beforeStart = fn
}

// AfterStart installs fn, which runs inside StartTurn once the turn is
// started under its key, before StartTurn returns. An error from it is
// StartTurn's error while the turn stays started, as when the answer to a
// request the harness took is lost on the way back (wrap
// adapter.ErrMaybeStarted for that). nil removes it.
func (h *Harness) AfterStart(fn func(ctx context.Context, p adapter.StartTurn, runID string) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.afterStart = fn
}

// BeforeRead installs fn, which runs inside ReadRunOutcome before it
// answers, like BeforeStart. nil removes it.
func (h *Harness) BeforeRead(fn func(ctx context.Context, runID string) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.beforeRead = fn
}

// OnRead installs fn, whose answer ReadRunOutcome gives instead of the
// fake's own, after BeforeRead. nil removes it.
func (h *Harness) OnRead(fn func(ctx context.Context, runID string) (adapter.RunOutcome, error)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onRead = fn
}

// OnAbort installs fn, whose answer AbortTurn gives instead of true. The
// call is recorded either way. nil removes it.
func (h *Harness) OnAbort(fn func(ctx context.Context, runID string) (bool, error)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onAbort = fn
}

// OnRespond installs fn, which Respond runs instead of resuming the turn:
// its error is Respond's, and the outcome set is left as it is. The call is
// recorded either way. nil removes it.
func (h *Harness) OnRespond(fn func(ctx context.Context, runID, answer string) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onRespond = fn
}

// SetOutcome sets what ReadRunOutcome reports for runID from now on. An
// outcome of state unknown makes the harness forget the turn.
func (h *Harness) SetOutcome(runID string, o adapter.RunOutcome) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.outcomes[runID] = copyOutcome(o)
}

// Adopt takes over a turn a harness accepted before this fake existed (one
// that outlived a crashed engine): a resend under its key gets runID back.
// When runID is one of this fake's own (fr_<n>), the ids handed out next
// continue after it, so they never collide.
func (h *Harness) Adopt(idempotencyKey, runID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.byKey[idempotencyKey] = runID
	h.runIDs[runID] = true
	if n, ok := ownNumber(runID); ok && n > h.started {
		h.started = n
	}
}

// ownNumber is n of a run id fr_<n>.
func ownNumber(runID string) (int, bool) {
	digits, ok := strings.CutPrefix(runID, "fr_")
	if !ok || digits == "" || strings.Trim(digits, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	return n, err == nil
}

// Calls is every StartTurn call so far, in order, including refused ones.
func (h *Harness) Calls() []adapter.StartTurn {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]adapter.StartTurn, len(h.calls))
	for i, p := range h.calls {
		out[i] = copyStart(p)
	}
	return out
}

// Opened is every OpenSession call so far, in order.
func (h *Harness) Opened() []Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.opened)
}

// Aborted is the run id of every AbortTurn call so far, in order.
func (h *Harness) Aborted() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.aborted)
}

// Answers is every Respond call so far, in order, including refused ones.
func (h *Harness) Answers() []Answer {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.answers)
}

// Delivered is every Deliver call so far, in order.
func (h *Harness) Delivered() []Delivery {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.delivered)
}

// Capabilities reports the capabilities set, after OnCapabilities.
func (h *Harness) Capabilities(ctx context.Context) (adapter.Capabilities, error) {
	h.mu.Lock()
	hook := h.onCapabilities
	h.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return adapter.Capabilities{}, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.caps, nil
}

// OpenSession records the call.
func (h *Harness) OpenSession(_ context.Context, agent, key string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opened = append(h.opened, Session{Agent: agent, Key: key})
	return nil
}

// StartTurn records the call, runs BeforeStart, and returns the run id of
// the turn under p.IdempotencyKey, starting one when the key is new; then
// AfterStart, whose error is returned instead.
func (h *Harness) StartTurn(ctx context.Context, p adapter.StartTurn) (string, error) {
	h.mu.Lock()
	h.calls = append(h.calls, copyStart(p))
	hook := h.beforeStart
	h.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, copyStart(p)); err != nil {
			return "", err
		}
	}
	runID, after := h.startUnder(p.IdempotencyKey)
	if after != nil {
		if err := after(ctx, copyStart(p), runID); err != nil {
			return "", err
		}
	}
	return runID, nil
}

// startUnder is the run id of the turn under key, started when the key is
// new, and the AfterStart hook.
func (h *Harness) startUnder(key string) (string, func(context.Context, adapter.StartTurn, string) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if known, ok := h.byKey[key]; ok {
		return known, h.afterStart
	}
	h.started++
	runID := "fr_" + strconv.Itoa(h.started)
	h.byKey[key] = runID
	h.runIDs[runID] = true
	return runID, h.afterStart
}

// ReadRunOutcome runs BeforeRead, then reports the outcome set for runID:
// running for a turn it started or adopted without one, unknown for any
// other.
func (h *Harness) ReadRunOutcome(ctx context.Context, runID string) (adapter.RunOutcome, error) {
	h.mu.Lock()
	before, read := h.beforeRead, h.onRead
	h.mu.Unlock()
	if before != nil {
		if err := before(ctx, runID); err != nil {
			return adapter.RunOutcome{}, err
		}
	}
	if read != nil {
		o, err := read(ctx, runID)
		return copyOutcome(o), err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if o, ok := h.outcomes[runID]; ok {
		return copyOutcome(o), nil
	}
	if h.runIDs[runID] {
		return adapter.RunOutcome{State: adapter.StateRunning}, nil
	}
	return adapter.RunOutcome{State: adapter.StateUnknown}, nil
}

// AbortTurn records the call and reports the turn aborted, or what OnAbort
// answers.
func (h *Harness) AbortTurn(ctx context.Context, runID string) (bool, error) {
	h.mu.Lock()
	h.aborted = append(h.aborted, runID)
	hook := h.onAbort
	h.mu.Unlock()
	if hook != nil {
		return hook(ctx, runID)
	}
	return true, nil
}

// Respond records the call and resumes the turn runID, whose outcome must
// be set waiting on a person: it reports running from then on. Any other
// turn refuses the answer. OnRespond answers instead, when installed.
func (h *Harness) Respond(ctx context.Context, runID, answer string) error {
	h.mu.Lock()
	h.answers = append(h.answers, Answer{RunID: runID, Text: answer})
	hook := h.onRespond
	h.mu.Unlock()
	if hook != nil {
		return hook(ctx, runID, answer)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if o, ok := h.outcomes[runID]; !ok || o.State != adapter.StateInputRequired {
		return errors.New("turn " + runID + " is not waiting on a person")
	}
	h.outcomes[runID] = adapter.RunOutcome{State: adapter.StateRunning}
	return nil
}

// Deliver records the call.
func (h *Harness) Deliver(_ context.Context, sessionKey, message string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.delivered = append(h.delivered, Delivery{SessionKey: sessionKey, Message: message})
	return nil
}

func copyStart(p adapter.StartTurn) adapter.StartTurn {
	p.Tools = slices.Clone(p.Tools)
	return p
}

func copyOutcome(o adapter.RunOutcome) adapter.RunOutcome {
	if o.Runtime != nil {
		rt := *o.Runtime
		o.Runtime = &rt
	}
	return o
}
