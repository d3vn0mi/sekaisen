package simulate

import (
	"context"
	"errors"
	"sync"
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
}

func newSimulation(l *format.Loaded, script *Script) (*simulation, error) {
	s := &simulation{
		loaded:     l,
		def:        l.Def,
		script:     script,
		store:      memstore.New(),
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
// definition calls, answering from the script, then by default: the
// stage's first outcome, success, a fact that holds.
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
					if c, ok := stageAs[*format.CheckStage](s.def, sc.Stage); ok && c.Outcomes.Len() > 0 {
						return c.Outcomes.Keys()[0], nil
					}
					return "", nil
				})
			}
		case *format.ActionStage:
			if name := st.Action; !seen["action:"+name] {
				seen["action:"+name] = true
				err = r.RegisterAction(name, func(context.Context, host.StageCtx, string) error {
					if succeeds, ok := nextOf(s, "action:"+name, entries(s.script.Actions, name)); ok && !succeeds {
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
				err = r.RegisterFact(name, func(context.Context, host.StageCtx) (bool, error) {
					if holds, ok := nextOf(s, "fact:"+name, entries(s.script.Facts, name)); ok {
						return holds, nil
					}
					return true, nil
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

// visitOf is the stage's next visit: scripted, or the default (the first
// outcome, at once, with the smallest fields its schema accepts).
func (s *simulation) visitOf(ctx context.Context, stage string) (visit, error) {
	if v, ok := nextOf(s, "stage:"+stage, entries(s.script.Stages, stage)); ok {
		if v.Fields == nil {
			v.Fields = format.NewObject()
		}
		return visit{Visit: v, fields: v.Fields}, nil
	}
	if gate, ok := stageAs[*format.GateStage](s.def, stage); ok {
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

// answer ends a turn as its entry says.
func (s *simulation) answer(ctx context.Context, p pending) error {
	ended := adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK}
	switch v := p.visit; v.Kind {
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
