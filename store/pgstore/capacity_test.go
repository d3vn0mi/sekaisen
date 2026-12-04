package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
	"github.com/d3vn0mi/sekaisen/scheduler"
	"github.com/d3vn0mi/sekaisen/store"
)

// capacityPipeline has an agent stage on a project-scoped session, which
// every run of the test shares, then an agent stage on a session of the
// run's own.
const capacityPipeline = "testdata/capacity/pipeline.yaml"

// capacityCallTimeout bounds each harness call of the capacity test's
// engines, so a lease lasts three of them.
const capacityCallTimeout = 500 * time.Millisecond

var (
	capacityAgents   = map[string]string{"draft": "drafter", "publish": "publisher"}
	capacityOutcomes = map[string]string{"draft": "drafted", "publish": "published"}
)

// abandonedReport is the start of what an engine reports of a harness
// call that ignores its ctx, once that call has outlived twice its call
// timeout.
const abandonedReport = "startTurn did not return "

// liveTurns is the harness the engines of the capacity test share, as each
// engine reaches it through an engineHarness. It records the turns live
// at the harness and the high-water marks, per session and in all. A turn
// is live from the StartTurn call that started it, the first to succeed
// for its turn key, until its run ends at the harness or is aborted; that
// is what the lanes bound. In its session it is live until the agent
// completes it, which frees the session slot at once while the turn may
// still run: the driver ends it there just before the completion, and ends
// the run at the harness only afterwards. A StartTurn for a key already
// started gets the same turn back and starts nothing, as a real harness
// deduplicates it, so only distinct keys count as live.
//
// It also injects the faults of the test: answered start failures from
// given call numbers on, and one call that ignores its ctx and returns only
// once the same turn key is sent again.
type liveTurns struct {
	*fakeharness.Harness
	// done is closed when the test ends, so no injected block outlives it.
	done     chan struct{}
	doneOnce sync.Once

	mu sync.Mutex
	// calls counts every StartTurn call, byKey those under each turn key.
	calls int
	byKey map[string]int
	// extra is the calls under each key the injected faults account for:
	// one per failed start, one for the abandoned call, one for the
	// stalled holder's call.
	extra map[string]int
	// turns is the turn each key started; sessions the session of each.
	turns    map[string]string
	sessions map[string]string
	// live are the turns live now; inSession counts those live in their
	// session, which are the ones in sessionLive.
	live        map[string]bool
	sessionLive map[string]bool
	inSession   map[string]int
	maxSession  int
	maxAll      int
	// perEngine counts the turns each engine started, callsBy the
	// StartTurn calls each made, whatever became of them.
	perEngine []int
	callsBy   []int
	// waiters are released by the next StartTurn call under their key.
	waiters map[string][]chan struct{}

	// failAt are the call numbers from which the next start fails, one
	// each; failed counts the failures injected.
	failAt []int
	failed int
	// abandonAt is the call number from which one call is abandoned;
	// abandoned is its key, and abandonedBack is set once it returned.
	abandonAt     int
	abandoned     string
	abandonedBack bool
	// stalled is the key whose holder a stallStore held past its lease.
	stalled string
}

func newLiveTurns(h *fakeharness.Harness, engines int) *liveTurns {
	return &liveTurns{
		Harness:     h,
		done:        make(chan struct{}),
		byKey:       map[string]int{},
		extra:       map[string]int{},
		turns:       map[string]string{},
		sessions:    map[string]string{},
		live:        map[string]bool{},
		sessionLive: map[string]bool{},
		inSession:   map[string]int{},
		perEngine:   make([]int, engines),
		callsBy:     make([]int, engines),
		waiters:     map[string][]chan struct{}{},
		failAt:      []int{3, 20, 33},
		abandonAt:   6,
	}
}

// peak is the most turns ever live at once.
func (l *liveTurns) peak() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.maxAll
}

// finish releases every injected block.
func (l *liveTurns) finish() { l.doneOnce.Do(func() { close(l.done) }) }

// waitLocked is a channel closed by the next StartTurn call under key.
func (l *liveTurns) waitLocked(key string) chan struct{} {
	ch := make(chan struct{})
	l.waiters[key] = append(l.waiters[key], ch)
	return ch
}

var errBusy = errors.New("the harness is busy")

// start is StartTurn as engine sends it.
func (l *liveTurns) start(ctx context.Context, engine int, p adapter.StartTurn) (string, error) {
	key := p.IdempotencyKey
	l.mu.Lock()
	l.calls++
	l.callsBy[engine]++
	l.byKey[key]++
	for _, w := range l.waiters[key] {
		close(w)
	}
	delete(l.waiters, key)
	// A key the abandoned call or the stall is about takes no other fault,
	// so every call those make is answered.
	var fail, abandon bool
	switch {
	case key == l.abandoned || key == l.stalled:
	case len(l.failAt) > 0 && l.calls >= l.failAt[0]:
		l.failAt = l.failAt[1:]
		l.failed++
		l.extra[key]++
		fail = true
	case l.abandoned == "" && l.calls >= l.abandonAt:
		l.abandoned = key
		l.extra[key]++
		abandon = true
	}
	var back chan struct{}
	if abandon {
		back = l.waitLocked(key)
	}
	l.mu.Unlock()

	if fail {
		return "", errBusy
	}
	if abandon {
		// The call ignores its ctx: the engine stops waiting at its call
		// timeout, keeps its lease until it lapses, and the call goes on
		// until the reservation is sent again, then starts the turn.
		select {
		case <-back:
		case <-l.done:
			return "", errors.New("the test ended")
		}
		l.mu.Lock()
		l.abandonedBack = true
		l.mu.Unlock()
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	id, err := l.StartTurn(ctx, p) // the fake's own
	if err != nil {
		return id, err
	}
	if _, ok := l.turns[key]; !ok {
		l.turns[key] = id
		l.sessions[id] = p.SessionKey
		l.perEngine[engine]++
		l.add(id)
	}
	return id, nil
}

// add makes the new turn id live, in its session too, and raises the
// marks.
func (l *liveTurns) add(id string) {
	l.live[id] = true
	l.maxAll = max(l.maxAll, len(l.live))
	l.addToSession(id)
}

func (l *liveTurns) addToSession(id string) {
	if !l.live[id] || l.sessionLive[id] {
		return
	}
	s := l.sessions[id]
	l.sessionLive[id] = true
	l.inSession[s]++
	l.maxSession = max(l.maxSession, l.inSession[s])
}

func (l *liveTurns) leaveSession(id string) {
	if l.sessionLive[id] {
		delete(l.sessionLive, id)
		l.inSession[l.sessions[id]]--
	}
}

// completing takes the turn id out of its session, for a completion.
func (l *liveTurns) completing(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.leaveSession(id)
}

// refused puts the turn id back in its session, for a completion that was
// refused.
func (l *liveTurns) refused(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.addToSession(id)
}

// end ends the turn id at the harness.
func (l *liveTurns) end(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.leaveSession(id)
	delete(l.live, id)
}

// AbortTurn ends a turn the harness aborted.
func (l *liveTurns) AbortTurn(ctx context.Context, id string) (bool, error) {
	ok, err := l.Harness.AbortTurn(ctx, id)
	if err == nil && ok {
		l.end(id)
	}
	return ok, err
}

// stall is the turn key a stallStore holds its engine on: it waits for
// the next StartTurn call under key, from another engine.
func (l *liveTurns) stall(key string) chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stalled = key
	l.extra[key]++
	return l.waitLocked(key)
}

// engineHarness is the shared harness as one engine reaches it.
type engineHarness struct {
	*liveTurns
	engine int
}

func (e *engineHarness) StartTurn(ctx context.Context, p adapter.StartTurn) (string, error) {
	return e.start(ctx, e.engine, p)
}

// stallFault is the fault of a holder stalled past its lease, which every
// engine's stallStore may inject. Once armed, the first transaction of any
// engine that renews a reservation's lease without the dispatch lock, which
// is the recheck just before a harness call, holds that engine after the
// commit and before the call until another engine sends the same turn key:
// by then the lease has lapsed and that engine took the reservation over.
// Which engine reserves a turn is a tick race, so the fault is armed on all
// of them: armed on one engine only, it would wait for that engine to win a
// reservation after the arming, which it may never do.
type stallFault struct {
	turns *liveTurns
	armed atomic.Bool
	// engine is the engine held, -1 until one is; taken is set when another
	// engine sent the key meanwhile.
	engine atomic.Int64
	taken  atomic.Bool
}

func newStallFault(turns *liveTurns) *stallFault {
	s := &stallFault{turns: turns}
	s.engine.Store(-1)
	return s
}

// stallStore is one engine's store, through which the stall holds it.
type stallStore struct {
	store.Store
	stall  *stallFault
	engine int
}

func (s *stallStore) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	var renewed string
	err := s.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		st := &stallTx{Tx: tx, read: map[string]time.Time{}}
		err := fn(ctx, st)
		renewed = st.renewed
		return err
	})
	if err != nil || renewed == "" || !s.stall.armed.CompareAndSwap(true, false) {
		return err
	}
	s.stall.engine.Store(int64(s.engine))
	select {
	case <-s.stall.turns.stall(renewed):
		s.stall.taken.Store(true)
	case <-ctx.Done():
	case <-s.stall.turns.done:
	}
	return err
}

// stallTx notes the turn key of a reservation whose lease it renews
// without the dispatch lock.
type stallTx struct {
	store.Tx
	locked bool
	// read is each stage run's lease as the transaction read it.
	read    map[string]time.Time
	renewed string
}

func (t *stallTx) LockDispatch(ctx context.Context) error {
	t.locked = true
	return t.Tx.LockDispatch(ctx)
}

func (t *stallTx) StageRun(ctx context.Context, id string) (store.StageRun, bool, error) {
	sr, ok, err := t.Tx.StageRun(ctx, id)
	if err == nil && ok {
		t.read[id] = sr.ReservedUntil
	}
	return sr, ok, err
}

func (t *stallTx) UpdateStageRun(ctx context.Context, sr *store.StageRun) (bool, error) {
	was, read := t.read[sr.ID]
	ok, err := t.Tx.UpdateStageRun(ctx, sr)
	if err == nil && ok && read && !t.locked && sr.State == store.StateSubmitted && sr.DispatchSeq > 0 &&
		sr.AdapterRunID == "" && sr.WaitReason == "" && !sr.ReservedUntil.IsZero() && !sr.ReservedUntil.Equal(was) {
		t.renewed = token.TurnKey(sr.IdempotencyKey, sr.DispatchSeq)
	}
	return ok, err
}

// passStore is one engine's store, counting the transactions that take
// the dispatch lock: each is one agent pass of that engine.
type passStore struct {
	store.Store
	passes *atomic.Int64
}

func (s *passStore) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return s.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		return fn(ctx, &passTx{Tx: tx, passes: s.passes})
	})
}

type passTx struct {
	store.Tx
	passes *atomic.Int64
}

func (t *passTx) LockDispatch(ctx context.Context) error {
	t.passes.Add(1)
	return t.Tx.LockDispatch(ctx)
}

// capacityRig is engines on one schema, each on a pool of its own, sharing
// one harness and one token secret, with the scheduler's default rules and
// two lanes. Each engine's store is a passStore and a stallStore, the
// stallStores sharing one stall.
type capacityRig struct {
	def     *format.Loaded
	secret  []byte
	h       *fakeharness.Harness
	turns   *liveTurns
	stores  []store.Store
	engines []*engine.Engine
	passes  []*atomic.Int64
	stall   *stallFault
	errs    *reports
	wake    chan struct{}
	runs    []string

	// What the driver saw of the limits it wrote: a paused stage run
	// under the one lifted by the clock, and under the one cleared.
	pausedByClock, pausedCleared bool
}

func newCapacityRig(t *testing.T, engines int) *capacityRig {
	t.Helper()
	def, err := format.Load(capacityPipeline)
	if err != nil || len(def.Problems) > 0 {
		t.Fatalf("load %s: %v %q", capacityPipeline, err, def.Problems)
	}
	sched, err := scheduler.New(scheduler.Options{WIP: map[string]int{"drafter": 1}})
	if err != nil {
		t.Fatal(err)
	}
	schema := newSchema(t)
	r := &capacityRig{
		def:    def,
		secret: []byte(strings.Repeat("c", token.MinSecretBytes)),
		h:      fakeharness.New(),
		errs:   &reports{},
		wake:   make(chan struct{}, 1),
	}
	r.h.SetCapabilities(adapter.Capabilities{TurnCap: 10 * time.Minute, MaxConcurrent: 2, CanAbort: true})
	r.turns = newLiveTurns(r.h, engines)
	t.Cleanup(r.turns.finish)
	r.stall = newStallFault(r.turns)
	for i := range engines {
		pool, err := pgxpool.NewWithConfig(context.Background(), pgPool(t).Config())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		passes := new(atomic.Int64)
		r.passes = append(r.passes, passes)
		st := &stallStore{Store: &passStore{Store: openOn(t, pool, schema, harnessA), passes: passes}, stall: r.stall, engine: i}
		e, err := engine.New(engine.Options{
			Store: st, Harness: &engineHarness{liveTurns: r.turns, engine: i}, Definitions: oneDefinition{def},
			TickInterval: 20 * time.Millisecond, CallTimeout: capacityCallTimeout, Scheduler: sched,
			TokenSecret: r.secret, OnError: r.errs.add,
		})
		if err != nil {
			t.Fatal(err)
		}
		e.Subscribe(func(engine.Event) {
			select {
			case r.wake <- struct{}{}:
			default:
			}
		})
		r.stores = append(r.stores, st)
		r.engines = append(r.engines, e)
	}
	return r
}

// limit writes a usage limit on the provider every stage run of the
// pipeline may run on, until until, or clears it when until is zero.
func (r *capacityRig) limit(ctx context.Context, until time.Time) error {
	return r.stores[0].InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		if until.IsZero() {
			return tx.ClearLimit(ctx, "provider", "included")
		}
		return tx.PutLimit(ctx, store.Limit{
			Scope: "provider", Key: "included", PausedUntil: until, Reason: "usage limit", SetAt: time.Now().UTC(),
		})
	})
}

// drive starts n runs, spread over the engines, and completes each agent
// stage run with a turn, as its agent would, on the engines in turn, until
// every run has ended and no turn is still watched. Along the way it arms
// the stall, writes a limit the clock lifts, and writes another limit that
// it clears once it has seen a stage run paused by it.
func (r *capacityRig) drive(ctx context.Context, n int) error {
	for i := range n {
		id, err := r.engines[i%len(r.engines)].StartRun(ctx, "capacity",
			map[string]any{"project": "p", "topic": "capacity " + strconv.Itoa(i)}, engine.StartOptions{})
		if err != nil {
			return fmt.Errorf("start run %d: %w", i, err)
		}
		r.runs = append(r.runs, id)
	}
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	handled := map[string]bool{}
	completions, next := 0, 0
	// ending are the turns completed in the last round, whose runs end at
	// the harness at the start of this one, as an agent's turn ends after
	// its completion.
	var ending []string
	var stalling, byClock, cleared bool
	var held time.Time
	for {
		for _, id := range ending {
			r.h.SetOutcome(id, adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingOK})
			r.turns.end(id)
		}
		ending = nil
		if completions >= 8 && !stalling {
			r.stall.armed.Store(true)
			stalling = true
		}
		if completions >= 14 && !byClock {
			if err := r.limit(ctx, time.Now().Add(600*time.Millisecond)); err != nil {
				return err
			}
			byClock = true
		}
		if completions >= 24 && held.IsZero() {
			held = time.Now()
			if err := r.limit(ctx, held.Add(time.Hour)); err != nil {
				return err
			}
		}
		if r.pausedCleared && !cleared {
			if err := r.limit(ctx, time.Time{}); err != nil {
				return err
			}
			cleared = true
		}
		// After the first completion, nothing is completed until two turns
		// have been live at once: the completed draft freed the project
		// session and its run's publish is due, so two turns can be
		// dispatched, and the lanes fill whatever the timing.
		holding := completions > 0 && r.turns.peak() < 2
		ended := 0
		for _, id := range r.runs {
			v, err := r.engines[0].Status(ctx, id)
			if err != nil {
				return fmt.Errorf("status of %s: %w", id, err)
			}
			if v.Run.Status != store.RunWorking {
				ended++
				continue
			}
			sr := v.Live
			if sr == nil {
				continue
			}
			if strings.HasPrefix(sr.WaitReason, "paused:") {
				switch {
				case !held.IsZero() && !cleared:
					r.pausedCleared = true
				case byClock && held.IsZero():
					r.pausedByClock = true
				}
			}
			if sr.State != store.StateWorking || sr.AdapterRunID == "" || handled[sr.ID] || holding {
				continue
			}
			e := r.engines[next%len(r.engines)]
			r.turns.completing(sr.AdapterRunID)
			res, err := e.Complete(ctx, engine.CompleteParams{
				Token:       token.Derive(r.secret, sr.IdempotencyKey),
				Outcome:     capacityOutcomes[sr.Stage],
				CallerAgent: capacityAgents[sr.Stage],
			})
			switch {
			case err != nil:
				return fmt.Errorf("complete %s: %w", sr.ID, err)
			case res.OK:
				ending = append(ending, sr.AdapterRunID)
				handled[sr.ID] = true
				completions++
				next++
			case res.Error == "the stage changed meanwhile; call again":
				r.turns.refused(sr.AdapterRunID)
			default:
				return fmt.Errorf("complete %s refused: %s", sr.ID, res.Error)
			}
		}
		if ended == len(r.runs) {
			var watched []store.StageRun
			if err := r.stores[0].InTx(ctx, func(ctx context.Context, tx store.Tx) error {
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
		case <-r.wake:
		case <-poll.C:
		}
	}
}

// Three engines on one schema, sharing one harness and one token secret,
// with a work limit of 1 for the agent whose stage every run shares one
// session for, and two lanes, run 20 runs of two agent stages while all
// three tick. Faults are injected meanwhile: start failures the harness
// answers, a start call that ignores its ctx and outlives the call timeout,
// a usage limit the clock lifts and one that is cleared, and a holder held
// between its lease renewal and its call until its lease lapsed and
// another engine sent the turn. At no moment does the harness hold two
// live turns of one session or more than two in all; every run completes;
// each attempt has one turn, started under its own key once, and every
// call beyond the first under a key is one the faults account for; every
// engine ran agent passes; and nothing is reported but the abandoned call.
func TestCapacityAcrossEngines(t *testing.T) {
	const runs = 20
	r := newCapacityRig(t, 3)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	runCtx, stop := context.WithCancel(ctx)
	var running sync.WaitGroup
	for i, e := range r.engines {
		running.Go(func() {
			if err := e.Run(runCtx); err != nil {
				t.Errorf("engine %d: Run: %v", i, err)
			}
		})
	}
	err := r.drive(ctx, runs)
	stop()
	running.Wait()
	r.turns.finish()
	if err != nil {
		for _, id := range r.runs {
			h := readHistory(t, r.stores[0], id)
			if h.run.Status == store.RunCompleted {
				continue
			}
			t.Logf("run %s: %s at %s", id, h.run.Status, h.run.CurrentStage)
			for _, sr := range h.srs {
				t.Logf("  stage run %s %s#%d %s turn=%q seq=%d wait=%q until=%v", sr.ID, sr.Stage, sr.Attempt, sr.State,
					sr.AdapterRunID, sr.DispatchSeq, sr.WaitReason, sr.ReservedUntil)
			}
		}
		t.Fatalf("drive: %v; reported %q", err, r.errs.got())
	}

	l := r.turns
	l.mu.Lock()
	defer l.mu.Unlock()
	t.Logf("high-water marks: %d live turns in one session, %d in all; calls %d, keys %d, turns started per engine %v, calls per engine %v",
		l.maxSession, l.maxAll, l.calls, len(l.byKey), l.perEngine, l.callsBy)
	stalled := r.stall.engine.Load()
	t.Logf("faults: %d failed starts, abandoned %q (returned %v), stalled %q on engine %d (taken over %v), paused by the clock %v, paused then cleared %v",
		l.failed, l.abandoned, l.abandonedBack, l.stalled, stalled, r.stall.taken.Load(), r.pausedByClock, r.pausedCleared)
	if l.maxSession > 1 || l.maxAll > 2 {
		t.Errorf("high-water marks %d in one session, %d in all; want at most 1 and 2", l.maxSession, l.maxAll)
	}
	// The lanes were the limit at some point, not only the session: the
	// driver held its completions until they were.
	if l.maxAll < 2 {
		t.Errorf("at most %d turns were ever live; the lanes were never full", l.maxAll)
	}

	// Each fault happened as injected.
	if l.failed != 3 {
		t.Errorf("%d failed starts injected, want 3", l.failed)
	}
	if l.abandoned == "" || !l.abandonedBack {
		t.Errorf("abandoned call %q, returned %v", l.abandoned, l.abandonedBack)
	}
	if l.stalled == "" || !r.stall.taken.Load() {
		t.Errorf("stalled holder of %q, taken over %v", l.stalled, r.stall.taken.Load())
	}
	if !r.pausedByClock || !r.pausedCleared {
		t.Errorf("paused under the limit lifted by the clock %v, under the one cleared %v", r.pausedByClock, r.pausedCleared)
	}

	// Every run completed, each agent attempt with one stage run and one
	// turn, sent under its first key.
	rows := map[string]store.StageRun{}
	recorded := map[string]bool{}
	for _, id := range r.runs {
		h := readHistory(t, r.stores[0], id)
		if h.run.Status != store.RunCompleted {
			t.Errorf("run %s: %s at %s", id, h.run.Status, h.run.CurrentStage)
		}
		var got []string
		for _, sr := range h.srs {
			got = append(got, fmt.Sprintf("%s#%d %s", sr.Stage, sr.Attempt, sr.State))
			rows[sr.IdempotencyKey] = sr
			if sr.DispatchSeq != 1 || sr.AdapterRunID == "" || recorded[sr.AdapterRunID] {
				t.Errorf("stage run %s: dispatch %d, turn %q", sr.ID, sr.DispatchSeq, sr.AdapterRunID)
			}
			recorded[sr.AdapterRunID] = true
		}
		if want := []string{"draft#1 completed", "publish#1 completed"}; !slices.Equal(got, want) {
			t.Errorf("run %s stage runs %q, want %q", id, got, want)
		}
		for _, tr := range h.trans {
			if tr.Event == "token_rederived" {
				t.Errorf("run %s: %s", id, tr.Event)
			}
		}
	}
	// The fake names its turns fr_1, fr_2, … and takes a new number only for
	// a key it has not seen: the turns recorded being exactly fr_1 to fr_N,
	// N the agent attempts, is no key started twice and no attempt sent
	// under a second key.
	want := map[string]bool{}
	for i := range 2 * runs {
		want["fr_"+strconv.Itoa(i+1)] = true
	}
	if !maps.Equal(recorded, want) {
		t.Errorf("turns recorded %v, want fr_1 to fr_%d", slices.Sorted(maps.Keys(recorded)), len(want))
	}
	if len(l.byKey) != len(rows) {
		t.Errorf("harness keys %d, agent attempts %d", len(l.byKey), len(rows))
	}
	for key, n := range l.byKey {
		sr, ok := rows[key]
		switch {
		case !ok:
			t.Errorf("the harness was sent %q, no stage run's key", key)
		case l.turns[key] != sr.AdapterRunID:
			t.Errorf("key %s started %q, stage run %s recorded %q", key, l.turns[key], sr.ID, sr.AdapterRunID)
		}
		// A call beyond the first is one a fault accounts for, never a second
		// engine sending a reservation another one holds.
		if n != 1+l.extra[key] {
			t.Errorf("key %s sent %d times, %d of them for an injected fault", key, n, l.extra[key])
		}
	}
	// Every engine took part: each ran agent passes under the dispatch
	// lock, and the stalled holder sent its reservation once another
	// engine had (asserted above). Which engine starts or even reserves a
	// given turn is a race, won by whichever tick reads the freed slot
	// first, so the turns and calls per engine are logged, not asserted:
	// an engine may lose every one.
	for i, p := range r.passes {
		if p.Load() == 0 {
			t.Errorf("engine %d ran no agent pass", i)
		}
	}
	if stalled >= 0 && l.callsBy[stalled] == 0 {
		t.Errorf("the stalled engine %d made no StartTurn call", stalled)
	}
	if got := r.h.Aborted(); len(got) > 0 {
		t.Errorf("harness aborted %v", got)
	}
	// A race lost to another engine is never reported; the one report is
	// the abandoned call's, once it outlived twice its call timeout.
	abandoned := 0
	for _, msg := range r.errs.got() {
		if strings.HasPrefix(msg, abandonedReport) {
			abandoned++
			continue
		}
		t.Errorf("reported %q", msg)
	}
	if abandoned != 1 {
		t.Errorf("the abandoned call was reported %d times", abandoned)
	}
}

// An admission that another engine's admission transaction overlaps still
// sees what that one reserves, because the dispatch lock serialises them.
// Two lanes; run W is working. Engine B's admission transaction, holding
// the lock, has read the reservations and the working stage runs when
// engine A starts a tick, and run Q, ahead of P in admission order, is
// started only once A is either waiting for the lock or, were there none,
// past its own admission and inside its call for P. B then admits Q into
// the lane it sees free. With the lock, A then reads Q and leaves P waiting
// for a lane: two turns. Without it, A had already sent P, which B's
// snapshot did not hold, and the harness would hold three.
func TestAdmissionSerialisedAcrossEngines(t *testing.T) {
	ctx := testCtx(t)
	var hooked *hookStore
	r := newLeaseRig(t, func(st store.Store) store.Store {
		hooked = &hookStore{Store: st}
		return hooked
	})
	h := fakeharness.New()
	caps := fakeharness.DefaultCapabilities()
	caps.MaxConcurrent = 2
	h.SetCapabilities(caps)
	gate := &gateHarness{Harness: h, entered: make(chan struct{}), release: make(chan struct{})}
	var released sync.Once
	free := func() { released.Do(func() { close(gate.release) }) }
	t.Cleanup(free)
	a, b := r.engine(t, r.a, gate), r.engine(t, hooked, h)
	start := func(project string, o engine.StartOptions) string {
		t.Helper()
		id, err := a.StartRun(ctx, "wip", map[string]any{"project": project, "topic": "t"}, o)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.clock.Advance(time.Millisecond); err != nil {
			t.Fatal(err)
		}
		return id
	}
	w := start("w", engine.StartOptions{})
	if err := b.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	p := start("p", engine.StartOptions{})

	aDone := make(chan error, 1)
	var q string
	hooked.set(func() {
		go func() { aDone <- a.Tick(ctx) }()
		// A waits for the lock B holds, or has gone past it.
		for {
			select {
			case <-gate.entered:
			default:
				var waiting int
				err := pgPool(t).QueryRow(ctx,
					`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting)
				if err != nil {
					t.Error(err)
					return
				}
				if waiting == 0 {
					select {
					case <-ctx.Done():
						t.Error("engine A neither waited for the lock nor sent P")
						return
					case <-time.After(time.Millisecond):
					}
					continue
				}
			}
			break
		}
		five := 5
		q = start("q", engine.StartOptions{Priority: &five})
	})
	if err := b.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if hooked.take() != nil {
		t.Fatal("the hook never ran")
	}
	// Were A inside its call for P, it returns now.
	free()
	if err := <-aDone; err != nil {
		t.Fatal(err)
	}

	sent := map[string]bool{}
	for _, c := range h.Calls() {
		sent[c.IdempotencyKey] = true
	}
	live := func(runID string) store.StageRun {
		v, err := a.Status(ctx, runID)
		if err != nil || v.Live == nil {
			t.Fatalf("status %s: %+v %v", runID, v, err)
		}
		return *v.Live
	}
	if len(sent) > 2 {
		t.Errorf("%d turns live on 2 lanes: %v", len(sent), slices.Sorted(maps.Keys(sent)))
	}
	for _, id := range []string{w, q} {
		if sr := live(id); sr.State != store.StateWorking {
			t.Errorf("run %s: %s %q", id, sr.State, sr.WaitReason)
		}
	}
	if sr := live(p); sr.State != store.StateSubmitted || sr.DispatchSeq != 0 || sr.WaitReason != scheduler.LaneFull {
		t.Errorf("P: %s seq %d %q", sr.State, sr.DispatchSeq, sr.WaitReason)
	}
	if got := r.errs.got(); len(got) > 0 {
		t.Errorf("reported %q", got)
	}
}
