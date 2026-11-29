package guard

// Refs is what a guard reads.
type Refs struct {
	// Stages names every stage a count, attempts or field term reads, once
	// each, in first-seen order.
	Stages []string
	// Inputs lists every input path, once each, in first-seen order.
	Inputs []string
	// Terms holds every count, attempts and field term in source order,
	// repeats kept, so a caller can report each one where it occurs.
	Terms []Term
}

// Term is one count, attempts or field term of a guard.
type Term struct {
	Kind  Kind // KindCount, KindAttempts or KindField
	Stage string
	// Name is the outcome of a count and the field path of a field; it is
	// empty for attempts.
	Name string
}

// References lists the stages, input paths and terms a guard reads.
func References(n Node) Refs {
	r := Refs{Stages: []string{}, Inputs: []string{}}
	seenStage := map[string]bool{}
	seenInput := map[string]bool{}
	var walk func(n *Node)
	walk = func(n *Node) {
		switch n.Kind {
		case KindCount, KindAttempts, KindField:
			if !seenStage[n.Stage] {
				seenStage[n.Stage] = true
				r.Stages = append(r.Stages, n.Stage)
			}
			name := n.Outcome
			if n.Kind == KindField {
				name = n.Name
			}
			r.Terms = append(r.Terms, Term{Kind: n.Kind, Stage: n.Stage, Name: name})
		case KindInput:
			if !seenInput[n.Path] {
				seenInput[n.Path] = true
				r.Inputs = append(r.Inputs, n.Path)
			}
		case KindNot:
			walk(n.Operand)
		case KindAnd, KindOr:
			for _, t := range n.Terms {
				walk(t)
			}
		case KindCmp:
			walk(n.Left)
			walk(n.Right)
		}
	}
	walk(&n)
	return r
}
