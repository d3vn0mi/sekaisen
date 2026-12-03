package openclaw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
)

var (
	_ adapter.Harness = (*Adapter)(nil)
	_ adapter.Aborter = (*Adapter)(nil)
)

// The capabilities reported when Options leave them unset.
const (
	defaultTurnCap              = 90 * time.Minute
	defaultMaxConcurrent        = 8
	defaultSubscriptionProvider = "claude-cli"
)

// maxRunIDLen bounds a run id: the engine keeps at most 1000 UTF-16 units of
// one, and a run id cut short could no longer be read. Run ids are ASCII.
const maxRunIDLen = 1000

// runIDSep joins the session key and the gateway's run id in the run id
// this adapter hands the engine. Neither part holds it: session keys are
// built from [a-z0-9_:-], and the gateway's run id is the engine's turn key.
const runIDSep = "|"

// Capabilities reports what Options set. No call is made. The runtime a
// turn ran on is not reported as trustworthy: the gateway names the model
// it selected, and only names a fallback while a fallback notice is
// active, which no check has yet shown for every fallback.
func (a *Adapter) Capabilities(context.Context) (adapter.Capabilities, error) {
	caps := adapter.Capabilities{
		TurnCap:              a.o.TurnCap,
		MaxConcurrent:        a.o.MaxConcurrent,
		CanAbort:             true,
		SubscriptionProvider: a.o.SubscriptionProvider,
		ReportsRuntime:       false,
	}
	if caps.TurnCap == 0 {
		caps.TurnCap = defaultTurnCap
	}
	if caps.MaxConcurrent == 0 {
		caps.MaxConcurrent = defaultMaxConcurrent
	}
	if caps.SubscriptionProvider == "" {
		caps.SubscriptionProvider = defaultSubscriptionProvider
	}
	return caps, nil
}

// OpenSession does nothing: a turn's first request creates its session.
func (a *Adapter) OpenSession(context.Context, string, string) error { return nil }

// Deliver is not supported: the gateway's transcript-only message needs
// operator.admin, which this client never asks for, and its other way to
// tell a session something starts a turn.
func (a *Adapter) Deliver(context.Context, string, string) error {
	return errors.New("openclaw: deliver is not supported: a transcript-only message needs operator.admin, and a session message starts a turn")
}

// agentParams is the agent request. The gateway uses the idempotency key as
// the run's id, and keeps it in memory for a few minutes to answer a resend
// with the same run.
type agentParams struct {
	Message        string `json:"message"`
	AgentID        string `json:"agentId"`
	SessionKey     string `json:"sessionKey"`
	IdempotencyKey string `json:"idempotencyKey"`
	Deliver        bool   `json:"deliver"`
	// Timeout is the turn's cap in whole seconds; none when the cap is
	// unset.
	Timeout *int64 `json:"timeout,omitempty"`
}

// runAnswer is the agent request's first answer, its acceptance (or, for a
// key the gateway still remembers, the run's final answer).
type runAnswer struct {
	RunID  string `json:"runId"`
	Status string `json:"status"`
}

// StartTurn starts one turn of p.Agent in the session p.SessionKey maps to
// and returns its run id.
//
// The key is first looked up in the session's task ledger: a turn already
// there is returned as started and nothing is sent, so a gateway restart
// that lost the gateway's own memory of the key cannot start it twice. A
// ledger that cannot be read is an error, and nothing is sent.
//
// The request waits only the request timeout, since the gateway accepts a
// turn before running it. A request that may have reached the gateway
// without its answer coming back (the connection dropped or the answer
// timed out after it was sent) returns an error wrapping
// adapter.ErrMaybeStarted; a request the gateway refused is an ordinary
// error. The message is never part of an error.
//
// p.Tools is not sent: the gateway grants an agent's tools from its own
// configuration, not per turn.
func (a *Adapter) StartTurn(ctx context.Context, p adapter.StartTurn) (string, error) {
	if !slices.Contains(a.o.Agents, p.Agent) {
		return "", fmt.Errorf("openclaw: agent %q is not listed in the adapter's Agents", p.Agent)
	}
	if p.IdempotencyKey == "" {
		return "", errors.New("openclaw: a turn needs an idempotency key")
	}
	key, err := sessionKeyFor(p.SessionKey, p.Agent)
	if err != nil {
		return "", err
	}
	if strings.Contains(key, runIDSep) {
		return "", fmt.Errorf("openclaw: the session key of turn %s holds %q, which this adapter uses to join it to the turn key", p.IdempotencyKey, runIDSep)
	}
	if len(key)+len(runIDSep)+len(p.IdempotencyKey) > maxRunIDLen {
		return "", fmt.Errorf("openclaw: the session key and turn key of turn %s are over %d characters together", p.IdempotencyKey, maxRunIDLen)
	}
	row, err := a.findTask(ctx, key, p.IdempotencyKey)
	if err != nil {
		return "", fmt.Errorf("openclaw: turn %s: looking for it before sending it: %w", p.IdempotencyKey, err)
	}
	if row != nil {
		return runIDOf(key, p.IdempotencyKey), nil
	}
	params := agentParams{
		Message: p.Message, AgentID: p.Agent, SessionKey: key, IdempotencyKey: p.IdempotencyKey, Deliver: false,
	}
	if p.Cap > 0 {
		secs := int64((p.Cap + time.Second - 1) / time.Second)
		params.Timeout = &secs
	}
	raw, err := a.c.call(ctx, "agent", params, callOptions{})
	if err != nil {
		var re *RequestError
		if errors.As(err, &re) && re.Sent {
			return "", fmt.Errorf("openclaw: turn %s: %w: %w", p.IdempotencyKey, adapter.ErrMaybeStarted, err)
		}
		return "", fmt.Errorf("openclaw: turn %s: %w", p.IdempotencyKey, err)
	}
	var ans runAnswer
	if err := json.Unmarshal(raw, &ans); err != nil {
		return "", fmt.Errorf("openclaw: turn %s: %w: the gateway's answer cannot be read: %w", p.IdempotencyKey, adapter.ErrMaybeStarted, err)
	}
	// The gateway runs a turn under its idempotency key. Another run id
	// would make a resend miss the ledger row and the read match a key
	// that is not the row's, so the turn is refused; it may be running, so
	// the lease holds.
	if ans.RunID != "" && ans.RunID != p.IdempotencyKey {
		err := fmt.Errorf("openclaw: turn %s: %w: the gateway accepted it under a different run id", p.IdempotencyKey, adapter.ErrMaybeStarted)
		a.c.report("a turn was accepted under a run id other than its key", err)
		return "", err
	}
	return runIDOf(key, p.IdempotencyKey), nil
}

// sessionsAbortParams asks the gateway to abort one run of a session.
type sessionsAbortParams struct {
	Key   string `json:"key"`
	RunID string `json:"runId"`
}

// AbortTurn aborts the run in its session, and reports whether the gateway
// aborted it; one that was not running is not aborted. A run this adapter
// aborted reads as killed afterwards, whatever its ledger row says.
func (a *Adapter) AbortTurn(ctx context.Context, runID string) (bool, error) {
	key, run, ok := splitRunID(runID)
	if !ok {
		return false, nil
	}
	raw, err := a.c.call(ctx, "sessions.abort", sessionsAbortParams{Key: key, RunID: run}, callOptions{})
	if err != nil {
		return false, fmt.Errorf("openclaw: aborting turn %s: %w", runID, err)
	}
	var ans struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &ans); err != nil {
		return false, fmt.Errorf("openclaw: aborting turn %s: the gateway's answer cannot be read: %w", runID, err)
	}
	if ans.Status != "aborted" {
		return false, nil
	}
	a.mu.Lock()
	a.aborted[runID] = true
	a.mu.Unlock()
	return true, nil
}

func (a *Adapter) wasAborted(runID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.aborted[runID]
}

// runIDOf is the run id the engine keeps: the session key and the gateway's
// run id, so a run can be read with no memory of its start.
func runIDOf(sessionKey, run string) string { return sessionKey + runIDSep + run }

// splitRunID is runIDOf undone; ok is false for an id this adapter did not
// make.
func splitRunID(id string) (sessionKey, run string, ok bool) {
	sessionKey, run, ok = strings.Cut(id, runIDSep)
	return sessionKey, run, ok && strings.HasPrefix(sessionKey, "agent:") && run != ""
}

var (
	runSessionKey     = regexp.MustCompile(`^run:([^:]+):.+$`)
	projectSessionKey = regexp.MustCompile(`^project:(.+):[^:]+$`)
)

// sessionKeyFor maps the engine's session key to the gateway's: a run
// session to agent:<agent>:pipe-<run>, a project session to
// agent:<agent>:proj-<project>, the project lowercased with every character
// outside [a-z0-9_-] made "-" (two for a character outside the Basic
// Multilingual Plane, one per UTF-16 unit, as the reference adapter did).
// The whole key is lowercased.
func sessionKeyFor(engineKey, agent string) (string, error) {
	if m := runSessionKey.FindStringSubmatch(engineKey); m != nil {
		return strings.ToLower("agent:" + agent + ":pipe-" + m[1]), nil
	}
	if m := projectSessionKey.FindStringSubmatch(engineKey); m != nil {
		var name strings.Builder
		for _, r := range strings.ToLower(m[1]) {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
				name.WriteRune(r)
			case r >= 0x10000:
				name.WriteString("--")
			default:
				name.WriteByte('-')
			}
		}
		return strings.ToLower("agent:" + agent + ":proj-" + name.String()), nil
	}
	return "", fmt.Errorf("openclaw: unrecognised session key %q: expected run:<id>:<agent> or project:<name>:<agent>", engineKey)
}
