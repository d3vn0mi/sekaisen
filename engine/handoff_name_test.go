package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/checks"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/render"
	"github.com/d3vn0mi/sekaisen/store"
)

// handoffNamedSrc has no supervisor and names its first stage handoff, as a
// definition could before the supervisor existed; its second brief reads
// that stage's field.
const handoffNamedSrc = `format: 1
id: legacy
version: 1
start: handoff
stages:
  handoff:
    type: agent
    agent: planner
    brief: briefs/handoff.md
    outcomes:
      planned: { fields: { verdict: string }, next: build }
  build:
    type: agent
    agent: builder
    brief: briefs/build.md
    outcomes:
      built: { next: done }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

var handoffNamedBriefs = map[string][]byte{
	"briefs/handoff.md": []byte("Plan {{inputs.topic}}.\n"),
	"briefs/build.md":   []byte("Build what the plan says: {{handoff.verdict}}.\n"),
}

// handoffNamedHash is the hash v0.1.0-rc.1 gave handoffNamedSrc with its
// briefs, so the version a run of it was pinned to then.
const handoffNamedHash = "ae9be139878eb40dd5aacbdb4299e7dd50c52665cc17eb134642e49686c38270"

// TestHandoffStageWithoutSupervisor: a definition without a supervisor may
// name a stage handoff. It loads to the hash it had before, checks clean,
// renders, and a run pinned to it moves on and can be canceled by an
// engine that knows the pipeline only from the store.
func TestHandoffStageWithoutSupervisor(t *testing.T) {
	r := newRig(t, unsupervised, supervisedHost)
	l := loadYAML(t, handoffNamedSrc, handoffNamedBriefs)
	if l.Hash != handoffNamedHash {
		t.Fatalf("hash %s, want %s", l.Hash, handoffNamedHash)
	}
	findings, err := checks.Run(context.Background(), l, checks.Options{Registry: host.NewRegistry()})
	if err != nil || diag.HasErrors(findings) {
		t.Fatalf("checks: %+v %v", findings, err)
	}
	r.src[l.Def.ID] = l
	planned := r.start(t, "legacy", map[string]any{"topic": "a release"})
	canceled := r.start(t, "legacy", map[string]any{"topic": "another"})

	// A restarted engine with no current version of the pipeline: both runs
	// load their pinned version from the store alone.
	r.e = r.engine(t, r.h, func(o *Options) { o.Definitions = sourceOf{} })
	if got := liveMessage(t, r, planned); got != "Plan a release." {
		t.Fatalf("first brief %q", got)
	}
	completeWith(t, r, planned, "planned", `{"verdict":"ship the fix"}`)
	if got := liveMessage(t, r, planned); got != "Build what the plan says: ship the fix." {
		t.Fatalf("second brief %q", got)
	}
	outcomeOf(t, r, planned, "built")
	if run := r.run(t, planned); run.Status != store.RunCompleted {
		t.Fatalf("run: %+v", run)
	}

	cancel(t, r.e, canceled, "api")
	if run := r.run(t, canceled); run.Status != store.RunCanceled {
		t.Fatalf("run: %+v", run)
	}

	p, err := pinnedOf(r.e, r.run(t, planned))
	if err != nil {
		t.Fatal(err)
	}
	if m := render.Mermaid(p.def, render.Options{Current: "done"}); !strings.Contains(m, "handoff") {
		t.Fatalf("mermaid:\n%s", m)
	}
}
