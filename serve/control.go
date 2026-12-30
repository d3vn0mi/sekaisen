package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fields"
	"github.com/d3vn0mi/sekaisen/store"
)

// The error kinds of the control API, one per kind of engine refusal, and
// refused for what the server cannot do now: a pipeline whose definition
// was refused, or a store that failed.
const (
	KindInvalid    = "invalid"
	KindUnknownRun = "unknown_run"
	KindRunEnded   = "run_ended"
	KindGate       = "gate"
	KindTurn       = "turn"
	KindRefused    = "refused"
	// KindForbidden is a call the shared socket does not answer.
	KindForbidden = "forbidden"
)

// ControlError is an error the control API answered with.
type ControlError struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

func (e *ControlError) Error() string { return e.Kind + ": " + e.Message }

// controlStatus is the HTTP status of each error kind.
var controlStatus = map[string]int{
	KindInvalid:    http.StatusBadRequest,
	KindUnknownRun: http.StatusNotFound,
	KindRunEnded:   http.StatusConflict,
	KindGate:       http.StatusConflict,
	KindTurn:       http.StatusConflict,
	KindRefused:    http.StatusServiceUnavailable,
	KindForbidden:  http.StatusForbidden,
}

// Pipeline is one pipeline of the folder, as the control API lists it.
type Pipeline struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
	Hash    string `json:"hash,omitempty"`
	// State is "ready" or "refused".
	State    string         `json:"state"`
	Findings []diag.Finding `json:"findings,omitempty"`
}

// RunInfo is a run as the control API shows it.
type RunInfo struct {
	ID       string          `json:"id"`
	Pipeline string          `json:"pipeline"`
	DefHash  string          `json:"def_hash"`
	Status   string          `json:"status"`
	Stage    string          `json:"stage"`
	Priority int             `json:"priority"`
	Inputs   json.RawMessage `json:"inputs,omitempty"`
	Created  time.Time       `json:"created_at"`
	Updated  time.Time       `json:"updated_at"`
	Ended    *time.Time      `json:"ended_at,omitempty"`
}

// StageRun is a stage run as the control API shows it: no token hash and
// no harness keys.
type StageRun struct {
	ID           string     `json:"id"`
	Stage        string     `json:"stage"`
	Attempt      int        `json:"attempt"`
	Visit        int        `json:"visit"`
	State        string     `json:"state"`
	Outcome      string     `json:"outcome,omitempty"`
	Ending       string     `json:"ending,omitempty"`
	WaitReason   string     `json:"wait_reason,omitempty"`
	ProgressNote string     `json:"progress_note,omitempty"`
	Created      time.Time  `json:"created_at"`
	Started      *time.Time `json:"started_at,omitempty"`
	Deadline     *time.Time `json:"deadline_at,omitempty"`
}

// Gate is the gate of a run's live stage.
type Gate struct {
	// Kind is "operator" or "poll".
	Kind       string     `json:"kind"`
	Prompt     *string    `json:"prompt,omitempty"`
	Outcomes   []string   `json:"outcomes,omitempty"`
	WaitingOn  string     `json:"waiting_on,omitempty"`
	RemindAt   *time.Time `json:"remind_at,omitempty"`
	ResolvedBy string     `json:"resolved_by,omitempty"`
}

// Transition is one line of a run's transition log.
type Transition struct {
	ID       int64           `json:"id"`
	StageRun string          `json:"stage_run_id,omitempty"`
	From     string          `json:"from,omitempty"`
	To       string          `json:"to"`
	Event    string          `json:"event"`
	Outcome  string          `json:"outcome,omitempty"`
	Actor    string          `json:"actor"`
	At       time.Time       `json:"at"`
	Detail   json.RawMessage `json:"detail,omitempty"`
}

// RunView is one run: the run, its live stage run, that stage run's gate
// or the question its turn waits on a person with, and the last 20
// transitions, oldest first.
type RunView struct {
	Run         RunInfo      `json:"run"`
	Live        *StageRun    `json:"live,omitempty"`
	Gate        *Gate        `json:"gate,omitempty"`
	Question    *string      `json:"question,omitempty"`
	Transitions []Transition `json:"transitions"`
}

// Health is what serve reports of itself.
type Health struct {
	Store   StoreHealth   `json:"store"`
	Gateway GatewayHealth `json:"gateway"`
	// TickAgeMS is how long ago the engine's last pass ended, in
	// milliseconds; -1 before the first.
	TickAgeMS int64 `json:"tick_age_ms"`
}

// StoreHealth is whether the store answers.
type StoreHealth struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// GatewayHealth is the harness gateway's connection.
type GatewayHealth struct {
	Connected bool `json:"connected"`
	Paired    bool `json:"paired"`
	// PairingRequest is the request id the gateway's operator approves,
	// while the pairing waits for approval.
	PairingRequest string `json:"pairing_request,omitempty"`
	// FirstRead is the first turn read from the gateway since serve
	// started, once there is one.
	FirstRead *LedgerRead `json:"first_read,omitempty"`
}

// The request bodies.
type (
	startBody struct {
		Pipeline string          `json:"pipeline"`
		Inputs   json.RawMessage `json:"inputs,omitempty"`
		Priority *int            `json:"priority,omitempty"`
		Actor    string          `json:"actor"`
	}
	cancelBody struct {
		Actor  string `json:"actor"`
		Reason string `json:"reason,omitempty"`
	}
	gateBody struct {
		Outcome string  `json:"outcome"`
		Actor   string  `json:"actor"`
		Note    *string `json:"note,omitempty"`
	}
	answerBody struct {
		Text     string  `json:"text"`
		Question *string `json:"question"`
		Actor    string  `json:"actor"`
	}
	reloadBody struct {
		Actor string `json:"actor"`
	}
	stageCompleteBody struct {
		Token     string          `json:"token"`
		Agent     string          `json:"agent"`
		Outcome   string          `json:"outcome"`
		Fields    json.RawMessage `json:"fields,omitempty"`
		Artifacts []string        `json:"artifacts,omitempty"`
	}
	stageProgressBody struct {
		Token string `json:"token"`
		Agent string `json:"agent"`
		Note  string `json:"note"`
	}
	// StageReply is the engine's answer to a completion or a progress note.
	stageReply struct {
		OK      bool   `json:"ok"`
		Next    string `json:"next,omitempty"`
		Applied string `json:"applied,omitempty"`
		Error   string `json:"error,omitempty"`
		Retry   bool   `json:"retry,omitempty"`
	}
	startReply struct {
		RunID string `json:"run_id"`
	}
	pipelinesReply struct {
		Pipelines []Pipeline `json:"pipelines"`
	}
	runsReply struct {
		Runs []RunInfo `json:"runs"`
	}
	errorReply struct {
		Error ControlError `json:"error"`
	}
)

const (
	// maxBodyBytes is the most a request body may hold.
	maxBodyBytes = 1 << 20
	// maxStageBodyBytes is the most a completion's body holds: fields up
	// to the engine's own bound, and room for the rest, so a completion the
	// engine would take is never refused for its size.
	maxStageBodyBytes = fields.MaxFieldsTextBytes + maxBodyBytes
	// defaultRunsLimit is how many runs GET /v1/runs lists without a limit;
	// maxRunsLimit is the most it lists.
	defaultRunsLimit = 50
	maxRunsLimit     = 200
	// liveDialTimeout is how long ListenControl waits for an answer on a
	// socket file it finds.
	liveDialTimeout = time.Second
)

// ListenControl opens the control socket at path. A missing folder is made
// 0700; the folder, made or found, must be a folder, not a link, owned by
// this user and closed to group and others. A socket file left by a
// process that is gone is removed; one another process answers on is
// refused, as is anything at path that is not a socket. The socket is
// mode 0600, and is removed when the listener closes. The listener holds
// an exclusive lock on <path>.lock until it closes: a second ListenControl
// on the same path is refused while it is held.
func ListenControl(path string) (net.Listener, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("serve: the control socket %s must be an absolute path", path)
	}
	dir := filepath.Dir(path)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("serve: the control socket's folder: %w", err)
		}
	}
	if msg := checkSocketDir(dir, os.Geteuid()); msg != "" {
		return nil, fmt.Errorf("serve: control socket %s: %s", path, msg)
	}
	lock, err := lockSocket(path, "control socket")
	if err != nil {
		return nil, err
	}
	l, err := bindSocket(path)
	if err != nil {
		_ = lock.Close() // the bind's error is the one to report
		return nil, err
	}
	return &controlListener{Listener: l, lock: lock}, nil
}

// bindSocket removes a stale socket at path and listens on it, mode 0600.
func bindSocket(path string) (net.Listener, error) {
	if err := clearStaleSocket(path, "control socket"); err != nil {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("serve: open the control socket: %w", err)
	}
	// Between the bind and the chmod the socket has the umask's mode; the
	// folder, 0700 and this user's, keeps everyone else out meanwhile.
	if err := os.Chmod(path, 0o600); err != nil {
		_ = l.Close() // the chmod's error is the one to report
		return nil, fmt.Errorf("serve: the control socket's mode: %w", err)
	}
	return l, nil
}

// lockSocket takes the exclusive lock of <path>.lock, made 0600 when
// missing. Held while the socket is checked, removed and bound, it keeps
// two processes starting at once from each taking the socket from the
// other; the kernel drops it when its holder dies, so a crash leaves
// nothing to clear.
func lockSocket(path, what string) (*os.File, error) {
	name := path + ".lock"
	//nolint:gosec // the lock file beside the operator's socket, in a folder checked above
	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("serve: the %s's lock: %w", what, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close() // the lock's error is the one to report
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("serve: another process holds the %s's lock %s; is serve already running?", what, name)
		}
		return nil, fmt.Errorf("serve: lock the %s: %w", what, err)
	}
	return f, nil
}

// controlListener is the control socket's listener, holding its lock
// until it closes.
type controlListener struct {
	net.Listener
	lock *os.File
}

// Close closes the listener, which removes the socket, then releases the
// lock.
func (l *controlListener) Close() error {
	err := l.Listener.Close()
	if lerr := l.lock.Close(); err == nil {
		err = lerr
	}
	return err
}

// clearStaleSocket removes a socket file at path that nothing answers on,
// and refuses one that answers, a link, or any other file.
func clearStaleSocket(path, what string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("serve: the %s: %w", what, err)
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("serve: the %s %s is a link; remove it or name another path", what, path)
	case info.Mode()&os.ModeSocket == 0:
		return fmt.Errorf("serve: %s exists and is not a socket; remove it or name another path", path)
	}
	conn, err := net.DialTimeout("unix", path, liveDialTimeout)
	if err == nil {
		_ = conn.Close() // only the answer mattered
		return fmt.Errorf("serve: another process answers on the %s %s; is serve already running?", what, path)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("serve: the %s %s cannot be checked: %w", what, path, err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("serve: remove the stale %s: %w", what, err)
	}
	return nil
}

// control serves the control API.
type control struct {
	e       *engine.Engine
	f       *Folder
	health  func() Health
	onError func(op string, err error)
	// reloadFor reloads the folder for the actor and returns the states.
	reloadFor func(actor string) []PipelineState
	// allowed is what a shared socket answers, by call name; nil on the
	// control socket, which answers every call.
	allowed map[string]bool
	// log gets a line for each call on a shared socket that changes
	// something; nil on the control socket.
	log *slog.Logger
}

// NewControlHandler is the control API over e and f; health reports
// GET /v1/health. Every call that changes something needs an actor, which
// the engine records in the run's transition log.
//
// An error the engine did not refuse, such as the store's, is answered
// refused with a fixed message: its text can name the database, its user
// and its tables, and a client may pass it on to an agent. onError gets
// the call's name and that error, for serve's log; nil drops it.
func NewControlHandler(e *engine.Engine, f *Folder, health func() Health, onError func(op string, err error)) http.Handler {
	return newControlHandler(e, f, health, onError, nil)
}

// newControlHandler is NewControlHandler with the reload the reload call
// makes: serve's logs it with its actor. nil reloads f.
func newControlHandler(e *engine.Engine, f *Folder, health func() Health, onError func(op string, err error),
	reload func(actor string) []PipelineState,
) http.Handler {
	return newControl(e, f, health, onError, reload).mux()
}

// NewSharedHandler is the control API as a shared socket serves it: only
// the calls listed (CallRead and the others) are answered, any other is
// refused forbidden before the engine sees it, a completion or a progress
// note must name its agent, and log gets a line for each call that
// changes something.
func NewSharedHandler(e *engine.Engine, f *Folder, health func() Health, onError func(op string, err error),
	calls []string, log *slog.Logger,
) http.Handler {
	return newSharedHandler(e, f, health, onError, nil, calls, log)
}

func newSharedHandler(e *engine.Engine, f *Folder, health func() Health, onError func(op string, err error),
	reload func(actor string) []PipelineState, calls []string, log *slog.Logger,
) http.Handler {
	c := newControl(e, f, health, onError, reload)
	c.allowed = map[string]bool{}
	for _, call := range calls {
		c.allowed[call] = true
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c.log = log
	return c.mux()
}

func newControl(e *engine.Engine, f *Folder, health func() Health, onError func(op string, err error),
	reload func(actor string) []PipelineState,
) *control {
	if onError == nil {
		onError = func(string, error) {}
	}
	if reload == nil {
		reload = func(string) []PipelineState { return f.Reload() }
	}
	return &control{e: e, f: f, health: health, onError: onError, reloadFor: reload}
}

// mux routes each call, behind the shared socket's list when there is one.
func (c *control) mux() http.Handler {
	mux := http.NewServeMux()
	route := func(pattern, call string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if c.allowed != nil && !c.allowed[call] {
				fail(w, &ControlError{KindForbidden, fmt.Sprintf("this socket does not answer %s (%s %s)", call, r.Method, r.URL.Path)})
				return
			}
			h(w, r)
		})
	}
	route("GET /v1/pipelines", CallRead, c.pipelines)
	route("POST /v1/runs", CallStart, c.start)
	route("GET /v1/runs", CallRead, c.runs)
	route("GET /v1/runs/{id}", CallRead, c.run)
	route("POST /v1/runs/{id}/cancel", CallCancel, c.cancel)
	route("POST /v1/runs/{id}/gate", CallGate, c.gate)
	route("POST /v1/runs/{id}/answer", CallAnswer, c.answer)
	route("POST /v1/reload", CallReload, c.reload)
	route("GET /v1/health", CallRead, c.healthz)
	route("POST /v1/stages/complete", CallComplete, c.stageComplete)
	route("POST /v1/stages/progress", CallProgress, c.stageProgress)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fail(w, &ControlError{KindInvalid, fmt.Sprintf("no call %s %s", r.Method, r.URL.Path)})
	})
	return mux
}

// logCall logs a call on a shared socket that changes something. The
// attributes never hold a token or an inputs object.
func (c *control) logCall(call string, attrs ...any) {
	if c.log != nil {
		c.log.Info("shared socket call", append([]any{"call", call}, attrs...)...)
	}
}

// logStage logs a completion or a progress note on a shared socket once
// the engine has answered: the run and the stage it applied to, or why it
// was refused. The run and stage are read by the token after the call; a
// read that fails leaves them out, since the call itself is done.
func (c *control) logStage(ctx context.Context, call, agent, tok string, res engine.Result, attrs ...any) {
	if c.log == nil {
		return
	}
	attrs = append([]any{"agent", agent}, attrs...)
	if !res.OK {
		c.logCall(call, append(attrs, "refused", res.Error)...)
		return
	}
	if runID, stage, ok, err := c.e.StageOfToken(ctx, tok); err == nil && ok {
		attrs = append(attrs, "run", runID, "stage", stage)
	}
	c.logCall(call, append(attrs, "applied", res.Applied)...)
}

// needAgent refuses, on a shared socket, a completion or a progress note
// that does not name its agent. The name is the caller's word: it keeps a
// mistake from finishing another agent's stage, not a caller who lies.
func (c *control) needAgent(w http.ResponseWriter, agent, call string) bool {
	if c.allowed != nil && strings.TrimSpace(agent) == "" {
		fail(w, &ControlError{KindInvalid, call + " needs the calling agent on this socket"})
		return false
	}
	return true
}

// stageComplete records a stage's outcome, as the completion tools do.
func (c *control) stageComplete(w http.ResponseWriter, r *http.Request) {
	var b stageCompleteBody
	if !decodeUpTo(w, r, &b, maxStageBodyBytes) || !c.needAgent(w, b.Agent, "complete") {
		return
	}
	res, err := c.e.Complete(r.Context(), engine.CompleteParams{
		Token: b.Token, Outcome: b.Outcome, CallerAgent: b.Agent, Fields: b.Fields, Artifacts: b.Artifacts,
	})
	if err != nil {
		c.fail(w, "complete", err)
		return
	}
	c.logStage(r.Context(), CallComplete, b.Agent, b.Token, res, "outcome", b.Outcome)
	reply(w, http.StatusOK, stageReplyOf(res))
}

// stageProgress records a progress note, as the completion tools do.
func (c *control) stageProgress(w http.ResponseWriter, r *http.Request) {
	var b stageProgressBody
	if !decode(w, r, &b) || !c.needAgent(w, b.Agent, "progress") {
		return
	}
	res, err := c.e.Progress(r.Context(), engine.ProgressParams{Token: b.Token, Note: b.Note, CallerAgent: b.Agent})
	if err != nil {
		c.fail(w, "progress", err)
		return
	}
	c.logStage(r.Context(), CallProgress, b.Agent, b.Token, res)
	reply(w, http.StatusOK, stageReplyOf(res))
}

func stageReplyOf(r engine.Result) stageReply {
	return stageReply{OK: r.OK, Next: r.Next, Applied: r.Applied, Error: r.Error, Retry: r.Retry}
}

func (c *control) pipelines(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, pipelinesReply{pipelinesOf(c.f.States())})
}

func pipelinesOf(states []PipelineState) []Pipeline {
	out := make([]Pipeline, len(states))
	for i, s := range states {
		p := Pipeline{ID: s.ID, Version: s.Version, Hash: s.Hash, State: "refused", Findings: s.Findings}
		if s.Ready {
			p.State = "ready"
		}
		out[i] = p
	}
	return out
}

func (c *control) start(w http.ResponseWriter, r *http.Request) {
	var b startBody
	if !decode(w, r, &b) || !needActor(w, b.Actor, "start") {
		return
	}
	c.logCall(CallStart, "pipeline", b.Pipeline, "actor", b.Actor)
	if b.Pipeline == "" {
		fail(w, &ControlError{KindInvalid, "start needs a pipeline"})
		return
	}
	if err := readyPipeline(c.f, b.Pipeline); err != nil {
		fail(w, err)
		return
	}
	var inputs any
	if len(b.Inputs) > 0 && !bytes.Equal(b.Inputs, []byte("null")) {
		v, err := format.DecodeJSON(b.Inputs)
		if err != nil {
			fail(w, &ControlError{KindInvalid, "invalid inputs: " + err.Error()})
			return
		}
		inputs = v
	}
	id, err := startRun(r.Context(), c.e, c.f, b.Pipeline, inputs, b.Priority, b.Actor)
	if err != nil {
		c.fail(w, "start", err)
		return
	}
	reply(w, http.StatusOK, startReply{id})
}

// startRun starts a run of pipeline, as the control socket's start and the
// schedules do: a pipeline not in f, or refused, is a *ControlError; then
// the engine's StartRun with inputs, priority and actor, whose error is
// returned as it is. The engine is woken so the first stage goes out now,
// not at the next interval.
func startRun(ctx context.Context, e *engine.Engine, f *Folder, pipeline string, inputs any, priority *int, actor string) (string, error) {
	if err := readyPipeline(f, pipeline); err != nil {
		return "", err
	}
	id, err := e.StartRun(ctx, pipeline, inputs, engine.StartOptions{Priority: priority, Actor: actor})
	if err != nil {
		return "", err
	}
	e.Wake()
	return id, nil
}

// readyPipeline is why pipeline cannot start, nil when it can: not in f,
// or refused.
func readyPipeline(f *Folder, pipeline string) *ControlError {
	st, ok := f.State(pipeline)
	if !ok {
		return &ControlError{KindInvalid, fmt.Sprintf("no pipeline %s in the pipelines folder", pipeline)}
	}
	if !st.Ready {
		return &ControlError{KindRefused, fmt.Sprintf("pipeline %s is refused: %s", pipeline, errorsOf(st.Findings))}
	}
	return nil
}

// errorsOf joins the messages of the error findings.
func errorsOf(fs []diag.Finding) string {
	var msgs []string
	for _, f := range fs {
		if f.Severity == diag.Error {
			msgs = append(msgs, f.Message)
		}
	}
	if len(msgs) == 0 {
		return "no version passed its checks"
	}
	return strings.Join(msgs, "; ")
}

func (c *control) runs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.RunFilter{PipelineID: q.Get("pipeline"), Recent: true, Limit: defaultRunsLimit}
	for _, v := range q["status"] {
		for s := range strings.SplitSeq(v, ",") {
			if s != "" {
				f.Status = append(f.Status, store.RunStatus(s))
			}
		}
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxRunsLimit {
			fail(w, &ControlError{KindInvalid, fmt.Sprintf("limit must be a whole number from 1 to %d", maxRunsLimit)})
			return
		}
		f.Limit = n
	}
	runs, err := c.e.Runs(r.Context(), f)
	if err != nil {
		c.fail(w, "runs", err)
		return
	}
	out := make([]RunInfo, len(runs))
	for i, run := range runs {
		out[i] = runOf(run)
	}
	reply(w, http.StatusOK, runsReply{out})
}

func (c *control) run(w http.ResponseWriter, r *http.Request) {
	v, err := c.e.Status(r.Context(), r.PathValue("id"))
	if err != nil {
		c.fail(w, "run", err)
		return
	}
	reply(w, http.StatusOK, viewOf(v))
}

func (c *control) cancel(w http.ResponseWriter, r *http.Request) {
	var b cancelBody
	if !decode(w, r, &b) || !needActor(w, b.Actor, "cancel") {
		return
	}
	c.logCall(CallCancel, "run", r.PathValue("id"), "actor", b.Actor)
	if err := c.e.CancelWith(r.Context(), r.PathValue("id"), b.Actor, engine.CancelOptions{Reason: b.Reason}); err != nil {
		c.fail(w, "cancel", err)
		return
	}
	reply(w, http.StatusOK, struct{}{})
}

// gate answers the run's open operator gate.
func (c *control) gate(w http.ResponseWriter, r *http.Request) {
	var b gateBody
	if !decode(w, r, &b) || !needActor(w, b.Actor, "gate") {
		return
	}
	c.logCall(CallGate, "run", r.PathValue("id"), "actor", b.Actor, "outcome", b.Outcome)
	id := r.PathValue("id")
	v, err := c.e.Status(r.Context(), id)
	if err != nil {
		c.fail(w, "gate", err)
		return
	}
	switch s := v.Run.Status; {
	case s != store.RunWorking && s != store.RunInputRequired:
		fail(w, &ControlError{KindRunEnded, fmt.Sprintf("run %s already ended (%s)", id, s)})
		return
	case v.Live == nil || v.Gate == nil || v.Gate.Kind != "operator" || v.Gate.ResolvedBy != "":
		fail(w, &ControlError{KindGate, fmt.Sprintf("run %s has no open operator gate", id)})
		return
	}
	err = c.e.ResolveGate(r.Context(), engine.GateAnswer{StageRunID: v.Live.ID, Outcome: b.Outcome, By: b.Actor, Note: b.Note})
	if err != nil {
		c.fail(w, "gate", err)
		return
	}
	c.e.Wake() // the stage the answer enters goes out now, not at the next interval
	reply(w, http.StatusOK, struct{}{})
}

// answer gives the run's turn waiting on a person its answer.
func (c *control) answer(w http.ResponseWriter, r *http.Request) {
	var b answerBody
	if !decode(w, r, &b) || !needActor(w, b.Actor, "answer") {
		return
	}
	c.logCall(CallAnswer, "run", r.PathValue("id"), "actor", b.Actor)
	if b.Question == nil {
		fail(w, &ControlError{KindInvalid, "answer needs the question it answers, as the run's view shows it"})
		return
	}
	id := r.PathValue("id")
	v, err := c.e.Status(r.Context(), id)
	if err != nil {
		c.fail(w, "answer", err)
		return
	}
	switch s := v.Run.Status; {
	case s != store.RunWorking && s != store.RunInputRequired:
		fail(w, &ControlError{KindRunEnded, fmt.Sprintf("run %s already ended (%s)", id, s)})
		return
	case v.Live == nil || v.Gate != nil || v.Live.State != store.StateInputRequired:
		fail(w, &ControlError{KindTurn, fmt.Sprintf("run %s has no turn waiting on an answer", id)})
		return
	}
	if err := c.e.AnswerTurn(r.Context(), engine.TurnAnswer{StageRunID: v.Live.ID, Text: b.Text, By: b.Actor, Question: b.Question}); err != nil {
		c.fail(w, "answer", err)
		return
	}
	reply(w, http.StatusOK, struct{}{})
}

func (c *control) reload(w http.ResponseWriter, r *http.Request) {
	var b reloadBody
	if !decode(w, r, &b) || !needActor(w, b.Actor, "reload") {
		return
	}
	c.logCall(CallReload, "actor", b.Actor)
	reply(w, http.StatusOK, pipelinesReply{pipelinesOf(c.reloadFor(b.Actor))})
}

func (c *control) healthz(w http.ResponseWriter, _ *http.Request) {
	if c.health == nil {
		fail(w, &ControlError{KindRefused, "health is not reported"})
		return
	}
	reply(w, http.StatusOK, c.health())
}

// decode reads the JSON body into v; it answers the error itself and
// returns false when the body is not one JSON object of v's fields.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeUpTo(w, r, v, maxBodyBytes)
}

// decodeUpTo is decode with a body of at most limit bytes.
func decodeUpTo(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		if rest := dec.Decode(&struct{}{}); !errors.Is(rest, io.EOF) {
			err = errors.New("text after the object")
		}
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = errors.New("the body is empty")
		}
		fail(w, &ControlError{KindInvalid, "invalid request body: " + err.Error()})
		return false
	}
	return true
}

func needActor(w http.ResponseWriter, actor, call string) bool {
	if strings.TrimSpace(actor) == "" {
		fail(w, &ControlError{KindInvalid, call + " needs an actor: who asks"})
		return false
	}
	return true
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // inputs and details as the store holds them
	_ = enc.Encode(v)        // the client may be gone; nothing to tell it
}

// unavailable is the message of an error the engine did not refuse.
const unavailable = "the store is unavailable"

// fail answers err from the call op: a refusal of the engine's with its
// own message, any other error with a fixed one, its text going to
// onError only.
func (c *control) fail(w http.ResponseWriter, op string, err error) {
	var ce *ControlError
	if !errors.As(err, &ce) {
		kind := kindOf(err)
		msg := err.Error()
		if kind == KindRefused {
			c.onError(op, err)
			msg = unavailable
		}
		ce = &ControlError{Kind: kind, Message: msg}
	}
	fail(w, ce)
}

// fail answers ce as {error: {kind, message}} with its kind's status. A
// kind without a status is a fault of this server: refused with 500 and a
// fixed message.
func fail(w http.ResponseWriter, ce *ControlError) {
	status, ok := controlStatus[ce.Kind]
	if !ok {
		status, ce = http.StatusInternalServerError, &ControlError{Kind: KindRefused, Message: "the server could not answer; see serve's log"}
	}
	reply(w, status, errorReply{*ce})
}

// kindOf is the kind of an engine error; any error the engine did not
// refuse, such as the store's, is refused.
func kindOf(err error) string {
	switch {
	case errors.Is(err, engine.ErrInvalid):
		return KindInvalid
	case errors.Is(err, engine.ErrUnknownRun):
		return KindUnknownRun
	case errors.Is(err, engine.ErrRunEnded):
		return KindRunEnded
	case errors.Is(err, engine.ErrGate):
		return KindGate
	case errors.Is(err, engine.ErrTurn):
		return KindTurn
	}
	return KindRefused
}

func when(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func runOf(r store.Run) RunInfo {
	return RunInfo{
		ID: r.ID, Pipeline: r.PipelineID, DefHash: r.DefHash, Status: string(r.Status), Stage: r.CurrentStage,
		Priority: r.Priority, Inputs: r.Inputs, Created: r.CreatedAt, Updated: r.UpdatedAt, Ended: when(r.EndedAt),
	}
}

func viewOf(v engine.StatusView) RunView {
	out := RunView{Run: runOf(v.Run), Question: v.Question, Transitions: make([]Transition, len(v.Transitions))}
	if sr := v.Live; sr != nil {
		out.Live = &StageRun{
			ID: sr.ID, Stage: sr.Stage, Attempt: sr.Attempt, Visit: sr.Visit, State: string(sr.State),
			Outcome: sr.Outcome, Ending: string(sr.Ending), WaitReason: sr.WaitReason, ProgressNote: sr.ProgressNote,
			Created: sr.CreatedAt, Started: when(sr.StartedAt), Deadline: when(sr.DeadlineAt),
		}
	}
	if g := v.Gate; g != nil {
		out.Gate = &Gate{
			Kind: g.Kind, Prompt: g.Prompt, Outcomes: g.Outcomes, WaitingOn: g.WaitingOn,
			RemindAt: when(g.RemindAt), ResolvedBy: g.ResolvedBy,
		}
	}
	for i, t := range v.Transitions {
		out.Transitions[i] = Transition{
			ID: t.ID, StageRun: t.StageRunID, From: t.From, To: t.To, Event: t.Event, Outcome: t.Outcome,
			Actor: t.Actor, At: t.At, Detail: t.Detail,
		}
	}
	return out
}
