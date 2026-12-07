package simulate

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

func hosted(t *testing.T) *format.Loaded {
	t.Helper()
	return load(t, "../testdata/fixtures/defs/hosted/pipeline.yaml")
}

// polled is a polling gate whose timeout leads back to it through a turn,
// so a run opens it more than once.
func polled(t *testing.T) *format.Loaded {
	t.Helper()
	return defFrom(t, `format: 1
id: polled
version: 1
start: g
stages:
  g:
    type: gate
    poll: { fact: demo.done, every: 5m }
    timeout: 1h
    on_timeout: { next: k }
    outcomes: { passed: { next: done } }
  k:
    type: agent
    agent: drafter
    session: run
    brief: k.md
    outcomes:
      again:
        next:
          - { if: "attempts(g) < 3", to: g }
          - { to: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`, map[string]string{"k.md": "Try again.\n"})
}

// The script that takes fix-loop to its review gate.
const toReview = "inputs: { topic: rust }\nstages:\n" +
	"  draft: [ { outcome: drafted }, { outcome: drafted }, { outcome: drafted } ]\n" +
	"  check: [ { outcome: fail }, { outcome: fail }, { outcome: fail } ]"

func decided(t *testing.T, l *format.Loaded, script string, decide func(d Decision) (Answer, bool, error)) *Result {
	t.Helper()
	return simulated(t, l, script, Options{Decide: decide})
}

func TestDecideEachKind(t *testing.T) {
	t.Run("a turn and an action are asked; stop ends the simulation", func(t *testing.T) {
		var seen []string
		r := decided(t, fixLoop(t), "inputs: { topic: rust }\nstages:\n  draft: [ { outcome: drafted } ]",
			func(d Decision) (Answer, bool, error) {
				seen = append(seen, d.Kind+":"+d.Stage+":"+strconv.Itoa(d.Guard.Count("draft", "drafted")))
				if d.Stage == "check" {
					return Answer{Kind: KindOutcome, Visit: Visit{Outcome: "pass"}}, true, nil
				}
				d.Stop()
				return Answer{Kind: AnswerAction, OK: false}, true, nil
			})
		// The scripted draft turn asks nothing; the check turn and the action do.
		equal(t, "seen", seen, []string{"turn:check:1", "action:publish:1"})
		if !slices.Contains(events(r), "publish:turn_error") {
			t.Errorf("events: %q", events(r))
		}
		equal(t, "reachedEnd", r.ReachedEnd, false)
		equal(t, "problems", r.Problems, []string{"stopped: a decision ended the simulation"})
	})
	t.Run("a turn's attempts, and what the guards read", func(t *testing.T) {
		type asked struct {
			kind, stage    string
			retry, turns   int
			attempts       int
			topic, summary any
		}
		var seen []asked
		r := decided(t, fixLoop(t), "inputs: { topic: rust }", func(d Decision) (Answer, bool, error) {
			topic, _ := d.Guard.Input("topic")
			summary, _ := d.Guard.Field("draft", "summary")
			seen = append(seen, asked{d.Kind, d.Stage, d.RetryIndex, d.TurnsUsed, d.Guard.Attempts(d.Stage), topic, summary})
			if d.StageRunID == "" {
				t.Errorf("no stage run id: %+v", d)
			}
			switch {
			case d.Stage == "draft" && d.RetryIndex == 0:
				return Answer{Kind: KindEnding, Visit: Visit{Ending: "no_result"}}, true, nil
			case d.Stage == "draft":
				fields := format.NewObject()
				fields.Set("summary", "short")
				return Answer{Kind: KindOutcome, Visit: Visit{Outcome: "drafted", Fields: fields}}, true, nil
			}
			return Answer{}, false, nil
		})
		equal(t, "status", r.Status, store.RunCompleted)
		equal(t, "seen", seen, []asked{
			{"turn", "draft", 0, 1, 1, "rust", nil},
			{"turn", "draft", 1, 1, 2, "rust", nil},
			{"turn", "check", 0, 1, 1, "rust", "short"},
			{"action", "publish", 0, 0, 1, "rust", "short"},
		})
		equal(t, "draft endings", len(linesOf(r, "draft", "no_result")), 1)
	})
	t.Run("a gate is resolved as decided", func(t *testing.T) {
		var seen []string
		r := decided(t, fixLoop(t), toReview, func(d Decision) (Answer, bool, error) {
			seen = append(seen, d.Kind+":"+d.Stage)
			if d.Kind == DecisionGate {
				return Answer{Kind: KindResolve, Visit: Visit{Outcome: "approve", After: time.Hour}}, true, nil
			}
			return Answer{}, false, nil
		})
		equal(t, "seen", seen, []string{"gate:review", "action:publish"})
		equal(t, "status", r.Status, store.RunCompleted)
		if !slices.Contains(r.Coverage.Taken, "review.approve") {
			t.Errorf("taken: %q", r.Coverage.Taken)
		}
		equal(t, "elapsed", r.Elapsed, time.Hour)
	})
	t.Run("a gate decided to time out is never answered", func(t *testing.T) {
		r := decided(t, fixLoop(t), toReview, func(d Decision) (Answer, bool, error) {
			if d.Kind == DecisionGate {
				return Answer{Kind: KindEnding, Visit: Visit{Ending: "timeout"}}, true, nil
			}
			return Answer{}, false, nil
		})
		equal(t, "status", r.Status, store.RunFailed)
		if !slices.Contains(r.Coverage.Taken, "review.on_timeout") {
			t.Errorf("taken: %q", r.Coverage.Taken)
		}
	})
	t.Run("a turn decided to time out is left running", func(t *testing.T) {
		r := decided(t, fixLoop(t), "inputs: { topic: rust }", func(d Decision) (Answer, bool, error) {
			if d.Stage == "check" {
				return Answer{Kind: KindEnding, Visit: Visit{Ending: "timeout"}}, true, nil
			}
			return Answer{}, false, nil
		})
		if len(linesOf(r, "check", "timeout")) == 0 {
			t.Errorf("events: %q", events(r))
		}
	})
	t.Run("a check takes the decided outcome", func(t *testing.T) {
		var seen []string
		r := decided(t, hosted(t), "", func(d Decision) (Answer, bool, error) {
			seen = append(seen, d.Kind+":"+d.Stage)
			return Answer{Kind: AnswerCheck, Outcome: "no"}, true, nil
		})
		equal(t, "seen", seen, []string{"check:c"})
		equal(t, "taken", r.Coverage.Taken, []string{"c.no"})
	})
	t.Run("a script entry comes first", func(t *testing.T) {
		r := decided(t, hosted(t), "checks: { demo.ready: [ yes ] }", func(d Decision) (Answer, bool, error) {
			t.Errorf("asked %+v", d)
			return Answer{}, false, nil
		})
		equal(t, "taken", r.Coverage.Taken, []string{"c.yes"})
	})
	t.Run("false keeps the default", func(t *testing.T) {
		for _, c := range []struct {
			l      *format.Loaded
			script string
		}{
			{fixLoop(t), "inputs: { topic: rust }"},
			{fixLoop(t), toReview},
			{hosted(t), ""},
			{polled(t), ""},
		} {
			var asked int
			got := decided(t, c.l, c.script, func(Decision) (Answer, bool, error) {
				asked++
				return Answer{Kind: AnswerCheck}, false, nil
			})
			want := simulated(t, c.l, c.script, Options{})
			equal(t, c.l.Def.ID, got, want)
			if asked == 0 {
				t.Errorf("%s: nothing asked", c.l.Def.ID)
			}
		}
	})
	t.Run("a stage that is not the live stage run's keeps the default unasked", func(t *testing.T) {
		var asked []string
		s := startedSimulation(t, fixLoop(t), "inputs: { topic: rust }", func(d Decision) (Answer, bool, error) {
			asked = append(asked, d.Kind+":"+d.Stage+":"+d.StageRunID)
			return Answer{}, false, nil
		})
		// The run's one live stage run is draft's.
		draft, ok, err := s.liveRow("draft")
		if err != nil || !ok {
			t.Fatalf("draft: %v %v", ok, err)
		}
		for _, stage := range []string{"check", "publish", "nope"} {
			if a, ok, err := s.hostDecision(DecisionCheck, stage); ok || err != nil || a != (Answer{}) {
				t.Errorf("check at %s: %+v %v %v", stage, a, ok, err)
			}
			if holds, err := s.pollDecision(stage); !holds || err != nil {
				t.Errorf("poll at %s: %v %v", stage, holds, err)
			}
		}
		equal(t, "asked", asked, []string(nil))
		// Its own stage is asked, with its stage run.
		if _, _, err := s.hostDecision(DecisionAction, "draft"); err != nil {
			t.Fatal(err)
		}
		equal(t, "asked", asked, []string{"action:draft:" + draft.ID})

		// A run with no live stage run at all.
		s.runID = "r_none"
		if _, ok, err := s.hostDecision(DecisionCheck, "draft"); ok || err != nil {
			t.Errorf("no run: %v %v", ok, err)
		}
		equal(t, "asked", len(asked), 1)
	})
}

// startedSimulation is a simulation of l whose run has started, before its
// first tick: its one live stage run is the start stage's.
func startedSimulation(t *testing.T, l *format.Loaded, script string, decide func(Decision) (Answer, bool, error)) *simulation {
	t.Helper()
	s, err := newSimulation(l, parse(t, l, script), Options{Decide: decide})
	if err != nil {
		t.Fatal(err)
	}
	s.ctx, s.cancel = context.Background(), func(error) {}
	if s.runID, err = s.engine.StartRun(s.ctx, s.def.ID, s.script.Inputs, engine.StartOptions{Actor: Actor}); err != nil {
		t.Fatal(err)
	}
	return s
}

// A poll whose decision keeps the default is asked once per opening too:
// the default is what the later polls of that opening answer.
func TestDecidePollCachesTheDefault(t *testing.T) {
	var asked []string
	s := startedSimulation(t, polled(t), "", func(d Decision) (Answer, bool, error) {
		asked = append(asked, d.Kind+":"+d.StageRunID)
		return Answer{Kind: AnswerPoll, Holds: false}, false, nil
	})
	g, ok, err := s.liveRow("g")
	if err != nil || !ok {
		t.Fatalf("g: %v %v", ok, err)
	}
	for range 3 {
		if holds, err := s.pollDecision("g"); !holds || err != nil {
			t.Fatalf("poll: %v %v", holds, err)
		}
	}
	equal(t, "asked", asked, []string{"poll:" + g.ID})
}

func TestDecidePollHoldsForOpening(t *testing.T) {
	var openings []string
	r := decided(t, polled(t), "", func(d Decision) (Answer, bool, error) {
		if d.Kind != DecisionPoll {
			return Answer{}, false, nil
		}
		openings = append(openings, d.StageRunID)
		// The first opening never sees its fact hold; the second does.
		return Answer{Kind: AnswerPoll, Holds: len(openings) > 1}, true, nil
	})
	if len(openings) != 2 || openings[0] == openings[1] {
		t.Fatalf("asked at %q", openings)
	}
	equal(t, "status", r.Status, store.RunCompleted)
	equal(t, "taken", r.Coverage.Taken, []string{"g.passed", "g.on_timeout", "k.again[0]"})

	// A scripted answer still comes first, poll by poll.
	openings = nil
	r = decided(t, polled(t), "facts: { demo.done: [ false ] }", func(d Decision) (Answer, bool, error) {
		openings = append(openings, d.StageRunID)
		return Answer{Kind: AnswerPoll, Holds: true}, true, nil
	})
	equal(t, "asked", len(openings), 1)
	equal(t, "status", r.Status, store.RunCompleted)
	if r.Elapsed == 0 {
		t.Error("the scripted false poll was not played")
	}
}

func TestDecideWrongKind(t *testing.T) {
	for _, c := range []struct {
		name   string
		l      *format.Loaded
		script string
		kind   string
		answer Answer
		want   string
	}{
		{"a turn", fixLoop(t), "inputs: { topic: rust }", DecisionTurn,
			Answer{Kind: AnswerCheck, Outcome: "pass"}, "decide answered a turn at draft with a check"},
		{"a turn with progress", fixLoop(t), "inputs: { topic: rust }", DecisionTurn,
			Answer{Kind: KindProgress}, "decide answered a turn at draft with a progress"},
		{"a gate with an outcome", fixLoop(t), toReview, DecisionGate,
			Answer{Kind: KindOutcome, Visit: Visit{Outcome: "approve"}}, "decide answered a gate at review with a outcome"},
		{"a gate with an ending other than timeout", fixLoop(t), toReview, DecisionGate,
			Answer{Kind: KindEnding, Visit: Visit{Ending: "no_result"}}, "decide answered a gate at review with a ending"},
		{"a check", hosted(t), "", DecisionCheck,
			Answer{Kind: AnswerAction, OK: true}, "decide answered a check at c with a action"},
		{"an action", fixLoop(t), "inputs: { topic: rust }", DecisionAction,
			Answer{Kind: AnswerCheck}, "decide answered a action at publish with a check"},
		{"a poll", polled(t), "", DecisionPoll,
			Answer{Kind: AnswerCheck}, "decide answered a poll at g with a check"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := Simulate(context.Background(), c.l, parse(t, c.l, c.script), Options{Decide: func(d Decision) (Answer, bool, error) {
				return c.answer, d.Kind == c.kind, nil
			}})
			if err == nil || err.Error() != c.want {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestDecideStop(t *testing.T) {
	t.Run("stopped comes before max_steps", func(t *testing.T) {
		r := simulated(t, fixLoop(t), "inputs: { topic: rust }", Options{MaxSteps: 1, Decide: func(d Decision) (Answer, bool, error) {
			d.Stop()
			return Answer{}, false, nil
		}})
		equal(t, "problems", r.Problems, []string{"stopped: a decision ended the simulation"})
		equal(t, "status", r.Status, store.RunWorking)
	})
	t.Run("a finished run is not stopped", func(t *testing.T) {
		r := decided(t, hosted(t), "", func(d Decision) (Answer, bool, error) {
			d.Stop()
			return Answer{Kind: AnswerCheck, Outcome: "yes"}, true, nil
		})
		if len(r.Problems) != 0 {
			t.Errorf("problems: %q", r.Problems)
		}
		equal(t, "reachedEnd", r.ReachedEnd, true)
	})
	t.Run("the answer of the decision that stops is played, then no tick", func(t *testing.T) {
		r := decided(t, fixLoop(t), "inputs: { topic: rust }", func(d Decision) (Answer, bool, error) {
			d.Stop()
			return Answer{Kind: KindOutcome, Visit: Visit{Outcome: "drafted"}}, true, nil
		})
		equal(t, "status", r.Status, store.RunWorking)
		equal(t, "problems", r.Problems, []string{"stopped: a decision ended the simulation"})
		equal(t, "draft completions", len(linesOf(r, "draft", "stage_completed")), 1)
		equal(t, "check turns", len(linesOf(r, "check", "turn_started")), 0)
	})
}

var errDecide = errors.New("no choice can be built")

func TestDecideError(t *testing.T) {
	fail := func(kind string) func(d Decision) (Answer, bool, error) {
		return func(d Decision) (Answer, bool, error) {
			if d.Kind == kind {
				return Answer{}, false, errDecide
			}
			return Answer{}, false, nil
		}
	}
	for _, c := range []struct {
		name   string
		l      *format.Loaded
		script string
		kind   string
		stage  string
	}{
		{"a turn", fixLoop(t), "inputs: { topic: rust }", DecisionTurn, "draft"},
		{"a gate", fixLoop(t), toReview, DecisionGate, "review"},
		{"a check", hosted(t), "", DecisionCheck, "c"},
		{"an action", fixLoop(t), "inputs: { topic: rust }", DecisionAction, "publish"},
		{"a poll", polled(t), "", DecisionPoll, "g"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, sim, err := simulate(context.Background(), c.l, parse(t, c.l, c.script), Options{Decide: fail(c.kind)})
			if err != errDecide || r != nil { //nolint:errorlint // the error is returned as it is, not wrapped
				t.Fatalf("Simulate = %v, %v", r, err)
			}
			// The host call that asked is abandoned: nothing is recorded for it.
			transitions, _ := recorded(t, sim)
			last := transitions[len(transitions)-1].(*format.Object)
			if event, _ := last.Get("event"); event == "turn_error" || event == "stage_failed" || event == "run_ended" {
				t.Errorf("last transition: %v", event)
			}
		})
	}

	t.Run("a store error in a guard read, once the decision is answered", func(t *testing.T) {
		boom := errors.New("boom")
		for _, c := range []struct {
			name   string
			l      *format.Loaded
			script string
		}{
			{"a turn", fixLoop(t), "inputs: { topic: rust }"},
			{"a check", hosted(t), ""},
		} {
			tap := &tapStore{countErr: boom}
			var reads []int
			_, err := Simulate(context.Background(), c.l, parse(t, c.l, c.script), Options{
				wrapStore: tap.wrap,
				Decide: func(d Decision) (Answer, bool, error) {
					reads = append(reads, d.Guard.Count("draft", "drafted"), d.Guard.Attempts("draft"))
					if _, ok := d.Guard.Input("topic"); ok {
						t.Error("an input after an error was found")
					}
					if _, ok := d.Guard.Field("draft", "summary"); ok {
						t.Error("a field after an error was found")
					}
					return Answer{Kind: AnswerCheck, Outcome: "no"}, true, nil
				},
			})
			if err != boom { //nolint:errorlint // the error is returned as it is, not wrapped
				t.Fatalf("%s: err = %v", c.name, err)
			}
			equal(t, c.name+" reads", reads, []int{0, 0})
			equal(t, c.name+" store counts", tap.counts(), 1)
		}
	})

	t.Run("a store error finding the live stage run", func(t *testing.T) {
		boom := errors.New("boom")
		tap := &tapStore{listErr: boom}
		l := hosted(t)
		_, err := Simulate(context.Background(), l, parse(t, l, ""), Options{
			wrapStore: tap.wrap,
			Decide: func(d Decision) (Answer, bool, error) {
				t.Errorf("asked %+v", d)
				return Answer{}, false, nil
			},
		})
		if err != boom { //nolint:errorlint // the error is returned as it is, not wrapped
			t.Fatalf("err = %v", err)
		}
	})
}

// A host function's decision reads in transactions of its own: the engine
// holds none while it calls one.
func TestDecideGuardReadsDoNotNest(t *testing.T) {
	for _, c := range []struct {
		l      *format.Loaded
		script string
		kinds  []string
	}{
		{fixLoop(t), "inputs: { topic: rust }", []string{"turn", "turn", "action"}},
		{fixLoop(t), toReview, []string{"gate", "action"}},
		{hosted(t), "", []string{"check"}},
		{polled(t), "", []string{"poll"}},
	} {
		tap := &tapStore{}
		var kinds []string
		r := simulated(t, c.l, c.script, Options{wrapStore: tap.wrap, Decide: func(d Decision) (Answer, bool, error) {
			kinds = append(kinds, d.Kind)
			if n := tap.depth.Load(); n != 0 {
				t.Errorf("%s at %s: %d transactions open", d.Kind, d.Stage, n)
			}
			d.Guard.Count("draft", "drafted")
			d.Guard.Count("check", "fail")
			return Answer{}, false, nil
		}})
		equal(t, c.l.Def.ID+" kinds", kinds, c.kinds)
		equal(t, c.l.Def.ID+" reachedEnd", r.ReachedEnd, true)
		// Every read, the decisions' and the engine's own guards', in one
		// transaction and no more.
		depths := tap.countDepths()
		if len(depths) < 2*len(c.kinds) || slices.ContainsFunc(depths, func(n int32) bool { return n != 1 }) {
			t.Errorf("%s: transactions open at each read: %v", c.l.Def.ID, depths)
		}
	}
}

// Decide is never called from two goroutines at once, though the engine
// calls host functions on goroutines of its own.
func TestDecideNotConcurrent(t *testing.T) {
	var inFlight, most atomic.Int32
	var kinds []string // appended without a lock: -race reports two calls at once
	l := fixLoop(t)
	_, err := Simulate(context.Background(), l, parse(t, l, toReview), Options{Decide: func(d Decision) (Answer, bool, error) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		if n > most.Load() {
			most.Store(n)
		}
		kinds = append(kinds, d.Kind)
		time.Sleep(time.Millisecond)
		return Answer{}, false, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "kinds", kinds, []string{"gate", "action"})
	equal(t, "most at once", most.Load(), int32(1))

	// Two goroutines asking at once: the second waits for the first. A
	// barrier holds the first inside Decide until both goroutines are about
	// to ask, so the second is on its way in; then, without the lock, it
	// is inside at once and most reaches 2.
	inFlight.Store(0)
	most.Store(0)
	var started atomic.Int32
	sim, err := newSimulation(l, parse(t, l, "inputs: { topic: rust }"), Options{Decide: func(Decision) (Answer, bool, error) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		if n > most.Load() {
			most.Store(n)
		}
		for deadline := time.Now().Add(5 * time.Second); started.Load() < 2 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		for deadline := time.Now().Add(200 * time.Millisecond); inFlight.Load() < 2 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		if n2 := inFlight.Load(); n2 > most.Load() {
			most.Store(n2)
		}
		return Answer{}, false, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			started.Add(1)
			if _, _, err := sim.callDecide(Decision{}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	equal(t, "most at once, two goroutines", most.Load(), int32(1))
}

// tapStore wraps a simulation's store: it counts the transactions open,
// notes how many were open at each CountOutcome, and fails CountOutcome
// with countErr and the first listing of one run's stage runs with
// listErr.
type tapStore struct {
	store.Store
	depth  atomic.Int32
	mu     sync.Mutex
	depths []int32
	countErr,
	listErr error
}

func (s *tapStore) wrap(st store.Store) store.Store {
	s.Store = st
	return s
}

func (s *tapStore) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return s.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		s.depth.Add(1)
		defer s.depth.Add(-1)
		return fn(ctx, tapTx{Tx: tx, s: s})
	})
}

func (s *tapStore) counts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.depths)
}

func (s *tapStore) countDepths() []int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.depths)
}

type tapTx struct {
	store.Tx
	s *tapStore
}

func (t tapTx) CountOutcome(ctx context.Context, runID, stage, outcome string) (int, error) {
	t.s.mu.Lock()
	t.s.depths = append(t.s.depths, t.s.depth.Load())
	err := t.s.countErr
	t.s.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return t.Tx.CountOutcome(ctx, runID, stage, outcome)
}

func (t tapTx) ListStageRuns(ctx context.Context, f store.StageRunFilter) ([]store.StageRun, error) {
	t.s.mu.Lock()
	err := t.s.listErr
	if f.RunID != "" {
		t.s.listErr = nil
	} else {
		err = nil
	}
	t.s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return t.Tx.ListStageRuns(ctx, f)
}
