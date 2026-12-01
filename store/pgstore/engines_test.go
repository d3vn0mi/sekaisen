package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// enginesPipeline has an agent stage, an operator gate, and an agent stage
// whose first attempt the test ends without a completion, so its retry runs.
const enginesPipeline = "testdata/engines/pipeline.yaml"

// The agent each agent stage of the pipeline names.
var stageAgents = map[string]string{"draft": "drafter", "publish": "publisher"}

// The outcome the agent driver completes each agent stage with.
var stageOutcomes = map[string]string{"draft": "drafted", "publish": "published"}

// oneDefinition is a definitions source holding one loaded pipeline.
type oneDefinition struct{ l *format.Loaded }

func (d oneDefinition) Current(id string) (*format.Loaded, bool) {
	return d.l, id == d.l.Def.ID
}

// reports collects what the engines of a program report through OnError.
type reports struct {
	mu   sync.Mutex
	msgs []string
}

func (r *reports) add(msg string, err error) {
	if err != nil && err.Error() != msg {
		msg += ": " + err.Error()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
}

func (r *reports) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.msgs)
}

// countingHarness is a program's shared harness as one of its engines
// sees it: it counts the turns that engine started.
type countingHarness struct {
	*fakeharness.Harness
	started atomic.Int64
}

func (c *countingHarness) StartTurn(ctx context.Context, p adapter.StartTurn) (string, error) {
	id, err := c.Harness.StartTurn(ctx, p)
	if err == nil {
		c.started.Add(1)
	}
	return id, err
}

// program is one host on its own schema: its engines, as separate processes
// would run them (each on a pool of its own), share one harness instance and
// one token secret.
type program struct {
	name    string
	secret  []byte
	h       *fakeharness.Harness
	stores  []*pgstore.Store
	engines []*engine.Engine
	// starts are the engines' views of h, in the order of engines.
	starts []*countingHarness
	errs   *reports
	// wake is signalled, without blocking, by every event of every engine.
	wake chan struct{}
	runs []string
	// completions counts the completions each engine took.
	completions []int
}

func newProgram(t *testing.T, name, harness string, secret byte, engines int, def *format.Loaded) *program {
	t.Helper()
	schema := newSchema(t)
	p := &program{
		name:        name,
		secret:      []byte(strings.Repeat(string(rune(secret)), token.MinSecretBytes)),
		h:           fakeharness.New(),
		errs:        &reports{},
		wake:        make(chan struct{}, 1),
		completions: make([]int, engines),
	}
	for range engines {
		pool, err := pgxpool.NewWithConfig(context.Background(), pgPool(t).Config())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		st := openOn(t, pool, schema, harness)
		h := &countingHarness{Harness: p.h}
		e, err := engine.New(engine.Options{
			Store: st, Harness: h, Definitions: oneDefinition{def},
			TickInterval: 20 * time.Millisecond, TokenSecret: p.secret, OnError: p.errs.add,
		})
		if err != nil {
			t.Fatal(err)
		}
		e.Subscribe(func(engine.Event) {
			select {
			case p.wake <- struct{}{}:
			default:
			}
		})
		p.stores = append(p.stores, st)
		p.engines = append(p.engines, e)
		p.starts = append(p.starts, h)
	}
	return p
}

// drive starts n runs, spread over the program's engines, and answers them
// as agents and an operator would until every run has ended: each working
// agent stage run with a turn is completed with the token derived from the
// shared secret and its idempotency key, on the engines in turn, except the
// first attempt of publish, whose turn the harness reports ended without a
// completion; each open gate is approved, on the engines in turn.
func (p *program) drive(ctx context.Context, n int) error {
	for i := range n {
		id, err := p.engines[i%len(p.engines)].StartRun(ctx, "engines", map[string]any{"topic": p.name + " " + strconv.Itoa(i)}, engine.StartOptions{})
		if err != nil {
			return fmt.Errorf("start run %d: %w", i, err)
		}
		p.runs = append(p.runs, id)
	}
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	handled := map[string]bool{}
	next := 0
	for {
		ended := 0
		for _, id := range p.runs {
			v, err := p.engines[0].Status(ctx, id)
			if err != nil {
				return fmt.Errorf("status of %s: %w", id, err)
			}
			if v.Run.Status != store.RunWorking && v.Run.Status != store.RunInputRequired {
				ended++
				continue
			}
			sr := v.Live
			if sr == nil || handled[sr.ID] {
				continue
			}
			e := p.engines[next%len(p.engines)]
			switch {
			case sr.State == store.StateInputRequired && v.Gate != nil && v.Gate.ResolvedBy == "":
				err := e.ResolveGate(ctx, engine.GateAnswer{StageRunID: sr.ID, Outcome: "approve", By: "op"})
				if err != nil {
					return fmt.Errorf("resolve gate %s: %w", sr.ID, err)
				}
				handled[sr.ID] = true
				next++
			case sr.State == store.StateWorking && sr.AdapterRunID != "" && sr.Stage == "publish" && sr.RetryIndex == 0:
				p.h.SetOutcome(sr.AdapterRunID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
				handled[sr.ID] = true
			case sr.State == store.StateWorking && sr.AdapterRunID != "":
				res, err := e.Complete(ctx, engine.CompleteParams{
					Token:       token.Derive(p.secret, sr.IdempotencyKey),
					Outcome:     stageOutcomes[sr.Stage],
					CallerAgent: stageAgents[sr.Stage],
				})
				switch {
				case err != nil:
					return fmt.Errorf("complete %s: %w", sr.ID, err)
				case res.OK:
					// The agent's turn ends after its completion, as a real
					// one does, so both engines read it ended.
					p.h.SetOutcome(sr.AdapterRunID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
					handled[sr.ID] = true
					p.completions[next%len(p.engines)]++
					next++
				case res.Error != "the stage changed meanwhile; call again":
					return fmt.Errorf("complete %s refused: %s", sr.ID, res.Error)
				}
			}
		}
		if ended == len(p.runs) {
			// Done once no turn is still watched: every ended turn has
			// been read and closed.
			var watched []store.StageRun
			if err := p.stores[0].InTx(ctx, func(ctx context.Context, tx store.Tx) error {
				var err error
				watched, err = tx.ListStageRuns(ctx, store.StageRunFilter{InFlight: true, Limit: 1})
				return err
			}); err != nil {
				return fmt.Errorf("turns in flight: %w", err)
			}
			if len(watched) == 0 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.wake:
		case <-poll.C:
		}
	}
}

// history is a run with every stage run and transition it has.
type history struct {
	run   store.Run
	srs   []store.StageRun
	trans []store.Transition
}

func (p *program) history(t *testing.T, id string) history {
	t.Helper()
	return readHistory(t, p.stores[0], id)
}

// readHistory reads the run id with every stage run and transition it has.
func readHistory(t *testing.T, st store.Store, id string) history {
	t.Helper()
	var h history
	err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		if h.run, _, err = tx.Run(ctx, id); err != nil {
			return err
		}
		if h.srs, err = tx.ListStageRuns(ctx, store.StageRunFilter{RunID: id, Limit: 100}); err != nil {
			return err
		}
		h.trans, err = tx.Transitions(ctx, id, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// dump logs every run of the program that has not ended, for a test that
// timed out.
func (p *program) dump(t *testing.T) {
	t.Helper()
	for _, id := range p.runs {
		h := p.history(t, id)
		if h.run.Status != store.RunWorking && h.run.Status != store.RunInputRequired {
			continue
		}
		t.Logf("%s run %s: %s at %s", p.name, id, h.run.Status, h.run.CurrentStage)
		for _, sr := range h.srs {
			t.Logf("  stage run %s %s#%d %s ending=%q turn=%q seq=%d wait=%q", sr.ID, sr.Stage, sr.Attempt, sr.State, sr.Ending, sr.AdapterRunID, sr.DispatchSeq, sr.WaitReason)
		}
		for _, tr := range h.trans[max(0, len(h.trans)-10):] {
			t.Logf("  %s %s>%s %s %s", tr.Event, tr.From, tr.To, tr.Actor, tr.Detail)
		}
	}
	t.Logf("%s reported: %q", p.name, p.errs.got())
}

// attemptShape is what the test checks of each stage run of a run.
type attemptShape struct {
	stage   string
	attempt int
	state   store.StageRunState
	ending  store.Ending
}

// The stage runs of every run, oldest first: one per attempt.
var wantAttempts = []attemptShape{
	{"draft", 1, store.StateCompleted, ""},
	{"review", 1, store.StateCompleted, ""},
	{"publish", 1, store.StateFailed, store.EndingNoResult},
	{"publish", 2, store.StateCompleted, ""},
}

// check asserts that every run of the program completed with one stage run
// per attempt and the same log for each of them, a completed attempt's turn
// closed once, that its harness started one
// turn per agent attempt, each under the attempt's own key with the token
// derived from the program's secret, and that none of its turns carries a
// key of other's stage runs. It returns the program's idempotency keys.
func (p *program) check(t *testing.T) map[string]store.StageRun {
	t.Helper()
	rows := map[string]store.StageRun{}
	// attempts names every stage run by its stage and attempt.
	attempts := map[string]string{}
	turns := map[string]bool{}
	var events map[string][]string
	for _, id := range p.runs {
		h := p.history(t, id)
		if h.run.Status != store.RunCompleted {
			t.Errorf("%s run %s: %s at %s", p.name, id, h.run.Status, h.run.CurrentStage)
		}
		got := make([]attemptShape, len(h.srs))
		for i, sr := range h.srs {
			got[i] = attemptShape{sr.Stage, sr.Attempt, sr.State, sr.Ending}
			attempts[sr.ID] = fmt.Sprintf("%s#%d", sr.Stage, sr.Attempt)
			if _, agent := stageAgents[sr.Stage]; !agent {
				continue
			}
			rows[sr.IdempotencyKey] = sr
			if sr.DispatchSeq != 1 || sr.AdapterRunID == "" {
				t.Errorf("%s stage run %s: dispatch %d, turn %q", p.name, sr.ID, sr.DispatchSeq, sr.AdapterRunID)
			}
			if turns[sr.AdapterRunID] {
				t.Errorf("%s turn %s is recorded on two stage runs", p.name, sr.AdapterRunID)
			}
			turns[sr.AdapterRunID] = true
		}
		if !reflect.DeepEqual(got, wantAttempts) {
			t.Errorf("%s run %s stage runs:\n got %v\nwant %v", p.name, id, got, wantAttempts)
		}
		// Each stage run's own log is in a fixed order; the turn_ended of a
		// completed attempt may land among the next stage's events.
		evs := map[string][]string{}
		for _, tr := range h.trans {
			name := "run"
			if tr.StageRunID != "" {
				name = attempts[tr.StageRunID]
			}
			evs[name] = append(evs[name], tr.Event)
		}
		for _, name := range []string{"draft#1", "publish#2"} {
			if n := slices.Index(evs[name], "turn_ended"); n < 0 || slices.Contains(evs[name][n+1:], "turn_ended") {
				t.Errorf("%s run %s: %s log %v, want one turn_ended", p.name, id, name, evs[name])
			}
		}
		if events == nil {
			events = evs
			t.Logf("%s log: %v", p.name, evs)
		} else if !reflect.DeepEqual(evs, events) {
			t.Errorf("%s run %s log differs:\n got %v\nwant %v", p.name, id, evs, events)
		}
	}

	// The fake names its turns fr_1, fr_2, … and takes the next number only
	// for a key it has not seen, so the turns recorded being exactly fr_1 to
	// fr_N, with N the agent attempts, is its count of turns started.
	want := map[string]bool{}
	for i := range 3 * len(p.runs) {
		want["fr_"+strconv.Itoa(i+1)] = true
	}
	if !maps.Equal(turns, want) {
		t.Errorf("%s turns recorded: %v, want fr_1 to fr_%d", p.name, slices.Sorted(maps.Keys(turns)), len(want))
	}
	keys := map[string]int{}
	for _, c := range p.h.Calls() {
		keys[c.IdempotencyKey]++
		sr, ok := rows[c.IdempotencyKey]
		if !ok {
			t.Errorf("%s harness was sent key %q, which is no stage run's idempotency key here", p.name, c.IdempotencyKey)
			continue
		}
		if c.Agent != stageAgents[sr.Stage] || !strings.Contains(c.Message, token.Derive(p.secret, sr.IdempotencyKey)) {
			t.Errorf("%s turn under %s: agent %q, message without the derived token", p.name, c.IdempotencyKey, c.Agent)
		}
	}
	if len(keys) != len(rows) {
		t.Errorf("%s harness keys: %d, agent attempts: %d", p.name, len(keys), len(rows))
	}
	resent := 0
	for _, n := range keys {
		resent += n - 1
	}
	started := make([]int64, len(p.starts))
	for i, h := range p.starts {
		// Each engine dispatched work of its own, so the program ran
		// on all of them.
		if started[i] = h.started.Load(); started[i] == 0 {
			t.Errorf("%s engine %d started no turn", p.name, i)
		}
	}
	t.Logf("%s: %d turns, %d resent under the same key, turns started per engine %v, completions per engine %v",
		p.name, len(keys), resent, started, p.completions)
	// No start fails here, so a key sent twice is two engines sending one
	// reservation.
	if resent > 0 {
		t.Errorf("%s: %d turns resent under the same key", p.name, resent)
	}
	if got := p.h.Aborted(); len(got) > 0 {
		t.Errorf("%s harness aborted %v", p.name, got)
	}
	// A race lost to another engine is read again on the next tick, never
	// reported, so any report at all is a failure.
	for _, msg := range p.errs.got() {
		t.Errorf("%s reported: %q", p.name, msg)
	}
	return rows
}

// Two engines on one schema, sharing one harness instance and one token
// secret, run 20 runs while both tick; a third engine on another schema of
// the same database, with a harness of its own, runs 5 alongside them.
// Every run completes, no harness starts a key twice, every attempt has one
// stage run, and neither harness sees a turn of the other's schema.
func TestEngines(t *testing.T) {
	def, err := format.Load(enginesPipeline)
	if err != nil || len(def.Problems) > 0 {
		t.Fatalf("load %s: %v %q", enginesPipeline, err, def.Problems)
	}
	a := newProgram(t, "A", harnessA, 'a', 2, def)
	b := newProgram(t, "B", "demo@host-b", 'b', 1, def)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	runCtx, stop := context.WithCancel(ctx)
	var running sync.WaitGroup
	for _, p := range []*program{a, b} {
		for _, e := range p.engines {
			running.Go(func() {
				if err := e.Run(runCtx); err != nil {
					t.Errorf("%s: Run: %v", p.name, err)
				}
			})
		}
	}
	var driving sync.WaitGroup
	var errA, errB error
	driving.Go(func() { errA = a.drive(ctx, 20) })
	driving.Go(func() { errB = b.drive(ctx, 5) })
	driving.Wait()
	// Every engine has returned before the test reads or reports anything.
	stop()
	running.Wait()

	if errA != nil || errB != nil {
		a.dump(t)
		b.dump(t)
		t.Fatalf("A: %v; B: %v", errA, errB)
	}
	rowsA := a.check(t)
	rowsB := b.check(t)
	for _, x := range []struct {
		p     *program
		other map[string]store.StageRun
	}{{a, rowsB}, {b, rowsA}} {
		for _, c := range x.p.h.Calls() {
			if _, ok := x.other[c.IdempotencyKey]; ok {
				t.Errorf("harness %s saw %s, a key of the other schema", x.p.name, c.IdempotencyKey)
			}
		}
	}
	for _, p := range []*program{a, b} {
		for _, id := range p.runs {
			for _, tr := range p.history(t, id).trans {
				if tr.Event == "token_rederived" {
					t.Errorf("%s run %s: %s", p.name, id, tr.Event)
				}
			}
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Error("the test ran out of time")
	}
}
