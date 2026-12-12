package sqlitestore_test

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

const enginesPipeline = "../pgstore/testdata/engines/pipeline.yaml"

var (
	stageAgents   = map[string]string{"draft": "drafter", "publish": "publisher"}
	stageOutcomes = map[string]string{"draft": "drafted", "publish": "published"}
)

type oneDefinition struct{ l *format.Loaded }

func (d oneDefinition) Current(id string) (*format.Loaded, bool) {
	return d.l, id == d.l.Def.ID
}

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

type program struct {
	name        string
	secret      []byte
	h           *fakeharness.Harness
	stores      []*sqlitestore.Store
	engines     []*engine.Engine
	starts      []*countingHarness
	errs        *reports
	wake        chan struct{}
	runs        []string
	completions []int
}

func newProgram(t *testing.T, name, harness string, secret byte, engines int, def *format.Loaded) *program {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".db")
	p := &program{
		name:        name,
		secret:      []byte(strings.Repeat(string(rune(secret)), token.MinSecretBytes)),
		h:           fakeharness.New(),
		errs:        &reports{},
		wake:        make(chan struct{}, 1),
		completions: make([]int, engines),
	}
	for range engines {
		st, err := sqlitestore.Open(context.Background(), path, sqlitestore.Options{
			Harness:     harness,
			BusyTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("Open %s: %v", path, err)
		}
		t.Cleanup(func() { _ = st.Close() })
		h := &countingHarness{Harness: p.h}
		e, err := engine.New(engine.Options{
			Store: st, Harness: h, Definitions: oneDefinition{def},
			TickInterval: 50 * time.Millisecond, TokenSecret: p.secret, OnError: p.errs.add,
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

func (p *program) drive(ctx context.Context, n int) error {
	for i := range n {
		id, err := p.engines[i%len(p.engines)].StartRun(ctx, "engines", map[string]any{"topic": p.name + " " + strconv.Itoa(i)}, engine.StartOptions{})
		if err != nil {
			return fmt.Errorf("start run %d: %w", i, err)
		}
		p.runs = append(p.runs, id)
	}
	poll := time.NewTicker(100 * time.Millisecond)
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
				if err := e.ResolveGate(ctx, engine.GateAnswer{StageRunID: sr.ID, Outcome: "approve", By: "op"}); err != nil {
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

func TestEnginesSharedFileAndIsolation(t *testing.T) {
	def, err := format.Load(enginesPipeline)
	if err != nil || len(def.Problems) > 0 {
		t.Fatalf("load %s: %v %q", enginesPipeline, err, def.Problems)
	}

	const sharedRuns = 20
	const isolatedRuns = 4

	shared := newProgram(t, "shared", "h-shared", 'a', 2, def)
	isolated := newProgram(t, "isolated", "h-isolated", 'b', 1, def)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var wg sync.WaitGroup
	for _, p := range []*program{shared, isolated} {
		for _, e := range p.engines {
			wg.Add(1)
			go func(e *engine.Engine) {
				defer wg.Done()
				_ = e.Run(ctx)
			}(e)
		}
	}

	driveErrs := make(chan error, 2)
	var dwg sync.WaitGroup
	dwg.Add(2)
	go func() {
		defer dwg.Done()
		if err := shared.drive(ctx, sharedRuns); err != nil {
			driveErrs <- fmt.Errorf("shared: %w", err)
		}
	}()
	go func() {
		defer dwg.Done()
		if err := isolated.drive(ctx, isolatedRuns); err != nil {
			driveErrs <- fmt.Errorf("isolated: %w", err)
		}
	}()
	dwg.Wait()
	cancel()
	wg.Wait()
	close(driveErrs)

	for err := range driveErrs {
		t.Fatalf("drive failed: %v", err)
	}

	for _, p := range []*program{shared, isolated} {
		if msgs := p.errs.got(); len(msgs) > 0 {
			t.Fatalf("%s engine errors: %v", p.name, msgs)
		}
		// No turn key started twice.
		seen := map[string]int{}
		for _, rec := range p.h.Calls() {
			seen[rec.IdempotencyKey]++
			if seen[rec.IdempotencyKey] > 1 {
				t.Fatalf("%s: turn key %q started %d times", p.name, rec.IdempotencyKey, seen[rec.IdempotencyKey])
			}
		}
		wantRuns := sharedRuns
		if p.name == "isolated" {
			wantRuns = isolatedRuns
		}
		if len(p.runs) != wantRuns {
			t.Fatalf("%s: ran %d runs, want %d", p.name, len(p.runs), wantRuns)
		}
		// Every run completed cleanly with one stage run per attempt.
		for _, id := range p.runs {
			var r store.Run
			var srs []store.StageRun
			if err := p.stores[0].InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
				var err error
				if r, _, err = tx.Run(ctx, id); err != nil {
					return err
				}
				srs, err = tx.ListStageRuns(ctx, store.StageRunFilter{RunID: id, Limit: 50})
				return err
			}); err != nil {
				t.Fatalf("read %s: %v", id, err)
			}
			if r.Status != store.RunCompleted {
				t.Fatalf("%s run %s ended %s, want completed", p.name, id, r.Status)
			}
			byKey := map[string]bool{}
			for _, sr := range srs {
				if byKey[sr.IdempotencyKey] {
					t.Fatalf("%s duplicate stage run key %q", p.name, sr.IdempotencyKey)
				}
				byKey[sr.IdempotencyKey] = true
			}
			// draft (1) + gate (1) + publish (attempt 1 lost + attempt 2 completed = 2) = 4 stage runs.
			if len(srs) != 4 {
				t.Fatalf("%s run %s has %d stage runs, want 4", p.name, id, len(srs))
			}
		}
		// Total turns started equals distinct keys.
		total := int64(0)
		for _, h := range p.starts {
			total += h.started.Load()
		}
		if int(total) != len(seen) {
			t.Fatalf("%s started %d turns for %d keys", p.name, total, len(seen))
		}
		// Verify no cross-file contamination: every harness key belongs to one of p.runs.
		runSet := map[string]bool{}
		for _, id := range p.runs {
			runSet[id] = true
		}
		for k := range maps.Keys(seen) {
			rid, _, _ := strings.Cut(k, ":")
			if !runSet[rid] {
				t.Fatalf("%s saw foreign turn key %q", p.name, k)
			}
		}
		_ = reflect.DeepEqual // keep stdlib check simple
	}
}
