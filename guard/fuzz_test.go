package guard

import (
	"errors"
	"reflect"
	"testing"
	"unicode/utf16"
)

// fuzzCtx answers every read with a value picked from the name, so the
// evaluator meets every kind of value.
type fuzzCtx struct{}

func (fuzzCtx) Count(stage, outcome string) int { return len(stage) + len(outcome) }
func (fuzzCtx) Attempts(stage string) int       { return len(stage) }
func (fuzzCtx) Field(stage, path string) (any, bool) {
	return pick(stage + path)
}
func (fuzzCtx) Input(path string) (any, bool) { return pick(path) }

func pick(name string) (any, bool) {
	switch len(name) % 7 {
	case 0:
		return nil, false
	case 1:
		return nil, true
	case 2:
		return true, true
	case 3:
		return float64(len(name)), true
	case 4:
		return name, true
	case 5:
		return map[string]any{"k": name}, true
	default:
		return []any{name}, true
	}
}

func FuzzParse(f *testing.F) {
	for _, g := range readGolden(f) {
		f.Add(g.Source)
	}
	f.Add(`x == 🚀`)
	f.Add("a.x == \"\\")
	f.Add("a.x == \xff")
	f.Fuzz(func(t *testing.T, src string) {
		n, err := Parse(src)
		if err != nil {
			var se *SyntaxError
			if !errors.As(err, &se) {
				t.Fatalf("Parse(%q) error %T %v is not a SyntaxError", src, err, err)
			}
			if se.Column < 1 || se.Column > MaxLength+1 {
				t.Fatalf("Parse(%q) column %d out of range", src, se.Column)
			}
			return
		}
		if units := len(utf16.Encode([]rune(src))); units > MaxLength {
			t.Fatalf("Parse accepted %d units", units)
		}
		again, err := Parse(n.Text)
		if err != nil || !reflect.DeepEqual(again, n) {
			t.Fatalf("Parse(%q) text %q does not parse to the same tree: %v", src, n.Text, err)
		}
		_ = References(n)
		_ = Bounds(n)
		if _, err := Eval(n, fuzzCtx{}); err != nil {
			var ee *EvalError
			if !errors.As(err, &ee) {
				t.Fatalf("Eval(%q) error %T %v is not an EvalError", src, err, err)
			}
		}
	})
}
