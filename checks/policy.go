package checks

import (
	"slices"
	"strings"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/limits"
)

// policyFindings reports the provider policy, refuses one the harness
// cannot hold a run to (caps nil is a harness unknown, never refused), and
// checks that a stage which deploys cannot be reached from start or
// on_cancel without passing a gate the operator answers. A $resume edge is
// not followed: it returns only to a stage the run has already reached.
func policyFindings(l *format.Loaded, caps *adapter.Capabilities) []diag.Finding {
	d := l.Def
	providers := "providers: " + string(d.Providers.Policy)
	if d.Providers.Policy == format.PolicyAllow {
		providers = "providers: allow [" + strings.Join(d.Providers.Allow, ", ") + "]"
	}
	out := []diag.Finding{{Check: "policy", Severity: diag.Info, Message: providers}}
	if caps != nil {
		if reason, refused := limits.RuntimeUnreported(d.Providers, *caps); refused {
			out = append(out, diag.Finding{Check: "policy", Severity: diag.Error, Message: reason})
		}
	}
	exists := func(id string) bool {
		_, ok := d.Stages.Get(id)
		return ok
	}
	if !exists(d.Start) {
		return out
	}
	adj := map[string][]Edge{}
	for _, e := range Edges(d) {
		if e.From != "*" && !e.Resume && exists(e.To) {
			adj[e.From] = append(adj[e.From], e)
		}
	}
	guarded := func(id string) bool {
		st, _ := d.Stages.Get(id)
		g, ok := st.(*format.GateStage)
		return ok && g.Who == format.WhoOperator
	}
	// Walk breadth first from the start and the cancel target, remembering
	// the way in. An operator gate lets only its timeout edge through:
	// nobody answered there. The first way in found is the one reported.
	roots := []string{d.Start}
	if d.OnCancel != nil && exists(*d.OnCancel) {
		roots = append(roots, *d.OnCancel)
	}
	via := map[string]string{}
	for _, r := range roots {
		via[r] = ""
	}
	queue := slices.Clone(roots)
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		for _, e := range adj[n] {
			if guarded(n) && e.Outcome != "on_timeout" {
				continue
			}
			if _, seen := via[e.To]; seen {
				continue
			}
			via[e.To] = n
			queue = append(queue, e.To)
		}
	}
	for id, stage := range d.Stages.All() {
		a, ok := stage.(*format.AgentStage)
		if !ok || a.Deploys == nil || !*a.Deploys {
			continue
		}
		if _, reached := via[id]; !reached {
			continue
		}
		var path []string
		for n := id; n != ""; n = via[n] {
			path = append(path, n)
		}
		slices.Reverse(path)
		out = append(out, diag.Finding{
			Check: "policy", Severity: diag.Error, Stage: id,
			Message: "stage " + id + " deploys but can be reached without an operator gate: " + strings.Join(path, " → "),
		})
	}
	return out
}
