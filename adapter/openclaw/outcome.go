package openclaw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/adapter"
)

// The gateway's task ledger is read a page at a time: it has no filter by
// run id, and a project session gathers rows across runs.
const (
	// ledgerPage is the most rows the gateway returns in one page.
	ledgerPage = 500
	// maxLedgerPages bounds one read of a session's ledger.
	maxLedgerPages = 40
)

// cutMark ends a ledger text the gateway cut: it keeps 120 characters of
// an error or a summary, the last of them this mark.
const cutMark = "…"

// The gateway's own error texts for a turn it cut by restarting, and for
// a task it found no longer backed by anything and marked lost, which its
// public ledger reports as failed. Each is the gateway's text exactly,
// after its own sanitising, which leaves them unchanged.
var (
	// restartAbort is the error of a run aborted by a gateway restart.
	restartAbort = "agent run aborted for restart"
	// runtimeReset is the drain error of an in-process restart.
	runtimeReset = "gateway runtime reset"
	// draining matches the gateway's draining error, "Gateway is draining;
	// new tasks are not accepted" or "gateway is draining for restart": a
	// turn whose model call fails over while the gateway drains ends with
	// it rather than the abort.
	draining = regexp.MustCompile(`(?i)^gateway is draining\b`)
	// lostTask are the errors of a task the gateway marked lost.
	lostTask = []string{"backing session missing", "owning process exited", "Native subagent stopped reporting progress"}
)

// cutByGateway reports whether a ledger error says the gateway itself cut
// the turn: by its restart, its drain, or by marking the task lost. Only
// the gateway's error field counts; a summary can carry the agent's words,
// which must not be able to buy a retry.
func cutByGateway(errText string) bool {
	if errText == restartAbort || errText == runtimeReset || draining.MatchString(errText) {
		return true
	}
	for _, t := range lostTask {
		if errText == t {
			return true
		}
	}
	return false
}

// taskRow is what the adapter reads of a ledger row.
type taskRow struct {
	ID              string          `json:"id"`
	Status          string          `json:"status"`
	SessionKey      string          `json:"sessionKey"`
	ChildSessionKey string          `json:"childSessionKey"`
	RunID           string          `json:"runId"`
	CreatedAt       json.RawMessage `json:"createdAt"`
	Error           string          `json:"error"`
}

// createdAt is when the row was created, in milliseconds, or -1 when the
// gateway sent no number.
func (r *taskRow) createdAt() int64 {
	n, err := strconv.ParseInt(string(r.CreatedAt), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

type tasksListParams struct {
	SessionKey string `json:"sessionKey"`
	Limit      int    `json:"limit"`
	Cursor     string `json:"cursor,omitempty"`
}

type tasksListResult struct {
	Tasks      []taskRow `json:"tasks"`
	NextCursor string    `json:"nextCursor"`
}

// findTask returns the newest row of run in the session's ledger, or nil
// when no row carries it. Every page is read: the ledger is ordered by
// update, not by run. A cursor the gateway calls expired (its ledger
// changed under the read) restarts the read once. A read of more than one
// page that finds no row reads the first page once more: a row updated
// during the walk sorts to the front, whatever the gateway does with its
// cursors. Any other failure is an error, never a missing row.
func (a *Adapter) findTask(ctx context.Context, sessionKey, run string) (*taskRow, error) {
	var best *taskRow
	cursor, restarted, reread := "", false, false
	for page := 0; ; page++ {
		if page == maxLedgerPages {
			return nil, fmt.Errorf("openclaw: the task ledger of %s is over %d pages", sessionKey, maxLedgerPages)
		}
		raw, err := a.c.call(ctx, "tasks.list", tasksListParams{SessionKey: sessionKey, Limit: ledgerPage, Cursor: cursor}, callOptions{})
		var ge *GatewayError
		if err != nil && cursor != "" && !restarted && errors.As(err, &ge) && ge.Code == "INVALID_REQUEST" && strings.Contains(ge.Message, "cursor") {
			best, cursor, restarted, page = nil, "", true, -1
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("openclaw: reading the task ledger of %s: %w", sessionKey, err)
		}
		var res tasksListResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("openclaw: reading the task ledger of %s: the gateway's answer cannot be read: %w", sessionKey, err)
		}
		for i := range res.Tasks {
			row := &res.Tasks[i]
			if row.RunID == run && (best == nil || row.createdAt() > best.createdAt()) {
				best = row
			}
		}
		if res.NextCursor == "" {
			if best == nil && page > 0 && !reread {
				cursor, reread, page = "", true, -1
				continue
			}
			return best, nil
		}
		cursor = res.NextCursor
	}
}

// ReadRunOutcome reads the run's newest row in its session's task ledger.
//
//   - No row: unknown. The gateway answers a wait on a run it does not
//     know as a timeout, so its run memory never decides a state.
//   - queued or running: running.
//   - completed: ok; failed: error; timed_out: timeout; cancelled: killed.
//     A run this adapter aborted is killed, whatever its row says.
//   - A turn the gateway cut (its error is the gateway's restart, drain or
//     lost-task text) ends lost, unless this adapter aborted it.
//
// The error of an ended turn is the gateway's own error text, read again
// through the task when the gateway cut it, and never the agent's summary
// (see errorText). Each read that reaches the ledger is reported to
// Options.OnLedgerRead. The runtime is the session's provider and model, the fallback's while one
// is active, when the gateway names both.
func (a *Adapter) ReadRunOutcome(ctx context.Context, runID string) (adapter.RunOutcome, error) {
	key, run, ok := splitRunID(runID)
	if !ok {
		return adapter.RunOutcome{State: adapter.StateUnknown}, nil
	}
	row, err := a.findTask(ctx, key, run)
	if err != nil {
		return adapter.RunOutcome{}, err
	}
	a.reads.report(run, row != nil)
	if row == nil {
		return adapter.RunOutcome{State: adapter.StateUnknown}, nil
	}
	var ending adapter.Ending
	switch row.Status {
	case "queued", "running":
		return adapter.RunOutcome{State: adapter.StateRunning}, nil
	case "completed":
		ending = adapter.EndingOK
	case "failed":
		ending = adapter.EndingError
	case "timed_out":
		ending = adapter.EndingTimeout
	case "cancelled":
		ending = adapter.EndingKilled
	default:
		return adapter.RunOutcome{}, fmt.Errorf("openclaw: turn %s: the ledger status %q is not one this adapter reads", runID, row.Status)
	}
	aborted := a.wasAborted(runID)
	if aborted {
		ending = adapter.EndingKilled
	}
	out := adapter.RunOutcome{State: adapter.StateEnded, Ending: ending}
	if ending != adapter.EndingOK {
		if !aborted && cutByGateway(row.Error) {
			return adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingLost, Error: row.Error}, nil
		}
		if out.Error, err = a.errorText(ctx, row); err != nil {
			return adapter.RunOutcome{}, err
		}
	}
	session := row.ChildSessionKey
	if session == "" {
		session = key
	}
	if out.Runtime, err = a.runtimeOf(ctx, session); err != nil {
		return adapter.RunOutcome{}, err
	}
	return out, nil
}

// errorText is an ended turn's error: the gateway's own error text, never
// a summary. A summary carries the agent's output, and an agent (or a
// document it read) writing a usage-limit line there must not be able to
// pause every pipeline on a provider. When the gateway cut the error to
// 120 characters, the task is read again for a longer one; the gateway's
// task view cuts it too, so the cut text usually stands, and a refusal
// line at its start still reads. A task the gateway no longer has keeps
// the cut text.
func (a *Adapter) errorText(ctx context.Context, row *taskRow) (string, error) {
	if !strings.HasSuffix(row.Error, cutMark) {
		return row.Error, nil
	}
	raw, err := a.c.call(ctx, "tasks.get", map[string]string{"taskId": row.ID}, callOptions{})
	var ge *GatewayError
	switch {
	case errors.As(err, &ge):
		return row.Error, nil
	case err != nil:
		return "", fmt.Errorf("openclaw: reading task %s: %w", row.ID, err)
	}
	var res struct {
		Task taskRow `json:"task"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("openclaw: reading task %s: the gateway's answer cannot be read: %w", row.ID, err)
	}
	if len(res.Task.Error) > len(row.Error) {
		return res.Task.Error, nil
	}
	return row.Error, nil
}

// sessionRow is what the adapter reads of sessions.describe's session.
type sessionRow struct {
	ModelProvider       string `json:"modelProvider"`
	Model               string `json:"model"`
	ActiveModelProvider string `json:"activeModelProvider"`
	ActiveModel         string `json:"activeModel"`
}

// runtimeOf is the provider and model of the session: the active fallback
// when the gateway names one, else the selected model; nil when the
// gateway names no provider and model, or does not have the session.
func (a *Adapter) runtimeOf(ctx context.Context, sessionKey string) (*adapter.Runtime, error) {
	raw, err := a.c.call(ctx, "sessions.describe", map[string]string{"key": sessionKey}, callOptions{})
	var ge *GatewayError
	if errors.As(err, &ge) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("openclaw: describing session %s: %w", sessionKey, err)
	}
	var res struct {
		Session *sessionRow `json:"session"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("openclaw: describing session %s: the gateway's answer cannot be read: %w", sessionKey, err)
	}
	s := res.Session
	if s == nil {
		return nil, nil
	}
	provider, model := s.ModelProvider, s.Model
	if s.ActiveModelProvider != "" {
		provider = s.ActiveModelProvider
		if s.ActiveModel != "" {
			model = s.ActiveModel
		}
	}
	if provider == "" || model == "" {
		return nil, nil
	}
	return &adapter.Runtime{Provider: provider, Model: model}, nil
}
