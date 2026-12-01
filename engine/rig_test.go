package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// rig is a dispatching engine over one pipeline file, with the pieces a
// tick test drives and reads.
type rig struct {
	e     *Engine
	st    store.Store
	clock *ManualClock
	h     *fakeharness.Harness
	reg   *host.Registry
	src   sourceOf
	// ids is the one id generator of every engine on the rig.
	ids func(prefix string) string
	// errs are the messages the engine reported through OnError.
	errs *messages
}

type messages struct {
	mu   sync.Mutex
	msgs []string
}

func (m *messages) add(msg string, _ error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.msgs = append(m.msgs, msg)
}

func (m *messages) got() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.msgs...)
}

// stageBriefs are the briefs the test pipelines name.
var stageBriefs = map[string][]byte{"briefs/draft.md": []byte("Draft {{inputs.topic}}.\n")}

// newRig is an engine on a new memstore over the pipeline src, whose host
// functions setup registers, with a manual clock at t0 and ids in order.
func newRig(t *testing.T, src string, setup func(reg *host.Registry), opts ...func(o *Options)) *rig {
	t.Helper()
	loaded := loadYAML(t, src, stageBriefs)
	r := &rig{
		st:    memstore.New(),
		clock: NewManualClock(t0),
		h:     fakeharness.New(),
		reg:   host.NewRegistry(),
		src:   sourceOf{loaded.Def.ID: loaded},
		errs:  &messages{},
		ids:   seqIDs(),
	}
	if setup != nil {
		setup(r.reg)
	}
	r.e = r.engine(t, r.h, opts...)
	return r
}

// engine is another engine on the rig's store, clock and definitions, as
// after a restart.
func (r *rig) engine(t *testing.T, h *fakeharness.Harness, opts ...func(o *Options)) *Engine {
	t.Helper()
	o := Options{
		Store: r.st, Harness: h, Registry: r.reg, Definitions: r.src, Clock: r.clock,
		NewID: r.ids, OnError: r.errs.add, TokenSecret: make([]byte, 32),
	}
	for _, f := range opts {
		f(&o)
	}
	e, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (r *rig) start(t *testing.T, pipeline string, inputs any) string {
	t.Helper()
	return mustStart(t, r.e, pipeline, inputs, StartOptions{})
}

func (r *rig) tick(t *testing.T) {
	t.Helper()
	if err := r.e.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) advance(t *testing.T, d time.Duration) {
	t.Helper()
	if err := r.clock.Advance(d); err != nil {
		t.Fatal(err)
	}
}

// rows are the run's stage runs, oldest first.
func (r *rig) rows(t *testing.T, runID string) []store.StageRun {
	t.Helper()
	_, srs, _ := snapshot(t, r.st, runID)
	return srs
}

func (r *rig) run(t *testing.T, runID string) store.Run {
	t.Helper()
	run, _, _ := snapshot(t, r.st, runID)
	return run
}

// events are the events of the run's log, in order.
func (r *rig) events(t *testing.T, runID string) []string {
	t.Helper()
	_, _, ts := snapshot(t, r.st, runID)
	out := make([]string, len(ts))
	for i, tr := range ts {
		out[i] = tr.Event
	}
	return out
}

// find is the run's first transition of event, as "from>to actor outcome
// detail".
func (r *rig) find(t *testing.T, runID, event string) string {
	t.Helper()
	_, _, ts := snapshot(t, r.st, runID)
	for _, tr := range ts {
		if tr.Event == event {
			return tr.From + ">" + tr.To + " " + tr.Actor + " " + tr.Outcome + " " + string(tr.Detail)
		}
	}
	t.Fatalf("no %s in %v", event, r.events(t, runID))
	return ""
}

func (r *rig) gate(t *testing.T, stageRunID string) store.Gate {
	t.Helper()
	var g store.Gate
	if err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		g, _, err = tx.Gate(ctx, stageRunID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return g
}

// live is the run's live stage run.
func (r *rig) live(t *testing.T, runID string) store.StageRun {
	t.Helper()
	v := mustStatus(t, r.e, runID)
	if v.Live == nil {
		t.Fatalf("run %s has no live stage run", runID)
	}
	return *v.Live
}

// dispatched writes the run's live stage run as working with the harness
// turn adapterRunID in flight, as a dispatch would.
func (r *rig) dispatched(t *testing.T, runID, adapterRunID string) {
	t.Helper()
	err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		sr, _, err := tx.LiveStageRun(ctx, runID)
		if err != nil {
			return err
		}
		now := instant(r.clock.Now())
		sr.State, sr.StartedAt, sr.DispatchedAt, sr.AdapterRunID, sr.DispatchSeq = store.StateWorking, now, now, adapterRunID, 1
		_, err = tx.UpdateStageRun(ctx, &sr)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
