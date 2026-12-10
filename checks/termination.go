package checks

import (
	"slices"
	"strings"

	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
)

// boundsOf is the bounds of the edge's guard; none for an edge without one
// or with one that does not parse (the references check reports that).
func boundsOf(e Edge) []guard.Bound {
	if e.Guard == nil {
		return nil
	}
	n, err := guard.Parse(*e.Guard)
	if err != nil {
		return nil
	}
	return guard.Bounds(n)
}

// answered is true for an edge that follows an operator's answer; only these
// end a loop for certain.
func answered(d *format.Definition, e Edge) bool {
	st, _ := d.Stages.Get(e.From)
	g, ok := st.(*format.GateStage)
	if !ok || g.Who != format.WhoOperator || g.Poll != nil || e.Synthetic {
		return false
	}
	_, ok = g.Outcomes.Get(e.Outcome)
	return ok
}

// declared is true when outcome is one the stage declares, not a label the
// format adds.
func declared(d *format.Definition, stage, outcome string) bool {
	st, _ := d.Stages.Get(stage)
	var ok bool
	switch s := st.(type) {
	case *format.AgentStage:
		_, ok = s.Outcomes.Get(outcome)
	case *format.GateStage:
		_, ok = s.Outcomes.Get(outcome)
	case *format.CheckStage:
		_, ok = s.Outcomes.Get(outcome)
	}
	return ok
}

// breaks is true when the edge breaks every cycle through it: a bound in its
// guard says the branch is never taken, or names a counter that every way
// back round passes. edges has the answered edges already removed.
func breaks(d *format.Definition, e Edge, edges []Edge) bool {
	bounds := boundsOf(e)
	if slices.ContainsFunc(bounds, func(b guard.Bound) bool { return b.Max < 0 }) {
		return true
	}
	return slices.ContainsFunc(bounds, func(b guard.Bound) bool {
		count := b.Kind == guard.KindCount
		if count {
			if !declared(d, b.Stage, b.Outcome) {
				return false
			}
		} else {
			st, _ := d.Stages.Get(b.Stage)
			switch st.(type) {
			case *format.AgentStage, *format.ActionStage:
			default:
				return false
			}
		}
		// onB is an edge that counts towards the bound's count.
		onB := func(x Edge) bool {
			return count && !x.Synthetic && x.From == b.Stage && x.Outcome == b.Outcome
		}
		if onB(e) {
			return true
		}
		// hidden is the stage whose attempts the bound counts: every way
		// through it starts a new attempt.
		hidden := func(n string) bool { return !count && n == b.Stage }
		if hidden(e.To) || hidden(e.From) {
			return true
		}
		// Is there a way back from e.To to e.From that misses what the
		// bound counts?
		seen := map[string]bool{}
		stack := []string{e.To}
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[n] {
				continue
			}
			seen[n] = true
			if n == e.From {
				return false
			}
			for _, x := range edges {
				if x.From == n && !onB(x) && !hidden(x.To) {
					stack = append(stack, x.To)
				}
			}
		}
		return true
	})
}

// components is the strongly connected components (Tarjan) of the graph.
func components(ids []string, edges []Edge) [][]string {
	adj := map[string][]string{}
	for _, e := range edges {
		adj[e.From] = append(adj[e.From], e.To)
	}
	index := map[string]int{}
	low := map[string]int{}
	onStack := map[string]bool{}
	var stack []string
	var out [][]string
	counter := 0
	var visit func(v string)
	visit = func(v string) {
		index[v] = counter
		low[v] = counter
		counter++
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range adj[v] {
			if _, seen := index[w]; !seen {
				visit(w)
				low[v] = min(low[v], low[w])
			} else if onStack[w] {
				low[v] = min(low[v], index[w])
			}
		}
		if low[v] == index[v] {
			var comp []string
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp = append(comp, w)
				if w == v {
					break
				}
			}
			out = append(out, comp)
		}
	}
	for _, id := range ids {
		if _, seen := index[id]; !seen {
			visit(id)
		}
	}
	return out
}

// cycleThrough is a simple cycle through first that stays inside members,
// found depth first along the edges in order.
func cycleThrough(first string, members map[string]bool, edges []Edge) []string {
	path := []string{first}
	seen := map[string]bool{first: true}
	var dfs func(n string) bool
	dfs = func(n string) bool {
		for _, e := range edges {
			if e.From != n || !members[e.To] {
				continue
			}
			if e.To == first {
				return true
			}
			if seen[e.To] {
				continue
			}
			seen[e.To] = true
			path = append(path, e.To)
			if dfs(e.To) {
				return true
			}
			path = path[:len(path)-1]
		}
		return false
	}
	dfs(first)
	return append(path, first)
}

// terminationFindings checks that every cycle passes an answered operator
// gate, an edge whose guard bounds a count or attempts term that every way
// round the cycle passes, or the pipeline's supervisor. Each unbounded
// cycle is reported once, at its first stage in definition order.
func terminationFindings(l *format.Loaded) []diag.Finding {
	d := l.Def
	ids := d.Stages.Keys()
	var open []Edge
	// Every entry into the supervisor spends the run's hand-off budget, so
	// a cycle through it ends; leaving out its edges leaves the cycles
	// that do not pass it.
	through := func(Edge) bool { return false }
	if d.Supervisor != nil {
		sup := d.Supervisor.Stage
		through = func(e Edge) bool { return e.From == sup || e.To == sup }
	}
	for _, e := range Edges(d) {
		if _, ok := d.Stages.Get(e.To); ok && e.From != "*" && !through(e) && !answered(d, e) {
			open = append(open, e)
		}
	}
	var live []Edge
	for _, e := range open {
		if !breaks(d, e, open) {
			live = append(live, e)
		}
	}
	type found struct {
		at      int
		finding diag.Finding
	}
	var fs []found
	for _, comp := range components(ids, live) {
		members := map[string]bool{}
		for _, id := range comp {
			members[id] = true
		}
		loops := len(comp) > 1 || slices.ContainsFunc(live, func(e Edge) bool { return e.From == comp[0] && e.To == comp[0] })
		if !loops {
			continue
		}
		at := slices.IndexFunc(ids, func(id string) bool { return members[id] })
		first := ids[at]
		fs = append(fs, found{at, diag.Finding{
			Check: "termination", Severity: diag.Error, Stage: first,
			Message: "cycle " + strings.Join(cycleThrough(first, members, live), " → ") + " is unbounded",
		}})
	}
	slices.SortStableFunc(fs, func(a, b found) int { return a.at - b.at })
	var out []diag.Finding
	for _, f := range fs {
		out = append(out, f.finding)
	}
	return out
}
