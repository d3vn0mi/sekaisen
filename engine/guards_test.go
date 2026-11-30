package engine

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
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
	gc := &guardCtx{}
	err = inRun(e, id, func(rc *runc) error {
		gc.rc = rc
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
		gc := &guardCtx{rc: rc}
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
