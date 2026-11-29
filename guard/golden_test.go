package guard

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
)

const goldenFile = "../testdata/ts-golden/guards.json"

// goldenGuard is one entry of the TypeScript reference output.
type goldenGuard struct {
	Source     string   `json:"source"`
	From       []string `json:"from"`
	AST        any      `json:"ast"`
	Error      *string  `json:"error"`
	Column     *int     `json:"column"`
	References any      `json:"references"`
	Bounds     any      `json:"bounds"`
}

func readGolden(tb testing.TB) []goldenGuard {
	tb.Helper()
	b, err := os.ReadFile(goldenFile)
	if err != nil {
		tb.Fatal(err)
	}
	var out []goldenGuard
	if err := json.Unmarshal(b, &out); err != nil {
		tb.Fatal(err)
	}
	return out
}

// tsTree is the node as TypeScript's parseGuard builds it, as decoded JSON.
func tsTree(n *Node) any {
	m := map[string]any{"kind": string(n.Kind), "text": n.Text}
	switch n.Kind {
	case KindInt:
		m["value"] = float64(n.Int)
	case KindStr:
		m["value"] = n.Str
	case KindBool:
		m["value"] = n.Bool
	case KindCount:
		m["stage"], m["outcome"] = n.Stage, n.Outcome
	case KindAttempts:
		m["stage"] = n.Stage
	case KindInput:
		m["path"] = n.Path
	case KindField:
		m["stage"], m["name"] = n.Stage, n.Name
	case KindNot:
		m["operand"] = tsTree(n.Operand)
	case KindAnd, KindOr:
		terms := []any{}
		for _, t := range n.Terms {
			terms = append(terms, tsTree(t))
		}
		m["terms"] = terms
	case KindCmp:
		m["op"], m["left"], m["right"] = string(n.Op), tsTree(n.Left), tsTree(n.Right)
	}
	return m
}

func tsRefs(r Refs) any {
	strs := func(s []string) []any {
		out := []any{}
		for _, v := range s {
			out = append(out, v)
		}
		return out
	}
	return map[string]any{"stages": strs(r.Stages), "inputs": strs(r.Inputs)}
}

func tsBounds(bs []Bound) any {
	out := []any{}
	for _, b := range bs {
		m := map[string]any{"stage": b.Stage, "max": float64(b.Max)}
		if b.Kind == KindCount {
			m["outcome"] = b.Outcome
		}
		out = append(out, m)
	}
	return out
}

func TestGolden(t *testing.T) {
	entries := readGolden(t)
	if len(entries) != 67 {
		t.Fatalf("%d golden guards, want 67", len(entries))
	}
	for _, g := range entries {
		n, err := Parse(g.Source)
		if g.Error != nil {
			var se *SyntaxError
			if !errors.As(err, &se) {
				t.Errorf("%v %q: got %v, want error %q", g.From, g.Source, err, *g.Error)
				continue
			}
			if err.Error() != *g.Error || g.Column == nil || se.Column != *g.Column {
				t.Errorf("%v %q: got %q column %d, want %q column %v", g.From, g.Source, err.Error(), se.Column, *g.Error, g.Column)
			}
			continue
		}
		if err != nil {
			t.Errorf("%v %q: unexpected error %v", g.From, g.Source, err)
			continue
		}
		if got := tsTree(&n); !reflect.DeepEqual(got, g.AST) {
			t.Errorf("%v %q: tree\n got %v\nwant %v", g.From, g.Source, got, g.AST)
		}
		if got := tsRefs(References(n)); !reflect.DeepEqual(got, g.References) {
			t.Errorf("%v %q: references %v, want %v", g.From, g.Source, got, g.References)
		}
		if got := tsBounds(Bounds(n)); !reflect.DeepEqual(got, g.Bounds) {
			t.Errorf("%v %q: bounds %v, want %v", g.From, g.Source, got, g.Bounds)
		}
	}
}
