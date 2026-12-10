package pgstore_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
)

// pollEvery and waitAtMost bound every wait of the restart test on another
// process: it polls, and never sleeps for a fixed time.
const (
	pollEvery  = 100 * time.Millisecond
	waitAtMost = 60 * time.Second
)

// step is one transition as the restart test compares them: the attempt it
// belongs to ("run" for the run's own), its event, states and actor.
type step struct {
	attempt, event, from, to, actor string
}

func (s step) String() string {
	return fmt.Sprintf("%s %s %s>%s %s", s.attempt, s.event, s.from, s.to, s.actor)
}

// steps is the run's transition log, oldest first.
func steps(h history) []step {
	names := map[string]string{}
	for _, sr := range h.srs {
		names[sr.ID] = fmt.Sprintf("%s#%d", sr.Stage, sr.Attempt)
	}
	out := make([]step, len(h.trans))
	for i, tr := range h.trans {
		name := "run"
		if tr.StageRunID != "" {
			name = names[tr.StageRunID]
		}
		out[i] = step{name, tr.Event, tr.From, tr.To, tr.Actor}
	}
	return out
}

// attempts is the shape of every stage run of the run, oldest first.
func attempts(h history) []attemptShape {
	out := make([]attemptShape, len(h.srs))
	for i, sr := range h.srs {
		out[i] = attemptShape{sr.Stage, sr.Attempt, sr.State, sr.Ending}
	}
	return out
}

// The stage runs of a run of the restart pipeline: one per attempt.
var restartAttempts = []attemptShape{
	{"draft", 1, store.StateCompleted, ""},
	{"review", 1, store.StateCompleted, ""},
	{"publish", 1, store.StateCompleted, ""},
}

func loadRestart(t *testing.T) *format.Loaded {
	t.Helper()
	def, err := format.Load(restartPipeline)
	if err != nil || len(def.Problems) > 0 {
		t.Fatalf("load %s: %v %q", restartPipeline, err, def.Problems)
	}
	return def
}

// aheadClock is real time moved on by an offset, so the engine that takes
// over can be past the lease the child took without the test waiting for
// it.
type aheadClock struct{ by atomic.Int64 }

func (c *aheadClock) Now() time.Time { return time.Now().Add(time.Duration(c.by.Load())) }

func (c *aheadClock) set(d time.Duration) { c.by.Store(int64(d)) }

// childLease is how long the child's lease on a reservation lasts: three of
// its call timeouts.
const childLease = 3 * childCallTimeout

func restartEngine(t *testing.T, st store.Store, h adapter.Harness, def *format.Loaded, errs *reports, clock engine.Clock) *engine.Engine {
	t.Helper()
	e, err := engine.New(engine.Options{
		Store: st, Harness: h, Definitions: oneDefinition{def},
		TokenSecret: restartSecret, OnError: errs.add, Clock: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// finish answers the run as its agents and operator would, one engine tick
// at a time, until the run has ended and no turn is in flight: each working
// agent stage run with a turn is completed with the token derived from the
// secret and its idempotency key, after which its harness reports the turn
// ended, and each open gate is approved. One tick, then one answer, so the
// log is the same on every run.
func finish(ctx context.Context, e *engine.Engine, st store.Store, h *fakeharness.Harness, runID string) error {
	handled := map[string]bool{}
	for range 200 {
		if err := e.Tick(ctx); err != nil {
			return fmt.Errorf("tick: %w", err)
		}
		v, err := e.Status(ctx, runID)
		if err != nil {
			return fmt.Errorf("status: %w", err)
		}
		if v.Run.Status != store.RunWorking && v.Run.Status != store.RunInputRequired {
			var watched []store.StageRun
			if err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
				var err error
				watched, err = tx.ListStageRuns(ctx, store.StageRunFilter{InFlight: true, Limit: 1})
				return err
			}); err != nil {
				return fmt.Errorf("turns in flight: %w", err)
			}
			if len(watched) == 0 {
				return nil
			}
			continue
		}
		sr := v.Live
		if sr == nil || handled[sr.ID] {
			continue
		}
		switch {
		case sr.State == store.StateInputRequired && v.Gate != nil && v.Gate.ResolvedBy == "":
			if err := e.ResolveGate(ctx, engine.GateAnswer{StageRunID: sr.ID, Outcome: "approve", By: "op"}); err != nil {
				return fmt.Errorf("resolve gate %s: %w", sr.ID, err)
			}
			handled[sr.ID] = true
		case sr.State == store.StateWorking && sr.AdapterRunID != "":
			res, err := e.Complete(ctx, engine.CompleteParams{
				Token:       token.Derive(restartSecret, sr.IdempotencyKey),
				Outcome:     stageOutcomes[sr.Stage],
				CallerAgent: stageAgents[sr.Stage],
			})
			if err != nil {
				return fmt.Errorf("complete %s: %w", sr.ID, err)
			}
			if !res.OK {
				return fmt.Errorf("complete %s refused: %s", sr.ID, res.Error)
			}
			h.SetOutcome(sr.AdapterRunID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
			handled[sr.ID] = true
		}
	}
	return errors.New("the run did not finish in 200 ticks")
}

// onlyRun is the id of the one run the schema holds.
func onlyRun(t *testing.T, st store.Store) string {
	t.Helper()
	var runs []store.Run
	if err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		runs, err = tx.ListRuns(ctx, store.RunFilter{Limit: 10})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("%d runs in the schema, want 1", len(runs))
	}
	return runs[0].ID
}

// baselineLog runs the restart pipeline once without a kill and returns its
// transition log.
func baselineLog(t *testing.T, def *format.Loaded) []step {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	st := open(t, newSchema(t), harnessA)
	h := fakeharness.New()
	errs := &reports{}
	e := restartEngine(t, st, h, def, errs, nil)
	id, err := e.StartRun(ctx, "restart", restartInputs, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := finish(ctx, e, st, h, id); err != nil {
		t.Fatal(err)
	}
	hist := readHistory(t, st, id)
	if hist.run.Status != store.RunCompleted || !slices.Equal(attempts(hist), restartAttempts) {
		t.Fatalf("baseline run %s, stage runs %v", hist.run.Status, attempts(hist))
	}
	if got := errs.got(); len(got) > 0 {
		t.Fatalf("baseline reported %q", got)
	}
	return steps(hist)
}

// child is a child engine process.
type child struct {
	cmd    *exec.Cmd
	out    bytes.Buffer
	exited chan error
	once   sync.Once
	err    error
}

// startChild runs this test binary as the child engine at the kill point on
// the schema; the test kills it when it ends, if it has not already.
func startChild(t *testing.T, schema, appName string, point int) *child {
	t.Helper()
	c := &child{exited: make(chan error, 1)}
	c.cmd = exec.Command(os.Args[0], "-test.run=^TestRestartChild$", "-test.count=1", "-test.timeout=90s") //nolint:gosec // this test binary itself
	c.cmd.Env = append(os.Environ(),
		childPointEnv+"="+strconv.Itoa(point),
		childDSNEnv+"="+adminConfig.ConnString(),
		childSchemaEnv+"="+schema,
		childHarnessEnv+"="+harnessA,
		// Names the child's connections, so the test sees them gone.
		"PGAPPNAME="+appName,
	)
	c.cmd.Stdout, c.cmd.Stderr = &c.out, &c.out
	if err := c.cmd.Start(); err != nil {
		t.Fatalf("start the child: %v", err)
	}
	go func() { c.exited <- c.cmd.Wait() }()
	t.Cleanup(func() { _ = c.kill() })
	return c
}

// kill kills the child, if it is still running, and waits for it.
func (c *child) kill() error {
	c.once.Do(func() {
		_ = c.cmd.Process.Kill()
		c.err = <-c.exited
	})
	return c.err
}

// marked is the marker a child wrote at its kill point.
type marked struct {
	point        int
	turnKey      string
	adapterRunID string
	transitionID int64
}

// awaitMarker polls for the child's marker, failing the test with the
// child's output when the child ends first or no marker comes.
func awaitMarker(t *testing.T, c *child, schema string) marked {
	t.Helper()
	deadline := time.After(waitAtMost)
	poll := time.NewTicker(pollEvery)
	defer poll.Stop()
	for {
		var m []marked
		rows, err := pgPool(t).Query(context.Background(), "SELECT point, turn_key, adapter_run_id, transition_id FROM "+schema+".markers")
		if err == nil {
			for rows.Next() {
				var x marked
				if err := rows.Scan(&x.point, &x.turnKey, &x.adapterRunID, &x.transitionID); err != nil {
					t.Fatal(err)
				}
				m = append(m, x)
			}
			err = rows.Err()
		}
		if err != nil {
			t.Fatalf("read the markers: %v", err)
		}
		switch len(m) {
		case 0:
		case 1:
			return m[0]
		default:
			t.Fatalf("%d markers: %v", len(m), m)
		}
		select {
		case err := <-c.exited:
			c.exited <- err
			t.Fatalf("the child ended before its kill point: %v\n%s", err, c.out.String())
		case <-deadline:
			_ = c.kill()
			t.Fatalf("no marker after %s; the child said:\n%s", waitAtMost, c.out.String())
		case <-poll.C:
		}
	}
}

// awaitGone polls until the server holds no connection named appName: a
// transaction the killed child had open is then rolled back.
func awaitGone(t *testing.T, appName string) {
	t.Helper()
	deadline := time.After(waitAtMost)
	poll := time.NewTicker(pollEvery)
	defer poll.Stop()
	for {
		var n int
		if err := pgPool(t).QueryRow(context.Background(), "SELECT count(*) FROM pg_stat_activity WHERE application_name = $1", appName).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("%d connections of the killed child still open after %s", n, waitAtMost)
		case <-poll.C:
		}
	}
}

// childBackends counts the server's connections named appName, and those of
// them idle inside a transaction.
func childBackends(t *testing.T, appName string) (total, inTx int) {
	t.Helper()
	err := pgPool(t).QueryRow(context.Background(), `
		SELECT count(*), count(*) FILTER (WHERE state = 'idle in transaction')
		  FROM pg_stat_activity WHERE application_name = $1`, appName).Scan(&total, &inTx)
	if err != nil {
		t.Fatal(err)
	}
	return total, inTx
}

// turnRow is a turn the child's harness accepted.
type turnRow struct{ turnKey, adapterRunID string }

func acceptedTurns(t *testing.T, schema string) []turnRow {
	t.Helper()
	rows, err := pgPool(t).Query(context.Background(), "SELECT turn_key, adapter_run_id FROM "+schema+".harness_keys ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	var out []turnRow
	for rows.Next() {
		var r turnRow
		if err := rows.Scan(&r.turnKey, &r.adapterRunID); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// upTo is the log up to the first turn_started, that one included when
// with is set.
func upTo(log []step, with bool) []step {
	for i, s := range log {
		if s.event == "turn_started" {
			if with {
				i++
			}
			return slices.Clone(log[:i])
		}
	}
	return slices.Clone(log)
}

// The restart test: a child engine process, killed at each point of a
// turn's dispatch, is followed by an engine on the same schema whose harness
// adopts every turn the child's harness accepted (none at killForgotten).
// The run completes, no turn is started twice, each attempt has one stage
// run, and the log is the one a run without the kill writes, apart from the
// attempt the restart finds lost at killForgotten.
func TestRestart(t *testing.T) {
	pgPool(t)
	def := loadRestart(t)
	want := baselineLog(t, def)
	t.Logf("baseline: %v", want)
	for _, tc := range []struct {
		name  string
		point int
	}{
		{"before the harness sees the turn", killBeforeStart},
		{"after the harness accepts the turn", killAfterAccept},
		{"while the turn runs", killWhileRunning},
		{"while the turn runs, forgotten by the next harness", killForgotten},
		{"inside the transaction that records the turn", killInTx},
	} {
		t.Run(tc.name, func(t *testing.T) { restartAt(t, def, tc.point, want) })
	}
}

func restartAt(t *testing.T, def *format.Loaded, point int, baseline []step) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	schemaName := newSchema(t)
	schema := pgx.Identifier{schemaName}.Sanitize()
	st := open(t, schemaName, harnessA)
	if _, err := pgPool(t).Exec(ctx, fmt.Sprintf(restartTables, schema)); err != nil {
		t.Fatal(err)
	}
	// Listening from before the child starts, so every notification of the
	// schema is seen.
	listener := listen(ctx, t, st.Channel())

	appName := "sekaisen-restart-" + schemaName
	c := startChild(t, schemaName, appName, point)
	m := awaitMarker(t, c, schema)
	// The child's connections are seen under its name, so their end below
	// is seen too; at killInTx exactly one of them is inside a transaction.
	total, inTx := childBackends(t, appName)
	if total == 0 {
		t.Fatalf("no connection of the child is named %q", appName)
	}
	if wantInTx := map[bool]int{true: 1, false: 0}[point == killInTx]; inTx != wantInTx {
		t.Fatalf("%d of the child's connections are idle in a transaction at its kill point, want %d", inTx, wantInTx)
	}
	if err := c.kill(); err == nil || !strings.Contains(err.Error(), "killed") {
		t.Fatalf("the child ended with %v, want killed:\n%s", err, c.out.String())
	}
	awaitGone(t, appName)
	if m.point != point {
		t.Fatalf("marker of kill point %d, want %d", m.point, point)
	}

	// What the store holds after the kill, before any engine takes over,
	// shows the child stopped where it should have.
	runID := onlyRun(t, st)
	before := readHistory(t, st, runID)
	accepted := acceptedTurns(t, schema)
	if len(before.srs) != 1 {
		t.Fatalf("%d stage runs after the kill, want draft#1 only", len(before.srs))
	}
	first := before.srs[0]
	if first.Stage != "draft" || first.Attempt != 1 || first.DispatchSeq != 1 || first.TokenHash == "" {
		t.Fatalf("after the kill: %s#%d dispatch %d, token hash %q", first.Stage, first.Attempt, first.DispatchSeq, first.TokenHash)
	}
	firstKey := token.TurnKey(first.IdempotencyKey, 1)
	recorded := point == killWhileRunning || point == killForgotten
	wantState, wantTurn := store.StateSubmitted, ""
	if recorded {
		wantState, wantTurn = store.StateWorking, m.adapterRunID
	}
	if first.State != wantState || first.AdapterRunID != wantTurn {
		t.Fatalf("after the kill: draft#1 %s on turn %q, want %s on %q", first.State, first.AdapterRunID, wantState, wantTurn)
	}
	if got, want := steps(before), upTo(baseline, recorded); !slices.Equal(got, want) {
		t.Fatalf("log after the kill:\n got %v\nwant %v", got, want)
	}
	switch point {
	case killBeforeStart:
		if len(accepted) != 0 || m.turnKey != firstKey {
			t.Fatalf("the harness accepted %v, and was sent %q; want nothing accepted of %q", accepted, m.turnKey, firstKey)
		}
	default:
		if len(accepted) != 1 || accepted[0].turnKey != firstKey {
			t.Fatalf("the harness accepted %v, want one turn under %q", accepted, firstKey)
		}
		if recorded && accepted[0].adapterRunID != m.adapterRunID {
			t.Fatalf("the turn read was %q, the harness accepted %q", m.adapterRunID, accepted[0].adapterRunID)
		}
	}
	if point == killInTx {
		for _, tr := range before.trans {
			if tr.ID >= m.transitionID {
				t.Fatalf("transition %d of the killed transaction, or one after it, is stored: %s", tr.ID, tr.Event)
			}
		}
	}

	// The engine that takes over: a pool of its own, as a new process has,
	// and a harness that adopts the turns the child's harness accepted.
	pool, err := pgxpool.NewWithConfig(ctx, pgPool(t).Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	st2 := openOn(t, pool, schemaName, harnessA)
	h := fakeharness.New()
	var readsMu sync.Mutex
	var reads []string
	h.BeforeRead(func(_ context.Context, runID string) error {
		readsMu.Lock()
		defer readsMu.Unlock()
		reads = append(reads, runID)
		return nil
	})
	adopted := map[string]bool{}
	if point != killForgotten {
		for _, r := range accepted {
			h.Adopt(r.turnKey, r.adapterRunID)
			adopted[r.turnKey] = true
		}
	}
	errs := &reports{}
	clock := &aheadClock{}
	if point == killForgotten {
		// The restart took a call timeout: a turn the next harness does
		// not know is lost, not read again as one it may just have taken.
		clock.set(engine.DefaultCallTimeout)
	}
	e := restartEngine(t, st2, h, def, errs, clock)
	// What Run does first, before any tick.
	if err := e.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	readsMu.Lock()
	reconciled := slices.Clone(reads)
	readsMu.Unlock()
	if recorded && !slices.Equal(reconciled, []string{m.adapterRunID}) {
		t.Fatalf("reconciliation read the turns %q, want the child's %q", reconciled, m.adapterRunID)
	}
	if !recorded && len(reconciled) > 0 {
		t.Fatalf("reconciliation read the turns %q with none recorded", reconciled)
	}
	if point == killWhileRunning {
		if got := readHistory(t, st2, runID); !slices.Equal(steps(got), steps(before)) || got.srs[0].State != store.StateWorking {
			t.Fatalf("reconciliation changed a running turn: %v", steps(got))
		}
	}
	if !recorded {
		// The child's reservation is sent again only once its lease
		// lapses: a tick inside the lease leaves it as it is.
		held := readHistory(t, st2, runID).srs[0]
		if !held.ReservedUntil.After(time.Now()) {
			t.Fatalf("after the kill: draft#1 leased until %v, want a live lease", held.ReservedUntil)
		}
		if err := e.Tick(ctx); err != nil {
			t.Fatalf("tick inside the lease: %v", err)
		}
		if got := readHistory(t, st2, runID).srs[0]; len(h.Calls()) != 0 || got.Version != held.Version {
			t.Fatalf("a tick inside the child's lease sent %d turns, draft#1 version %d, want %d", len(h.Calls()), got.Version, held.Version)
		}
		clock.set(childLease + time.Minute)
	}
	if err := finish(ctx, e, st2, h, runID); err != nil {
		dumpHistory(t, readHistory(t, st2, runID))
		t.Fatal(err)
	}
	after := readHistory(t, st2, runID)
	got := steps(after)
	t.Logf("log: %v", got)

	if after.run.Status != store.RunCompleted {
		t.Errorf("run %s at %s", after.run.Status, after.run.CurrentStage)
	}
	wantAttempts := restartAttempts
	wantLog := baseline
	if point == killForgotten {
		wantAttempts = append([]attemptShape{{"draft", 1, store.StateFailed, store.EndingLost}, {"draft", 2, store.StateCompleted, ""}}, restartAttempts[1:]...)
		wantLog = forgottenLog(t, baseline)
	}
	if !slices.Equal(attempts(after), wantAttempts) {
		t.Errorf("stage runs:\n got %v\nwant %v", attempts(after), wantAttempts)
	}
	if !slices.Equal(got, wantLog) {
		t.Errorf("log:\n got %v\nwant %v", got, wantLog)
	}

	// No turn started twice, counting both processes: each agent attempt
	// has exactly one turn started for it, under one dispatch.
	parentStarts := map[string]int{}
	resent := map[string]int{}
	for _, call := range h.Calls() {
		resent[call.IdempotencyKey]++
		if !adopted[call.IdempotencyKey] {
			parentStarts[call.IdempotencyKey] = 1
		}
	}
	childStarts := map[string]int{}
	for _, r := range accepted {
		childStarts[r.turnKey]++
	}
	owner := map[string]string{}
	for _, sr := range after.srs {
		if _, agent := stageAgents[sr.Stage]; !agent {
			continue
		}
		name := fmt.Sprintf("%s#%d", sr.Stage, sr.Attempt)
		if sr.DispatchSeq != 1 || sr.AdapterRunID == "" {
			t.Errorf("%s: dispatch %d, turn %q", name, sr.DispatchSeq, sr.AdapterRunID)
		}
		owner[token.TurnKey(sr.IdempotencyKey, sr.DispatchSeq)] = name
		// Every turn key of the attempt, whatever its dispatch: the turns
		// started for the attempt in both processes are one.
		started := map[string]int{}
		for _, starts := range []map[string]int{childStarts, parentStarts} {
			for key, n := range starts {
				if key == sr.IdempotencyKey || strings.HasPrefix(key, sr.IdempotencyKey+":") {
					started[key] += n
				}
			}
		}
		total := 0
		for _, n := range started {
			total += n
		}
		if total != 1 {
			t.Errorf("%s: turns started for it, by turn key (child and restarted engine together): %v, want one", name, started)
		}
	}
	for key := range resent {
		if owner[key] == "" {
			t.Errorf("the harness was sent %q, no attempt's turn key", key)
		}
	}
	for key := range childStarts {
		if owner[key] == "" {
			t.Errorf("the child's harness accepted %q, no attempt's turn key", key)
		}
	}

	draft := after.srs[0]
	switch point {
	case killBeforeStart:
		// The same turn key is sent again and starts the turn once.
		if calls := h.Calls(); len(calls) == 0 || calls[0].IdempotencyKey != m.turnKey {
			t.Errorf("the first turn sent after the restart is %v, want the child's %q", calls, m.turnKey)
		}
	case killAfterAccept, killInTx:
		// The resend gets the accepted turn back.
		if resent[firstKey] != 1 || draft.AdapterRunID != accepted[0].adapterRunID {
			t.Errorf("%s sent %d times; draft#1 on %q, the accepted turn is %q", firstKey, resent[firstKey], draft.AdapterRunID, accepted[0].adapterRunID)
		}
	case killWhileRunning:
		// Kept, not sent again; the completion ended it.
		if resent[firstKey] != 0 || draft.AdapterRunID != accepted[0].adapterRunID {
			t.Errorf("%s sent %d times; draft#1 on %q, the accepted turn is %q", firstKey, resent[firstKey], draft.AdapterRunID, accepted[0].adapterRunID)
		}
	case killForgotten:
		// The retry is a new attempt under a new key.
		retry := after.srs[1]
		if retry.IdempotencyKey == draft.IdempotencyKey || resent[firstKey] != 0 {
			t.Errorf("retry key %q, first %q, the first sent %d times after the restart", retry.IdempotencyKey, draft.IdempotencyKey, resent[firstKey])
		}
	}
	if got := h.Aborted(); len(got) > 0 {
		t.Errorf("the harness aborted %v", got)
	}
	if got := errs.got(); len(got) > 0 {
		t.Errorf("the restarted engine reported %q", got)
	}

	// Every transition committed was notified, and no other: a sentinel
	// committed last is received last, so everything before it has been.
	var sentinel int64
	if err := st2.InTx(ctx, func(ctx context.Context, tx store.Tx) (err error) {
		sentinel, err = appendTransition(ctx, tx, "sentinel", "sentinel")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var notified []string
	for {
		n, err := listener.WaitForNotification(ctx)
		if err != nil {
			t.Fatalf("after %d notifications: %v", len(notified), err)
		}
		if n.Payload == fmt.Sprintf("%d:sentinel", sentinel) {
			break
		}
		notified = append(notified, n.Payload)
	}
	var committed []string
	for _, tr := range after.trans {
		committed = append(committed, fmt.Sprintf("%d:%s", tr.ID, runID))
	}
	if !slices.Equal(notified, committed) {
		t.Errorf("notified:\n %q\nwant the transitions committed:\n %q", notified, committed)
	}
	if point == killInTx {
		for _, p := range notified {
			if strings.HasPrefix(p, strconv.FormatInt(m.transitionID, 10)+":") {
				t.Errorf("notified %q, the rolled-back transition", p)
			}
		}
		for _, tr := range after.trans {
			if tr.ID == m.transitionID {
				t.Errorf("transition %d of the killed transaction is stored", tr.ID)
			}
		}
	}
}

// forgottenLog is the log a run killed at killForgotten writes: the
// baseline's up to the first attempt's turn; then reconciliation ends that
// attempt lost and submits its retry, both as engine:reconcile; the retry
// starts its own turn; and from there the baseline's again, with the retry
// in the first attempt's place.
func forgottenLog(t *testing.T, baseline []step) []step {
	t.Helper()
	log := upTo(baseline, true)
	turn := len(log)
	if turn == 0 || log[turn-1].attempt != "draft#1" {
		t.Fatalf("the baseline's first turn is not draft#1's: %v", log)
	}
	log = append(log,
		step{"draft#1", "lost", "working", "failed", "engine:reconcile"},
		step{"draft#2", "stage_submitted", "", "submitted", "engine:reconcile"},
		step{"draft#2", "turn_started", "submitted", "working", "engine"},
	)
	for _, s := range baseline[turn:] {
		if s.attempt == "draft#1" {
			s.attempt = "draft#2"
		}
		log = append(log, s)
	}
	return log
}

func dumpHistory(t *testing.T, h history) {
	t.Helper()
	t.Logf("run %s %s at %s", h.run.ID, h.run.Status, h.run.CurrentStage)
	for _, sr := range h.srs {
		t.Logf("  stage run %s %s#%d %s ending=%q turn=%q seq=%d wait=%q", sr.ID, sr.Stage, sr.Attempt, sr.State, sr.Ending, sr.AdapterRunID, sr.DispatchSeq, sr.WaitReason)
	}
	for _, s := range steps(h) {
		t.Logf("  %v", s)
	}
}

// supervisedPipeline is the pipeline with a supervisor that docs/format.md
// shows: build hands off to operate, which can resume it.
const supervisedPipeline = "../../testdata/fixtures/defs/supervised/pipeline.yaml"

// The hand-off survives a restart: an engine stops for good while the
// supervisor's turn runs, after the hand-off is stored and before the
// supervisor completes. The engine that takes over, on a pool of its own and
// with a harness that adopts the turn, completes the supervisor, and its
// $resume enters the stage that handed off, as a new visit carrying the
// supervisor's note.
func TestHandoffSurvivesRestart(t *testing.T) {
	pgPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	def, err := format.Load(supervisedPipeline)
	if err != nil || len(def.Problems) > 0 {
		t.Fatalf("load %s: %v %q", supervisedPipeline, err, def.Problems)
	}
	schemaName := newSchema(t)

	// The first engine, on a pool of its own that closes with it.
	poolA, err := pgxpool.NewWithConfig(ctx, pgPool(t).Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(poolA.Close)
	stA := openOn(t, poolA, schemaName, harnessA)
	hA := fakeharness.New()
	errsA := &reports{}
	eA := restartEngine(t, stA, hA, def, errsA, nil)
	runID, err := eA.StartRun(ctx, "deliver", map[string]any{}, engine.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// build's turn ends without a result, and its retries (lost only) do
	// not cover that: it is exhausted and hands off to operate, whose turn
	// is dispatched in the same tick.
	var op store.StageRun
	for i := 0; ; i++ {
		if i == 10 {
			dumpHistory(t, readHistory(t, stA, runID))
			t.Fatal("operate's turn was not dispatched in 10 ticks")
		}
		if err := eA.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		h := readHistory(t, stA, runID)
		last := h.srs[len(h.srs)-1]
		if last.Stage == "build" && last.State == store.StateWorking {
			hA.SetOutcome(last.AdapterRunID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
		}
		if last.Stage == "operate" && last.State == store.StateWorking && last.AdapterRunID != "" {
			op = last
			break
		}
	}

	// The kill point: the hand-off is stored, operate's turn runs.
	before := readHistory(t, stA, runID)
	wantBefore := []attemptShape{
		{"build", 1, store.StateFailed, store.EndingNoResult},
		{"operate", 1, store.StateWorking, ""},
	}
	if got := attempts(before); !slices.Equal(got, wantBefore) {
		t.Fatalf("stage runs at the kill point:\n got %v\nwant %v", got, wantBefore)
	}
	build1 := before.srs[0]
	var handoff struct {
		Next    string `json:"next"`
		Handoff struct {
			Stage    string  `json:"stage"`
			StageRun string  `json:"stage_run"`
			Ending   *string `json:"ending"`
			Outcome  *string `json:"outcome"`
		} `json:"handoff"`
	}
	found := false
	for _, tr := range before.trans {
		if tr.StageRunID == build1.ID && tr.Event == "no_result" {
			if err := json.Unmarshal(tr.Detail, &handoff); err != nil {
				t.Fatalf("detail of build's no_result %s: %v", tr.Detail, err)
			}
			found = true
		}
	}
	hand := handoff.Handoff
	if !found || handoff.Next != "operate" || hand.Stage != "build" || hand.StageRun != build1.ID ||
		hand.Ending == nil || *hand.Ending != "no_result" || hand.Outcome != nil {
		t.Fatalf("build's no_result (found %v) records %+v, want next operate and the hand-off of %s", found, handoff, build1.ID)
	}
	if got := errsA.got(); len(got) > 0 {
		t.Fatalf("the first engine reported %q", got)
	}

	// The first engine stops for good: nothing of it is used again, and its
	// pool is closed, so whatever it held in memory is gone.
	poolA.Close()

	poolB, err := pgxpool.NewWithConfig(ctx, pgPool(t).Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(poolB.Close)
	stB := openOn(t, poolB, schemaName, harnessA)
	hB := fakeharness.New()
	hB.Adopt(token.TurnKey(op.IdempotencyKey, op.DispatchSeq), op.AdapterRunID)
	errsB := &reports{}
	eB := restartEngine(t, stB, hB, def, errsB, nil)

	// What the store says after the restart, before the supervisor answers.
	if err := stB.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		n, resume, err := engine.Handoffs(ctx, tx, runID, "operate")
		if err != nil {
			return err
		}
		if n != 1 || resume != "build" {
			t.Errorf("after the restart: %d hand-offs, $resume leads to %q; want 1 and build", n, resume)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := eB.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got := readHistory(t, stB, runID); !slices.Equal(steps(got), steps(before)) {
		t.Fatalf("reconciliation changed the running supervisor:\n got %v\nwant %v", steps(got), steps(before))
	}

	// The supervisor answers the engine that took over: retry, with a note.
	const note = "the build server is back"
	res, err := eB.Complete(ctx, engine.CompleteParams{
		Token:       token.Derive(restartSecret, op.IdempotencyKey),
		Outcome:     "retry",
		CallerAgent: "operator",
		Fields:      json.RawMessage(`{"note":"` + note + `"}`),
	})
	if err != nil || !res.OK {
		t.Fatalf("complete operate: %v %+v", err, res)
	}
	hB.SetOutcome(op.AdapterRunID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
	if err := eB.Tick(ctx); err != nil {
		t.Fatal(err)
	}

	after := readHistory(t, stB, runID)
	var resume map[string]any
	for _, tr := range after.trans {
		if tr.StageRunID == op.ID && tr.Event == "stage_completed" {
			if err := json.Unmarshal(tr.Detail, &resume); err != nil {
				t.Fatalf("detail of operate's completion %s: %v", tr.Detail, err)
			}
		}
	}
	if resume["next"] != "build" || resume["resume"] != true {
		t.Fatalf("operate's completion records %v, want next build and resume true", resume)
	}
	wantAfter := append(slices.Clone(wantBefore[:1]),
		attemptShape{"operate", 1, store.StateCompleted, ""},
		attemptShape{"build", 2, store.StateWorking, ""},
	)
	if got := attempts(after); !slices.Equal(got, wantAfter) {
		dumpHistory(t, after)
		t.Fatalf("stage runs after the resume:\n got %v\nwant %v", got, wantAfter)
	}
	build2 := after.srs[2]
	if build2.Visit != 2 || build2.RetryIndex != 0 {
		t.Errorf("the resumed build: visit %d, retry index %d; want a new visit, 2, at retry index 0", build2.Visit, build2.RetryIndex)
	}
	calls := hB.Calls()
	if len(calls) != 1 {
		t.Fatalf("the engine that took over started %d turns, want build's one", len(calls))
	}
	if want := "The pipeline's supervisor sent this stage back with a note:\n" + note + "\n"; !strings.HasPrefix(calls[0].Message, want) {
		t.Errorf("the resumed build's turn begins %q, want the supervisor's note %q", calls[0].Message, want)
	}
	if got := errsB.got(); len(got) > 0 {
		t.Errorf("the engine that took over reported %q", got)
	}
}
