package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// A store error met while a guard reads the run is the store's error, not
// a guard_error: the transaction rolls back.
func TestGuardStoreError(t *testing.T) {
	fs := &faultStore{Store: memstore.New()}
	e := startEngine(t, fs, sourceOf{"flow": loadYAML(t, flowYAML, flowBriefs)})
	id := mustStart(t, e, "flow", map[string]any{"topic": "t"}, StartOptions{})
	mustComplete(t, e, id, "drafted", `{"pr_url":"u"}`, "check")
	_, _, before := snapshot(t, fs, id)

	boom := errors.New("boom")
	fs.set(func(f *faultStore) { f.countErr = boom })
	if _, err := completeLive(e, id, "fail", `{"findings":"f"}`); !errors.Is(err, boom) {
		t.Fatalf("complete = %v", err)
	}
	fs.set(func(f *faultStore) { f.countErr = nil })
	if _, _, after := snapshot(t, fs, id); len(after) != len(before) {
		t.Fatalf("a failed guard read left %d transitions, want %d", len(after), len(before))
	}

	// Fields that are not JSON are an error too.
	err := inRun(e, id, func(rc *runc) error {
		sr, _, err := rc.tx.LatestCompleted(rc.ctx, id, "draft")
		if err != nil {
			return err
		}
		sr.Fields = json.RawMessage(`{`)
		return rc.update(&sr)
	})
	if err != nil {
		t.Fatal(err)
	}
	var gc *GuardReader
	err = inRun(e, id, func(rc *runc) error {
		gc = rc.guards()
		if v, ok := gc.Field("draft", "pr_url"); ok || v != nil {
			t.Errorf("field %v %v", v, ok)
		}
		if gc.Count("draft", "drafted") != 0 || gc.Attempts("draft") != 0 {
			t.Error("a read after an error found something")
		}
		if _, ok := gc.Input("topic"); ok {
			t.Error("an input after an error was found")
		}
		return nil
	})
	if err != nil || gc.err == nil || !strings.Contains(gc.err.Error(), "the fields of stage run s_000000000002 cannot be read") {
		t.Fatalf("guard reads: %v, %v", err, gc.err)
	}
}

func TestGuardContextReads(t *testing.T) {
	st := memstore.New()
	e := startEngine(t, st, sourceOf{"flow": loadYAML(t, flowYAML, flowBriefs)})
	in := format.NewObject()
	in.Set("topic", "t")
	in.Set("list", []any{1.0})
	in.Set("nested", object("a", object("b", nil)))
	id := mustStart(t, e, "flow", in, StartOptions{})
	mustComplete(t, e, id, "drafted", `{"pr_url":"u","deep":{"x":3}}`, "check")
	err := inRun(e, id, func(rc *runc) error {
		gc := rc.guards()
		for _, tc := range []struct {
			got  func() (any, bool)
			want any
			ok   bool
		}{
			{func() (any, bool) { return gc.Input("topic") }, "t", true},
			{func() (any, bool) { return gc.Input("nested.a.b") }, nil, true},
			{func() (any, bool) { return gc.Input("list.0") }, nil, false},
			{func() (any, bool) { return gc.Input("nope") }, nil, false},
			{func() (any, bool) { return gc.Field("draft", "deep.x") }, 3.0, true},
			{func() (any, bool) { return gc.Field("draft", "deep.y") }, nil, false},
			{func() (any, bool) { return gc.Field("check", "x") }, nil, false},
		} {
			if v, ok := tc.got(); v != tc.want || ok != tc.ok {
				t.Errorf("read %v %v, want %v %v", v, ok, tc.want, tc.ok)
			}
		}
		if gc.Count("draft", "drafted") != 1 || gc.Attempts("check") != 1 || gc.err != nil {
			t.Errorf("counts: %v", gc.err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := decodeValue(nil, "x"); v != nil || err != nil {
		t.Fatalf("absent %v %v", v, err)
	}
}

// GuardContext reads a run as its guards do, over the caller's own
// transaction: the same answers as the reader a branch's guard gets.
func TestGuardContextExported(t *testing.T) {
	fs := &faultStore{Store: memstore.New()}
	e := startEngine(t, fs, sourceOf{"flow": loadYAML(t, flowYAML, flowBriefs)})
	in := format.NewObject()
	in.Set("topic", "t")
	id := mustStart(t, e, "flow", in, StartOptions{})
	mustComplete(t, e, id, "drafted", `{"pr_url":"u"}`, "check")
	ctx := context.Background()

	err := fs.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		g, err := GuardContext(ctx, tx, id)
		if err != nil {
			return err
		}
		var gc guard.Context = g
		if n := gc.Count("draft", "drafted"); n != 1 {
			t.Errorf("count = %d", n)
		}
		if n := gc.Attempts("check"); n != 1 {
			t.Errorf("attempts = %d", n)
		}
		if v, ok := gc.Field("draft", "pr_url"); v != "u" || !ok {
			t.Errorf("field = %v %v", v, ok)
		}
		if v, ok := gc.Input("topic"); v != "t" || !ok {
			t.Errorf("input = %v %v", v, ok)
		}
		// A guard that reads it holds as the engine's own would.
		n, err := guard.Parse(`count(draft.drafted) == 1 and inputs.topic == "t"`)
		if err != nil {
			return err
		}
		if holds, err := guard.Eval(n, g); !holds || err != nil {
			t.Errorf("eval = %v %v", holds, err)
		}
		return g.Err()
	})
	if err != nil {
		t.Fatal(err)
	}

	// A run the store does not hold.
	err = fs.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, err := GuardContext(ctx, tx, "r_nope")
		return err
	})
	if !errors.Is(err, ErrUnknownRun) || err.Error() != "unknown run r_nope" {
		t.Fatalf("unknown run: %v", err)
	}

	// A store error is kept: Err returns it and the reads after it find
	// nothing.
	boom := errors.New("boom")
	fs.set(func(f *faultStore) { f.countErr = boom })
	err = fs.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		g, err := GuardContext(ctx, tx, id)
		if err != nil {
			return err
		}
		if g.Count("draft", "drafted") != 0 || g.Attempts("check") != 0 {
			t.Error("a read after an error found something")
		}
		if _, ok := g.Input("topic"); ok {
			t.Error("an input after an error was found")
		}
		return g.Err()
	})
	fs.set(func(f *faultStore) { f.countErr = nil })
	if !errors.Is(err, boom) {
		t.Fatalf("store error: %v", err)
	}

	// The store's error reading the run itself.
	err = fs.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, err := GuardContext(ctx, runErrTx{Tx: tx, err: boom}, id)
		return err
	})
	if !errors.Is(err, boom) {
		t.Fatalf("run read: %v", err)
	}
}

// runErrTx fails every read of a run.
type runErrTx struct {
	store.Tx
	err error
}

func (t runErrTx) Run(context.Context, string) (store.Run, bool, error) {
	return store.Run{}, false, t.err
}
