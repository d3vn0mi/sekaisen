package guard

// Bound is an upper bound a guard puts on a count or attempts term.
type Bound struct {
	Kind  Kind // KindCount or KindAttempts
	Stage string
	// Outcome is set for a count and empty for attempts.
	Outcome string
	// Max is the largest value the term can have while the guard holds; it
	// is -1 for a bound below zero.
	Max int64
}

// Bounds lists the upper bounds a guard imposes on count and attempts terms:
// `count(a.b) < 3` gives max 2, `<= 3` gives 3, and the mirrored
// `3 > count(a.b)` the same. Only terms of a top-level conjunction count;
// under `or` or `not` a term does not have to hold, so it bounds nothing.
// The result is never nil.
func Bounds(n Node) []Bound {
	out := []Bound{}
	var walk func(n *Node)
	walk = func(n *Node) {
		switch n.Kind {
		case KindAnd:
			for _, t := range n.Terms {
				walk(t)
			}
		case KindCmp:
			var b *Bound
			switch n.Op {
			case OpLt, OpLe:
				b = bound(n.Left, n.Right, n.Op == OpLe)
			case OpGt, OpGe:
				b = bound(n.Right, n.Left, n.Op == OpGe)
			}
			if b != nil {
				out = append(out, *b)
			}
		}
	}
	walk(&n)
	return out
}

func bound(counter, limit *Node, inclusive bool) *Bound {
	if limit.Kind != KindInt {
		return nil
	}
	maxV := limit.Int
	if !inclusive {
		maxV--
	}
	switch counter.Kind {
	case KindCount:
		return &Bound{Kind: KindCount, Stage: counter.Stage, Outcome: counter.Outcome, Max: maxV}
	case KindAttempts:
		return &Bound{Kind: KindAttempts, Stage: counter.Stage, Max: maxV}
	}
	return nil
}
