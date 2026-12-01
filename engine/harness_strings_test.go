package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/jstext"
	"github.com/d3vn0mi/sekaisen/store"
)

// clipped reports whether s is a text clipped to maxErrorUnits.
func clipped(s string) bool {
	return jstext.UnitLen(s) == maxErrorUnits+1 && strings.HasSuffix(s, "…")
}

// The strings a harness hands over are bounded before the engine keeps
// them: a run id, a provider and a model are clipped like an error text,
// and an error text is cut before its ending is read from it.
func TestHarnessStringsBounded(t *testing.T) {
	long := strings.Repeat("é", 1500)
	r := newRig(t, agentSrc(""), nil)
	id := r.start(t, "draft", map[string]any{"topic": "x"})
	r.h.Adopt(id+":draft:1", "fr_"+long)
	r.tick(t)
	sr := r.rows(t, id)[0]
	if sr.State != store.StateWorking || !clipped(sr.AdapterRunID) {
		t.Fatalf("run id kept %d units: %+v", jstext.UnitLen(sr.AdapterRunID), sr.State)
	}
	var started struct{ AdapterRunID string }
	if err := json.Unmarshal([]byte(strings.SplitN(r.find(t, id, "turn_started"), " ", 3)[2]), &started); err != nil || !clipped(started.AdapterRunID) {
		t.Errorf("turn_started run id: %v", err)
	}

	// A refusal line past the first 64 KiB of the error is not read.
	r.h.OnRead(func(context.Context, string) (adapter.RunOutcome, error) {
		return adapter.RunOutcome{
			State: adapter.StateEnded, Ending: adapter.EndingError,
			Error:   strings.Repeat("x", maxClassifiedBytes) + "\nYou've hit your usage limit · resets 6pm",
			Runtime: &adapter.Runtime{Provider: "p" + long, Model: "m" + long},
		}, nil
	})
	r.tick(t)
	sr = r.rows(t, id)[0]
	if sr.State != store.StateFailed || sr.Ending != store.EndingTurnError {
		t.Fatalf("row: %s %s", sr.State, sr.Ending)
	}
	if sr.Runtime == nil || !clipped(sr.Runtime.Provider) || !clipped(sr.Runtime.Model) {
		t.Errorf("runtime: %+v", sr.Runtime)
	}
	var ended struct{ Provider, Model, Error string }
	if err := json.Unmarshal([]byte(strings.SplitN(r.find(t, id, "turn_error"), " ", 3)[2]), &ended); err != nil ||
		!clipped(ended.Provider) || !clipped(ended.Model) || !clipped(ended.Error) {
		t.Errorf("turn_error detail: %v %d %d %d", err, len(ended.Provider), len(ended.Model), len(ended.Error))
	}

	// The provider a harness names for its subscription, which keys the
	// pause of a refused turn that names none.
	h := fakeharness.New()
	caps := fakeharness.DefaultCapabilities()
	caps.SubscriptionProvider = "s" + long
	h.SetCapabilities(caps)
	r.e = r.engine(t, h)
	r.start(t, "draft", map[string]any{"topic": "y"})
	r.tick(t)
	h.OnRead(func(context.Context, string) (adapter.RunOutcome, error) {
		return adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError, Error: "You've hit your usage limit"}, nil
	})
	r.tick(t)
	var lims []store.Limit
	write(t, r.st, func(ctx context.Context, tx store.Tx) error {
		var err error
		lims, err = tx.Limits(ctx, instant(r.clock.Now()))
		return err
	})
	if len(lims) != 1 {
		t.Fatalf("limits: %d, want 1", len(lims))
	}
	if !clipped(lims[0].Key) {
		t.Errorf("limit key of %d units is not clipped", jstext.UnitLen(lims[0].Key))
	}

	// A token the harness echoes across the cut is hidden before the cut,
	// so no part of it reaches the pause's reason.
	r = newRig(t, agentSrc(""), nil)
	id = r.start(t, "draft", map[string]any{"topic": "z"})
	r.tick(t)
	tok := tokenIn(t, r.h.Calls()[0].Message)
	head := strings.Repeat("x", maxClassifiedBytes-100) + "\nYou've hit your usage limit "
	echoed := head + strings.Repeat("y", maxClassifiedBytes-20-len(head)) + tok + " · resets 6pm"
	r.h.OnRead(func(context.Context, string) (adapter.RunOutcome, error) {
		return adapter.RunOutcome{State: adapter.StateEnded, Ending: adapter.EndingError, Error: echoed}, nil
	})
	r.tick(t)
	write(t, r.st, func(ctx context.Context, tx store.Tx) error {
		var err error
		lims, err = tx.Limits(ctx, instant(r.clock.Now()))
		return err
	})
	if len(lims) != 1 {
		t.Fatalf("limits: %d, want 1", len(lims))
	}
	if strings.Contains(lims[0].Reason, tok[:16]) {
		t.Errorf("limit reason %q", lims[0].Reason)
	}
	if got := r.find(t, id, "usage_limited"); strings.Contains(got, tok[:16]) {
		t.Errorf("usage_limited: %s", got)
	}

	if got := cutBytes("a😀b", 3); got != "a" {
		t.Errorf("a cut inside a character: %q", got)
	}
	if got := cutBytes("ab", 5); got != "ab" {
		t.Errorf("a short text cut: %q", got)
	}
}
