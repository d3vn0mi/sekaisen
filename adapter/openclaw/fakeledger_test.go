package openclaw

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/d3vn0mi/sekaisen/format"
)

// fakeLedger is the gateway's task ledger and its memory of turn keys,
// served by a fakeGateway: agent, tasks.list (paged, by session key),
// tasks.get, sessions.describe and sessions.abort, each projected as the
// gateway projects them (statuses as its public ledger names them, error
// and summary texts sanitised and cut to 120 characters).
//
// Its exported methods are what the end-to-end test drives.
type fakeLedger struct {
	g *fakeGateway

	mu    sync.Mutex
	tasks []*fakeTask
	seq   int
	// remembered are the turn keys the gateway's memory still holds; a
	// restart forgets them.
	remembered map[string]bool
	// pageSize is the most rows in one page, when below the client's
	// limit.
	pageSize int
	// rev is the ledger's revision: every change to a row bumps it. A
	// cursor carries the revision it was issued at, and the gateway
	// answers a cursor of an older revision as expired.
	rev int
	// looseCursors makes the cursors plain offsets that never expire, for
	// a test of a gateway that does not bind them to the revision.
	looseCursors bool
	// afterPage, when set, runs after each tasks.list page is cut and
	// before it is answered, with whether the request carried a cursor;
	// the ledger may change in it.
	afterPage func(l *fakeLedger, cursored bool)
	// expireCursors answers that many requests carrying a cursor as an
	// expired cursor.
	expireCursors int
	// refuseLists refuses that many tasks.list requests.
	refuseLists int
	sessions    map[string]map[string]any
	// onAgent decides a request for a key the gateway does not remember;
	// nil accepts it.
	onAgent  func(r *AgentReq)
	requests []AgentReq
	aborts   []map[string]string
	gets     []string
}

// fakeTask is one ledger row.
type fakeTask struct {
	ID, RunID, SessionKey, AgentID string
	// Status is the internal status: queued, running, succeeded, failed,
	// timed_out, cancelled or lost.
	Status, Error, Summary string
	CreatedAt              int64
	updated                int
}

func newFakeLedger(t *testing.T) *fakeLedger {
	t.Helper()
	g := newFakeGateway(t)
	g.set(func(g *fakeGateway) { g.autoApprove = true })
	l := &fakeLedger{g: g, remembered: map[string]bool{}, pageSize: ledgerPage, sessions: map[string]map[string]any{}}
	g.handle("agent", l.agent)
	g.handle("sessions.list", l.listSessions)
	g.handle("tasks.list", l.list)
	g.handle("tasks.get", l.get)
	g.handle("sessions.describe", l.describe)
	g.handle("sessions.abort", l.abort)
	return l
}

func (l *fakeLedger) set(f func(l *fakeLedger)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f(l)
}

// AgentReq is one agent request the gateway received.
type AgentReq struct {
	Key, Agent, SessionKey, Message string
	// Timeout is the timeout sent, or -1 for none.
	Timeout int64
	// Deliver is the deliver flag as sent, or nil.
	Deliver any

	l  *fakeLedger
	fc *fakeConn
	id string
}

// Record writes the turn's ledger row, running, and remembers its key,
// without answering.
func (r *AgentReq) Record() {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	r.l.remembered[r.Key] = true
	r.l.addLocked(r.Key, r.SessionKey, r.Agent, "running")
}

// Accept records the turn and answers its acceptance.
func (r *AgentReq) Accept() {
	r.Record()
	r.Answer()
}

// AcceptWithoutRow remembers the key and answers, writing no row: a turn
// the gateway accepted and never wrote to its ledger.
func (r *AgentReq) AcceptWithoutRow() {
	r.l.mu.Lock()
	r.l.remembered[r.Key] = true
	r.l.mu.Unlock()
	r.Answer()
}

// Answer answers the acceptance.
func (r *AgentReq) Answer() {
	r.fc.respond(r.id, map[string]any{"runId": r.Key, "status": "accepted"})
}

// Refuse answers an error.
func (r *AgentReq) Refuse(code, message string) { r.fc.fail(r.id, code, message, nil) }

// Drop closes the request's connection without an answer.
func (r *AgentReq) Drop() { _ = r.fc.ws.CloseNow() } // the test wants the socket gone

func (l *fakeLedger) addLocked(run, session, agent, status string) *fakeTask {
	l.seq++
	l.rev++
	t := &fakeTask{
		ID: "task-" + strconv.Itoa(l.seq), RunID: run, SessionKey: session, AgentID: agent,
		Status: status, CreatedAt: int64(1_000 + l.seq), updated: l.seq,
	}
	l.tasks = append(l.tasks, t)
	return t
}

// Add writes a row directly.
func (l *fakeLedger) Add(run, session, agent, status string) *fakeTask {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.addLocked(run, session, agent, status)
}

// Finish ends the newest row of run with status, error and summary.
func (l *fakeLedger) Finish(run, status, errText, summary string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, t := range slices.Backward(l.tasks) {
		if t.RunID == run {
			l.seq++
			l.rev++
			t.Status, t.Error, t.Summary, t.updated = status, errText, summary, l.seq
			return
		}
	}
	l.g.t.Errorf("fake ledger: no row for %s", run)
}

// Row is a copy of the newest row of run, or nil.
func (l *fakeLedger) Row(run string) *fakeTask {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, t := range slices.Backward(l.tasks) {
		if t.RunID == run {
			c := *t
			return &c
		}
	}
	return nil
}

// Restart is a gateway restart: every queued or running turn fails with
// the gateway's restart abort when cut is set, the memory of keys is
// forgotten, and every connection drops.
func (l *fakeLedger) Restart(cut bool) {
	l.mu.Lock()
	for _, t := range l.tasks {
		if cut && (t.Status == "queued" || t.Status == "running") {
			l.seq++
			l.rev++
			t.Status, t.Error, t.updated = "failed", restartAbort, l.seq
		}
	}
	l.remembered = map[string]bool{}
	l.mu.Unlock()
	l.g.dropAll()
}

// OnAgent sets what a request for a key the gateway does not remember
// does; nil accepts it.
func (l *fakeLedger) OnAgent(f func(r *AgentReq)) { l.set(func(l *fakeLedger) { l.onAgent = f }) }

// Requests are the agent requests received, oldest first.
func (l *fakeLedger) Requests() []AgentReq {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.requests)
}

// SetSession sets the session row sessions.describe answers for key.
func (l *fakeLedger) SetSession(key string, row map[string]any) {
	l.set(func(l *fakeLedger) { l.sessions[key] = row })
}

func (l *fakeLedger) agent(fc *fakeConn, id string, p *format.Object) {
	r := AgentReq{
		Key: paramString(p, "idempotencyKey"), Agent: paramString(p, "agentId"),
		SessionKey: paramString(p, "sessionKey"), Message: paramString(p, "message"), Timeout: -1,
		l: l, fc: fc, id: id,
	}
	if v, ok := p.Get("timeout"); ok {
		f, _ := v.(float64)
		r.Timeout = int64(f)
	}
	r.Deliver, _ = p.Get("deliver")
	l.mu.Lock()
	l.requests = append(l.requests, r)
	known := l.remembered[r.Key]
	hook := l.onAgent
	l.mu.Unlock()
	switch {
	case known:
		r.Answer() // the gateway answers a key it remembers with the same run
	case hook != nil:
		hook(&r)
	default:
		r.Accept()
	}
}

// publicStatus is the status the gateway's ledger reports.
func publicStatus(s string) string {
	switch s {
	case "succeeded":
		return "completed"
	case "lost":
		return "failed"
	}
	return s
}

// cutText is the gateway's sanitising of a ledger text: whitespace runs
// made one space, trimmed, and over max UTF-16 units cut to max-1 of them
// plus "…".
func cutText(s string, maxUnits int) string {
	s = strings.Join(strings.Fields(s), " ")
	units := utf16.Encode([]rune(s))
	if len(units) <= maxUnits {
		return s
	}
	keep := units[:maxUnits-1]
	if n := len(keep); n > 0 && utf16.IsSurrogate(rune(keep[n-1])) && keep[n-1] < 0xdc00 {
		keep = keep[:n-1]
	}
	return strings.TrimRight(string(utf16.Decode(keep)), " ") + cutMark
}

func (t *fakeTask) summary(withResult bool) map[string]any {
	m := map[string]any{
		"id": t.ID, "taskId": t.ID, "kind": "cli", "runtime": "cli", "status": publicStatus(t.Status),
		"title": "Background task", "agentId": t.AgentID, "sessionKey": t.SessionKey,
		"childSessionKey": t.SessionKey, "ownerKey": t.SessionKey, "runId": t.RunID,
		"createdAt": t.CreatedAt, "updatedAt": t.CreatedAt + int64(t.updated), "deliveryStatus": "not_applicable",
	}
	if e := cutText(t.Error, 120); e != "" {
		m["error"] = e
	}
	if s := cutText(t.Summary, 120); s != "" {
		m["terminalSummary"] = s
	}
	if r := cutText(t.Summary, 4000); withResult && r != "" {
		m["result"] = r
	}
	return m
}

func (l *fakeLedger) list(fc *fakeConn, id string, p *format.Object) {
	key, cursor := paramString(p, "sessionKey"), paramString(p, "cursor")
	limit := ledgerPage
	if v, ok := p.Get("limit"); ok {
		f, _ := v.(float64)
		limit = int(f)
	}
	l.mu.Lock()
	if l.refuseLists > 0 {
		l.refuseLists--
		l.mu.Unlock()
		fc.fail(id, "INVALID_REQUEST", "unknown agent id", nil)
		return
	}
	if cursor != "" && l.expireCursors > 0 {
		l.expireCursors--
		l.mu.Unlock()
		fc.fail(id, "INVALID_REQUEST", "invalid or expired tasks.list cursor; restart pagination without a cursor", nil)
		return
	}
	var rows []*fakeTask
	for _, t := range l.tasks {
		if t.SessionKey == key {
			rows = append(rows, t)
		}
	}
	slices.SortStableFunc(rows, func(a, b *fakeTask) int { return b.updated - a.updated })
	offset := 0
	if cursor != "" {
		off, rev, _ := strings.Cut(strings.TrimPrefix(cursor, "c"), "r")
		offset, _ = strconv.Atoi(off)
		if r, _ := strconv.Atoi(rev); !l.looseCursors && r != l.rev {
			l.mu.Unlock()
			fc.fail(id, "INVALID_REQUEST", "invalid or expired tasks.list cursor; restart pagination without a cursor", nil)
			return
		}
	}
	size := min(limit, l.pageSize)
	end := min(offset+size, len(rows))
	page := []any{}
	for _, t := range rows[min(offset, end):end] {
		page = append(page, t.summary(false))
	}
	next := "c" + strconv.Itoa(end) + "r" + strconv.Itoa(l.rev)
	hook := l.afterPage
	l.mu.Unlock()
	if hook != nil {
		hook(l, cursor != "")
	}
	res := map[string]any{"tasks": page}
	if end < len(rows) {
		res["nextCursor"] = next
	}
	fc.respond(id, res)
}

func (l *fakeLedger) get(fc *fakeConn, id string, p *format.Object) {
	task := paramString(p, "taskId")
	l.mu.Lock()
	l.gets = append(l.gets, task)
	var found map[string]any
	for _, t := range l.tasks {
		if t.ID == task {
			found = t.summary(true)
		}
	}
	l.mu.Unlock()
	if found == nil {
		fc.fail(id, "INVALID_REQUEST", "task not found: "+task, nil)
		return
	}
	fc.respond(id, map[string]any{"task": found})
}

// listSessions answers sessions.list: a row for every session the fake
// knows of, from its session rows and its ledger.
func (l *fakeLedger) listSessions(fc *fakeConn, id string, _ *format.Object) {
	l.mu.Lock()
	seen := map[string]bool{}
	for k := range l.sessions {
		seen[k] = true
	}
	for _, t := range l.tasks {
		seen[t.SessionKey] = true
	}
	l.mu.Unlock()
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	rows := []any{}
	for _, k := range keys {
		rows = append(rows, map[string]any{"key": k, "kind": "direct"})
	}
	fc.respond(id, map[string]any{"sessions": rows, "hasMore": false})
}

func (l *fakeLedger) describe(fc *fakeConn, id string, p *format.Object) {
	l.mu.Lock()
	row := l.sessions[paramString(p, "key")]
	l.mu.Unlock()
	if row == nil {
		fc.respond(id, map[string]any{"session": nil})
		return
	}
	fc.respond(id, map[string]any{"session": row})
}

func (l *fakeLedger) abort(fc *fakeConn, id string, p *format.Object) {
	key, run := paramString(p, "key"), paramString(p, "runId")
	l.mu.Lock()
	l.aborts = append(l.aborts, map[string]string{"key": key, "runId": run})
	aborted := false
	for _, t := range slices.Backward(l.tasks) {
		if t.RunID == run && t.SessionKey == key {
			if t.Status == "queued" || t.Status == "running" {
				l.seq++
				l.rev++
				t.Status, t.Error, t.updated = "cancelled", "aborted", l.seq
				aborted = true
			}
			break
		}
	}
	l.mu.Unlock()
	if aborted {
		fc.respond(id, map[string]any{"ok": true, "abortedRunId": run, "status": "aborted"})
		return
	}
	fc.respond(id, map[string]any{"ok": true, "abortedRunId": nil, "status": "no-active-run"})
}

// String names the row for failures.
func (t *fakeTask) String() string {
	return fmt.Sprintf("%s %s %s %q", t.ID, t.RunID, t.Status, t.Error)
}
