package simulate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// tokenSecretBytes is the size of the token secret. Tokens never leave the
// simulation, so a secret of zeros is enough.
const tokenSecretBytes = 32

// simulation is one scripted run. It owns the clock, the harness, the
// registry and the id generator, and hands the same ones to every engine
// it builds, so the engine built after a lost turn never reuses an id.
type simulation struct {
	loaded   *format.Loaded
	def      *format.Definition
	script   *Script
	store    store.Store
	clock    *engine.ManualClock
	harness  *scriptedHarness
	registry *host.Registry
	ids      *idGenerator
	engine   *engine.Engine
	runID    string

	// cursorMu guards cursors: host functions run on the engine's call
	// goroutines.
	cursorMu sync.Mutex
	cursors  map[string]int

	pending    []pending
	turnsTaken int
	gatesTaken map[string]bool
	problems   []string
	notes      []string
	// cancelAt is when the script cancels the run, until the cancel has
	// happened.
	cancelAt *time.Time

	// decide is Options.Decide; decideMu keeps it to one call at a time.
	decide   func(Decision) (Answer, bool, error)
	decideMu sync.Mutex
	// stopped is set once a decision asked to stop.
	stopped atomic.Bool
	// pollMu guards polls: whether a polled fact holds, by stage run, once
	// a decision said so.
	pollMu sync.Mutex
	polls  map[string]bool

	// ctx is the simulation's own, which cancel ends with the first error
	// met inside a host function (failed).
	ctx    context.Context
	cancel context.CancelCauseFunc
	failMu sync.Mutex
	failed error
}

func newSimulation(l *format.Loaded, script *Script, o Options) (*simulation, error) {
	var st store.Store = memstore.New()
	if o.wrapStore != nil {
		st = o.wrapStore(st)
	}
	s := &simulation{
		loaded:     l,
		def:        l.Def,
		script:     script,
		store:      st,
		decide:     o.Decide,
		polls:      map[string]bool{},
		clock:      engine.NewManualClock(Start),
		harness:    &scriptedHarness{Harness: fakeharness.New(), seen: map[string]bool{}},
		ids:        &idGenerator{counts: map[string]uint64{}},
		cursors:    map[string]int{},
		gatesTaken: map[string]bool{},
	}
	if script.Cancel != nil {
		at := Start.Add(*script.Cancel)
		s.cancelAt = &at
	}
	var err error
	if s.registry, err = s.hostFunctions(); err != nil {
		return nil, err
	}
	if s.engine, err = s.newEngine(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *simulation) newEngine() (*engine.Engine, error) {
	return engine.New(engine.Options{
		Store:       s.store,
		Harness:     s.harness,
		Registry:    s.registry,
		Definitions: definitions{s.loaded},
		Clock:       s.clock,
		TokenSecret: make([]byte, tokenSecretBytes),
		Concurrency: 1,
		NewID:       s.ids.next,
	})
}

// definitions offers the one definition simulated.
type definitions struct{ l *format.Loaded }

func (d definitions) Current(id string) (*format.Loaded, bool) {
	return d.l, id == d.l.Def.ID
}

// scriptedHarness is the fake harness, noting each turn it starts for the
// first time.
type scriptedHarness struct {
	*fakeharness.Harness
	mu    sync.Mutex
	seen  map[string]bool
	turns []newTurn
}

type newTurn struct{ runID, message string }

// StartTurn starts the turn and notes it, unless it is a resend under a
// key the harness knows.
func (h *scriptedHarness) StartTurn(ctx context.Context, p adapter.StartTurn) (string, error) {
	runID, err := h.Harness.StartTurn(ctx, p)
	if err != nil {
		return runID, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.seen[runID] {
		h.seen[runID] = true
		h.turns = append(h.turns, newTurn{runID: runID, message: p.Message})
	}
	return runID, nil
}

func (h *scriptedHarness) newTurns() []newTurn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]newTurn(nil), h.turns...)
}

// idGenerator hands out ids <prefix>_<n>, n a counter per prefix written as
// 12 zero-padded Crockford base-32 digits.
type idGenerator struct {
	mu     sync.Mutex
	counts map[string]uint64
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func (g *idGenerator) next(prefix string) string {
	g.mu.Lock()
	g.counts[prefix]++
	n := g.counts[prefix]
	g.mu.Unlock()
	var digits [12]byte
	for i := len(digits) - 1; i >= 0; i-- {
		digits[i] = crockford[n%32]
		n /= 32
	}
	return prefix + "_" + string(digits[:])
}

// hostFunctions registers a check, an action and a fact for every name the
// definition calls, answering from the script, then from Decide, then by
// default: the stage's first outcome, success, a fact that holds.
func (s *simulation) hostFunctions() (*host.Registry, error) {
	r := host.NewRegistry()
	seen := map[string]bool{}
	for _, stage := range s.def.Stages.All() {
		var err error
		switch st := stage.(type) {
		case *format.CheckStage:
			if name := st.Check; !seen["check:"+name] {
				seen["check:"+name] = true
				err = r.RegisterCheck(name, func(_ context.Context, sc host.StageCtx) (string, error) {
					if outcome, ok := nextOf(s, "check:"+name, entries(s.script.Checks, name)); ok {
						return outcome, nil
					}
					a, decided, err := s.hostDecision(DecisionCheck, sc.Stage)
					if err != nil {
						return "", err
					}
					if decided {
						return a.Outcome, nil
					}
					if c, ok := stageAs[*format.CheckStage](s.def, sc.Stage); ok && c.Outcomes.Len() > 0 {
						return c.Outcomes.Keys()[0], nil
					}
					return "", nil
				})
			}
		case *format.ActionStage:
			if name := st.Action; !seen["action:"+name] {
				seen["action:"+name] = true
				err = r.RegisterAction(name, func(_ context.Context, sc host.StageCtx, _ string) error {
					succeeds, ok := nextOf(s, "action:"+name, entries(s.script.Actions, name))
					if !ok {
						a, decided, err := s.hostDecision(DecisionAction, sc.Stage)
						if err != nil {
							return err
						}
						succeeds = !decided || a.OK
					}
					if !succeeds {
						return errors.New("action " + name + " failed")
					}
					return nil
				})
			}
		case *format.GateStage:
			if st.Poll == nil {
				continue
			}
			if name := st.Poll.Fact; !seen["fact:"+name] {
				seen["fact:"+name] = true
				err = r.RegisterFact(name, func(_ context.Context, sc host.StageCtx) (bool, error) {
					if holds, ok := nextOf(s, "fact:"+name, entries(s.script.Facts, name)); ok {
						return holds, nil
					}
					return s.pollDecision(sc.Stage)
				})
			}
		}
		if err != nil {
			return nil, err
		}
	}
	return r, nil
}

// nextOf is the next unused entry of a scripted list, and false once it
// runs out.
func nextOf[T any](s *simulation, key string, list []T) (T, bool) {
	s.cursorMu.Lock()
	defer s.cursorMu.Unlock()
	i := s.cursors[key]
	s.cursors[key] = i + 1
	if i < len(list) {
		return list[i], true
	}
	var zero T
	return zero, false
}

// entries is the list m holds under k; nil when m is nil or has none.
func entries[T any](m *format.Map[[]T], k string) []T {
	if m == nil {
		return nil
	}
	v, _ := m.Get(k)
	return v
}

func stageAs[T format.Stage](def *format.Definition, id string) (T, bool) {
	stage, _ := def.Stages.Get(id)
	t, ok := stage.(T)
	return t, ok
}

// visit is an entry as the simulation plays it: fields holds the
// completion's fields, the script's or a default's minimal value.
type visit struct {
	Visit
	fields any
}

// visitOf is the next visit of the stage run row, which take holds:
// scripted, decided, or the default (the first outcome, at once, with the
// smallest fields its schema accepts).
func (s *simulation) visitOf(ctx context.Context, row store.StageRun) (visit, error) {
	stage := row.Stage
	if v, ok := nextOf(s, "stage:"+stage, entries(s.script.Stages, stage)); ok {
		if v.Fields == nil {
			v.Fields = format.NewObject()
		}
		return visit{Visit: v, fields: v.Fields}, nil
	}
	gate, isGate := stageAs[*format.GateStage](s.def, stage)
	if s.decide != nil {
		kind := DecisionTurn
		if isGate {
			kind = DecisionGate
		}
		a, decided, err := s.ask(kind, row)
		if err != nil {
			return visit{}, err
		}
		if decided {
			v := a.Visit
			v.Kind = a.Kind
			if v.Fields == nil {
				v.Fields = format.NewObject()
			}
			return visit{Visit: v, fields: v.Fields}, nil
		}
	}
	if isGate {
		var first string
		if keys := gate.Outcomes.Keys(); len(keys) > 0 {
			first = keys[0]
		}
		return visit{Visit: Visit{Kind: KindResolve, Outcome: first}}, nil
	}
	v := visit{Visit: Visit{Kind: KindOutcome}, fields: format.NewObject()}
	agent, ok := stageAs[*format.AgentStage](s.def, stage)
	if !ok || agent.Outcomes.Len() == 0 {
		return v, nil
	}
	v.Outcome = agent.Outcomes.Keys()[0]
	outcome, _ := agent.Outcomes.Get(v.Outcome)
	if outcome.Fields != nil {
		fields, err := minimalFields(ctx, outcome.Fields)
		if err != nil {
			return visit{}, errors.New(stage + ":" + v.Outcome + ": " + err.Error())
		}
		v.fields = fields
	}
	return v, nil
}

// hostDecision asks Decide how a check or an action of stage goes, when
// the stage is the one of the run's live stage run; false keeps the
// default. Its error has ended the simulation, and the host function
// returns it, so the engine abandons the call.
func (s *simulation) hostDecision(kind, stage string) (Answer, bool, error) {
	if s.decide == nil {
		return Answer{}, false, nil
	}
	row, ok, err := s.liveRow(stage)
	if err != nil || !ok {
		return Answer{}, false, s.fail(err)
	}
	a, decided, err := s.ask(kind, row)
	return a, decided, s.fail(err)
}

// pollDecision is whether the fact a polling gate of stage polls holds,
// once the script has no entry left: what Decide answered at the first
// poll of the gate's opening, for every poll of that opening, else true.
func (s *simulation) pollDecision(stage string) (bool, error) {
	if s.decide == nil {
		return true, nil
	}
	row, ok, err := s.liveRow(stage)
	if err != nil || !ok {
		return true, s.fail(err)
	}
	s.pollMu.Lock()
	holds, cached := s.polls[row.ID]
	s.pollMu.Unlock()
	if cached {
		return holds, nil
	}
	a, decided, err := s.ask(DecisionPoll, row)
	if err != nil {
		return true, s.fail(err)
	}
	holds = !decided || a.Holds
	s.pollMu.Lock()
	s.polls[row.ID] = holds
	s.pollMu.Unlock()
	return holds, nil
}

// liveRow is the run's live stage run of stage, if any.
func (s *simulation) liveRow(stage string) (store.StageRun, bool, error) {
	var rows []store.StageRun
	err := s.read(s.ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		rows, err = tx.ListStageRuns(ctx, store.StageRunFilter{RunID: s.runID, States: live, Limit: unbounded})
		return err
	})
	if err != nil {
		return store.StageRun{}, false, err
	}
	i := slices.IndexFunc(rows, func(r store.StageRun) bool { return r.Stage == stage })
	if i < 0 {
		return store.StageRun{}, false, nil
	}
	return rows[i], true, nil
}

// ask offers Decide the decision of kind at the stage run row. False keeps
// the default. Its error is Decide's, a guard read's once Decide has
// answered, or an answer of a kind the decision does not take.
func (s *simulation) ask(kind string, row store.StageRun) (Answer, bool, error) {
	view := &guardView{s: s, runID: row.RunID}
	d := Decision{
		Kind:       kind,
		Stage:      row.Stage,
		StageRunID: row.ID,
		RetryIndex: row.RetryIndex,
		TurnsUsed:  row.TurnsUsed,
		Guard:      view,
		Stop:       func() { s.stopped.Store(true) },
	}
	a, decided, err := s.callDecide(d)
	if err != nil {
		return Answer{}, false, err
	}
	if err := view.Err(); err != nil {
		return Answer{}, false, err
	}
	if !decided {
		return Answer{}, false, nil
	}
	if !fits(kind, a) {
		return Answer{}, false, fmt.Errorf("decide answered a %s at %s with a %s", kind, row.Stage, a.Kind)
	}
	return a, true, nil
}

func (s *simulation) callDecide(d Decision) (Answer, bool, error) {
	s.decideMu.Lock()
	defer s.decideMu.Unlock()
	return s.decide(d)
}

// fits reports whether an answer is of a kind the decision takes.
func fits(kind string, a Answer) bool {
	switch kind {
	case DecisionTurn:
		return a.Kind == KindOutcome || a.Kind == KindEnding
	case DecisionGate:
		return a.Kind == KindResolve || a.Kind == KindEnding && a.Visit.Ending == "timeout"
	}
	return a.Kind == kind
}

// fail ends the simulation with err, the first one met inside a host
// function, and returns err; nil does nothing.
func (s *simulation) fail(err error) error {
	if err == nil {
		return nil
	}
	s.failMu.Lock()
	if s.failed == nil {
		s.failed = err
	}
	s.failMu.Unlock()
	s.cancel(err)
	return err
}

func (s *simulation) failure() error {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	return s.failed
}

// guardView is the run as its guards read it, each read in a transaction
// of its own on the simulation's store. The first error is kept, and the
// reads after it find nothing.
type guardView struct {
	s     *simulation
	runID string
	mu    sync.Mutex
	err   error
}

// read runs fn over the run's guard reader in a transaction of its own,
// and reports whether it read without an error.
func (v *guardView) read(fn func(g *engine.GuardReader)) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.err != nil {
		return false
	}
	v.err = v.s.read(v.s.ctx, func(ctx context.Context, tx store.Tx) error {
		g, err := engine.GuardContext(ctx, tx, v.runID)
		if err != nil {
			return err
		}
		fn(g)
		return g.Err()
	})
	return v.err == nil
}

// Err is the first error a read met, or nil.
func (v *guardView) Err() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.err
}

func (v *guardView) Count(stage, outcome string) int {
	var n int
	if !v.read(func(g *engine.GuardReader) { n = g.Count(stage, outcome) }) {
		return 0
	}
	return n
}

func (v *guardView) Attempts(stage string) int {
	var n int
	if !v.read(func(g *engine.GuardReader) { n = g.Attempts(stage) }) {
		return 0
	}
	return n
}

func (v *guardView) Field(stage, path string) (any, bool) {
	var val any
	var ok bool
	if !v.read(func(g *engine.GuardReader) { val, ok = g.Field(stage, path) }) {
		return nil, false
	}
	return val, ok
}

// handoffs is how many hand-offs the run has made and the stage $resume
// leads to now (see engine.Handoffs); zero and "" once a read has failed.
func (v *guardView) handoffs(supervisor string) (int, string) {
	var (
		n      int
		resume string
	)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.err == nil {
		v.err = v.s.read(v.s.ctx, func(ctx context.Context, tx store.Tx) error {
			var err error
			n, resume, err = engine.Handoffs(ctx, tx, v.runID, supervisor)
			return err
		})
	}
	return n, resume
}

func (v *guardView) Input(path string) (any, bool) {
	var val any
	var ok bool
	if !v.read(func(g *engine.GuardReader) { val, ok = g.Input(path) }) {
		return nil, false
	}
	return val, ok
}

// answer ends a turn as its entry says, or has it ask its question.
func (s *simulation) answer(ctx context.Context, p pending) error {
	ended := adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK}
	switch v := p.visit; v.Kind {
	case KindAsks:
		s.harness.SetOutcome(p.adapterRunID, adapter.RunOutcome{State: adapter.StateInputRequired, Question: v.Question})
		if v.Answer != nil {
			a := p
			a.dueAt, a.answering = s.clock.Now().Add(v.Answer.After), true
			s.pending = append(s.pending, a)
		}
		return nil
	case KindProgress:
		r, err := s.engine.Progress(ctx, engine.ProgressParams{Token: p.token, Note: v.Note})
		if err != nil {
			return err
		}
		if !r.OK {
			s.problems = append(s.problems, "progress_refused: "+p.stage+": "+r.Error)
		}
	case KindOutcome:
		fields, err := format.EncodeJSON(p.visit.fields)
		if err != nil {
			return err
		}
		r, err := s.engine.Complete(ctx, engine.CompleteParams{Token: p.token, Outcome: v.Outcome, Fields: fields})
		if err != nil {
			return err
		}
		if !r.OK {
			s.problems = append(s.problems, "completion_refused: "+p.stage+": "+r.Error)
		}
	default:
		switch v.Ending {
		case "turn_error":
			ended = adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError, Error: "the simulated turn failed"}
		case "usage_limited":
			text := "You've hit your usage limit"
			if v.Resets != nil {
				text += " · resets " + s.clock.Now().Add(*v.Resets).UTC().Format("2006-01-02T15:04:05.000Z")
			}
			ended = adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError, Error: text}
		case "lost":
			// The harness reports the turn as cut by its own restart, and
			// the engine restarts: only the start-up reconciliation
			// settles a turn as lost.
			s.harness.SetOutcome(p.adapterRunID, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingLost})
			e, err := s.newEngine()
			if err != nil {
				return err
			}
			s.engine = e
			return e.Reconcile(ctx)
		}
	}
	s.harness.SetOutcome(p.adapterRunID, ended)
	return nil
}

// answerQuestion answers the question the turn of p waits on, with the
// actor the simulator, and gives the turn the stage's next entry.
func (s *simulation) answerQuestion(ctx context.Context, p pending) error {
	if err := s.engine.AnswerTurn(ctx, engine.TurnAnswer{StageRunID: p.stageRunID, Text: p.visit.Answer.Text, By: Actor}); err != nil {
		return err
	}
	var row store.StageRun
	var ok bool
	if err := s.read(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		row, ok, err = tx.StageRun(ctx, p.stageRunID)
		return err
	}); err != nil || !ok {
		return err
	}
	return s.nextEntry(ctx, row, p.adapterRunID, p.token, s.clock.Now())
}
