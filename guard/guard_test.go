package guard

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type ctx struct {
	counts   map[string]int
	attempts map[string]int
	fields   map[string]any
	inputs   map[string]any
}

func (c ctx) Count(stage, outcome string) int { return c.counts[stage+"."+outcome] }
func (c ctx) Attempts(stage string) int       { return c.attempts[stage] }
func (c ctx) Field(stage, path string) (any, bool) {
	v, ok := c.fields[stage+"."+path]
	return v, ok
}
func (c ctx) Input(path string) (any, bool) {
	v, ok := c.inputs[path]
	return v, ok
}

func run(t *testing.T, src string, c Context) (bool, error) {
	t.Helper()
	n, err := Parse(src)
	if err != nil {
		t.Fatalf("Parse(%q): %v", src, err)
	}
	return Eval(n, c)
}

func TestEval(t *testing.T) {
	flat := strings.Repeat("true and ", 99) + "true"
	cases := []struct {
		name string
		src  string
		c    ctx
		want bool
		err  string
	}{
		{"count bound below", "count(check.fail) < 3", ctx{counts: map[string]int{"check.fail": 2}}, true, ""},
		{"count bound reached", "count(check.fail) < 3", ctx{counts: map[string]int{"check.fail": 3}}, false, ""},
		{"attempts and inputs", `attempts(draft) <= 2 and inputs.mode == "fast"`, ctx{attempts: map[string]int{"draft": 2}, inputs: map[string]any{"mode": "fast"}}, true, ""},
		{"attempts over", `attempts(draft) <= 2 and inputs.mode == "fast"`, ctx{attempts: map[string]int{"draft": 3}, inputs: map[string]any{"mode": "fast"}}, false, ""},
		{"input differs", `attempts(draft) <= 2 and inputs.mode == "fast"`, ctx{attempts: map[string]int{"draft": 1}, inputs: map[string]any{"mode": "slow"}}, false, ""},
		{"dotted input", `inputs.repo.owner == "x"`, ctx{inputs: map[string]any{"repo.owner": "x"}}, true, ""},
		{"dotted field", "a.b.c == 1", ctx{fields: map[string]any{"a.b.c": 1}}, true, ""},
		{"not true", "not (a.x == 1)", ctx{fields: map[string]any{"a.x": 2}}, true, ""},
		{"not false", "not (a.x == 1)", ctx{fields: map[string]any{"a.x": 1}}, false, ""},
		{"or binds looser than and", "true or false and false", ctx{}, true, ""},
		{"parentheses", "(true or false) and false", ctx{}, false, ""},
		{"not binds tighter than and", "not false and false", ctx{}, false, ""},
		{"== is strict", `a.x == "1"`, ctx{fields: map[string]any{"a.x": 1}}, false, ""},
		{"!= is strict", `a.x != "1"`, ctx{fields: map[string]any{"a.x": 1}}, true, ""},
		{"booleans compare", "true == true", ctx{}, true, ""},
		{"missing == number", "a.x == 1", ctx{}, false, ""},
		{"missing != number", "a.x != 1", ctx{}, true, ""},
		{"missing is not ordered", "a.x < 1", ctx{}, false, `"<" needs two numbers, got undefined and number in guard "a.x < 1"`},
		{"strings are not ordered", `"a" < "b"`, ctx{}, false, `"<" needs two numbers, got string and string in guard ""a" < "b""`},
		{"number is not a guard", "1", ctx{}, false, `expected a boolean, got number in guard "1"`},
		{"string field is not a guard", "a.x", ctx{fields: map[string]any{"a.x": "s"}}, false, `expected a boolean, got string in guard "a.x"`},
		{"number in and", "a.x and true", ctx{fields: map[string]any{"a.x": 1}}, false, `expected a boolean, got number in guard "a.x"`},
		{"boolean field", "a.ok", ctx{fields: map[string]any{"a.ok": true}}, true, ""},
		{"and stops early", "false and a.x", ctx{fields: map[string]any{"a.x": 1}}, false, ""},
		{"or stops early", "true or a.x", ctx{fields: map[string]any{"a.x": 1}}, true, ""},
		{"string escapes", `a.x == "q\"q\\"`, ctx{fields: map[string]any{"a.x": `q"q\`}}, true, ""},
		{"long flat chain", flat, ctx{}, true, ""},

		// Go value types the TypeScript tests cannot express.
		{"null equals null", "a.n == b.n", ctx{fields: map[string]any{"a.n": nil, "b.n": nil}}, true, ""},
		{"null is not missing", "a.n == a.x", ctx{fields: map[string]any{"a.n": nil}}, false, ""},
		{"missing equals missing", "a.x == b.x", ctx{}, true, ""},
		{"null is not ordered", "a.n < 1", ctx{fields: map[string]any{"a.n": nil}}, false, `"<" needs two numbers, got null and number in guard "a.n < 1"`},
		{"object is not ordered", "a.o >= 1", ctx{fields: map[string]any{"a.o": map[string]any{}}}, false, `">=" needs two numbers, got object and number in guard "a.o >= 1"`},
		{"object never equal", "a.o == a.o", ctx{fields: map[string]any{"a.o": map[string]any{"k": 1}}}, false, ""},
		{"array never equal", "a.o != a.o", ctx{fields: map[string]any{"a.o": []any{1}}}, true, ""},
		{"float and int compare", "a.f == 2 and a.g > 1 and a.h <= 3", ctx{fields: map[string]any{"a.f": 2.0, "a.g": int64(2), "a.h": uint8(3)}}, true, ""},
		{"json number", "a.f > 2 and a.g < 3", ctx{fields: map[string]any{"a.f": json.Number("2.5"), "a.g": json.Number("2")}}, true, ""},
		{"fraction", "a.f > 2", ctx{fields: map[string]any{"a.f": 2.5}}, true, ""},
		{"float32", "a.f < 3", ctx{fields: map[string]any{"a.f": float32(2.5)}}, true, ""},
		{"not of a number", "not a.one", ctx{fields: map[string]any{"a.one": 1}}, false, `expected a boolean, got number in guard "a.one"`},
		{"or of missing", "false or a.x", ctx{}, false, `expected a boolean, got undefined in guard "a.x"`},
		{"boolean as value", "(a.one == 1) == true", ctx{fields: map[string]any{"a.one": 1}}, true, ""},
		{"greater", "count(a.x) > 1", ctx{counts: map[string]int{"a.x": 2}}, true, ""},
		{"input missing", "inputs.n == 1", ctx{}, false, ""},
		{"struct is an object", "a.s == a.s", ctx{fields: map[string]any{"a.s": struct{}{}}}, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := run(t, tc.src, tc.c)
			if tc.err != "" {
				var ee *EvalError
				if !errors.As(err, &ee) {
					t.Fatalf("got %v, %v; want EvalError %q", got, err, tc.err)
				}
				if err.Error() != tc.err {
					t.Fatalf("error %q, want %q", err.Error(), tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		src string
		msg string
		col int
	}{
		{"count(check.fail) < ", "expected a value", 21},
		{"a.x == 1 )", "unexpected input", 10},
		{"a.x & 1", `unexpected character "&"`, 5},
		{`a.x == "abc`, "unterminated string", 8},
		{"draft == 1", `expected "."`, 7},
		{"inputs == 1", `expected "."`, 8},
		{"and.x == 1", "expected a value", 1},
		{"", "expected a value", 1},
		{"a.x == 1 < 2", "unexpected input", 10},
		{"count.x == 1", `expected "("`, 6},
		// A backslash at the very end is an unknown escape, as TypeScript
		// reads the missing character after it.
		{`a.x == "\`, "unknown escape", 9},
		{`a.x == "\n"`, "unknown escape", 9},
		// A character outside the BMP is reported by its first UTF-16 unit.
		{"x == 🚀", `unexpected character "\ud83d"`, 6},
		{"a.x == 1 and 🚀", `unexpected character "\ud83d"`, 14},
		{`"🚀" == a`, `expected "."`, 10},
		{`a\b`, `unexpected character "\\"`, 2},
		{"a\vb", `unexpected character "\u000b"`, 2},
		{"a\bb", `unexpected character "\b"`, 2},
		{"a\fb", `unexpected character "\f"`, 2},
		{"a\x00b", `unexpected character "\u0000"`, 2},
		{"a ", "unexpected character \" \"", 2},
		{"a\x7f", "unexpected character \"\x7f\"", 2},
		{"é", `unexpected character "é"`, 1},
		// Invalid UTF-8 reads as U+FFFD, one unit per bad byte.
		{"a.x == \xff", "unexpected character \"�\"", 8},
		{"\xff\xfe1 x", "unexpected character \"�\"", 1},
		{"9007199254740992 == 1", "integer too large", 1},
		{"1 == 99999999999999999999999999999999999", "integer too large", 6},
		{"a.x == 1 and", "expected a value", 13},
		{"inputs.", "expected a field name", 8},
		{"a.b.", "expected a field name", 5},
		{"a.true", "expected a field name", 3},
		{"count(a.and) < 1", "expected an outcome name", 9},
		{"attempts(1) < 1", "expected a stage name", 10},
		{"attempts(a < 1", `expected ")"`, 12},
		{"(true", `expected ")"`, 6},
		{"not", "expected a value", 4},
		{"true == not true", "expected a value", 9},
	}
	for _, tc := range cases {
		_, err := Parse(tc.src)
		var se *SyntaxError
		if !errors.As(err, &se) {
			t.Errorf("Parse(%q) = %v, want a SyntaxError", tc.src, err)
			continue
		}
		if se.Message != tc.msg || se.Column != tc.col {
			t.Errorf("Parse(%q) = %q column %d, want %q column %d", tc.src, se.Message, se.Column, tc.msg, tc.col)
		}
		want := tc.msg + " (column " + itoa(tc.col) + ")"
		if err.Error() != want {
			t.Errorf("Parse(%q).Error() = %q, want %q", tc.src, err.Error(), want)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

func TestParseLimits(t *testing.T) {
	ok := func(src string) {
		t.Helper()
		if _, err := Parse(src); err != nil {
			t.Errorf("Parse(%.40q…): %v", src, err)
		}
	}
	fail := func(src, want string) {
		t.Helper()
		_, err := Parse(src)
		if err == nil || err.Error() != want {
			t.Errorf("Parse(%.40q…) = %v, want %q", src, err, want)
		}
	}
	ok("9007199254740991 == 1")
	ok("007 == 7")

	nest := func(n int) string { return strings.Repeat("(", n) + "true" + strings.Repeat(")", n) }
	ok(nest(MaxDepth))
	fail(nest(MaxDepth+1), "nested deeper than 64 (column 66)")
	ok(strings.Repeat("not ", MaxDepth) + "true")
	fail(strings.Repeat("not ", MaxDepth+1)+"true", "nested deeper than 64 (column 261)")
	// Deep nesting far past the cap fails at the cap, without deep recursion.
	fail(strings.Repeat("(", 100000), "guard longer than 1000 characters (column 1001)")
	fail(strings.Repeat("(", 999), "nested deeper than 64 (column 66)")

	// The length limit counts UTF-16 code units: an emoji is two.
	rockets := func(n int) string { return `"` + strings.Repeat("🚀", n) + `" == a.x` }
	ok(rockets(495)) // 2 + 990 + 8 = 1000 units
	fail(rockets(496), "guard longer than 1000 characters (column 1001)")
	// The length check comes before any syntax error.
	fail(strings.Repeat("&", 1001), "guard longer than 1000 characters (column 1001)")
	ok(strings.Repeat(" ", 996) + "true")
	n, err := Parse(`"` + strings.Repeat("🚀", 3) + `"`)
	if err != nil || n.Str != "🚀🚀🚀" || n.Text != `"🚀🚀🚀"` {
		t.Errorf("emoji string: %+v, %v", n, err)
	}
}

func TestParseTree(t *testing.T) {
	n, err := Parse("((a.x) == 1)")
	if err != nil {
		t.Fatal(err)
	}
	if n.Kind != KindCmp || n.Op != "==" || n.Text != "(a.x) == 1" || n.Left.Text != "a.x" || n.Left.Kind != KindField {
		t.Errorf("unexpected tree %+v", n)
	}
	n, err = Parse(" count(count.count)\t<\n1 ")
	if err != nil {
		t.Fatal(err)
	}
	if n.Text != "count(count.count)\t<\n1" || n.Left.Stage != "count" || n.Left.Outcome != "count" || n.Right.Int != 1 {
		t.Errorf("unexpected tree %+v", n)
	}
}

func TestReferences(t *testing.T) {
	n, err := Parse(`count(check.fail) < 3 and a.ok and inputs.repo.owner == "x" and attempts(check) < 2 and inputs.repo.owner != "y" and not (b.c.d == count(check.fail))`)
	if err != nil {
		t.Fatal(err)
	}
	got := References(n)
	want := Refs{
		Stages: []string{"check", "a", "b"},
		Inputs: []string{"repo.owner"},
		Terms: []Term{
			{Kind: KindCount, Stage: "check", Name: "fail"},
			{Kind: KindField, Stage: "a", Name: "ok"},
			{Kind: KindAttempts, Stage: "check"},
			{Kind: KindField, Stage: "b", Name: "c.d"},
			{Kind: KindCount, Stage: "check", Name: "fail"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("References = %+v\nwant %+v", got, want)
	}
	n, _ = Parse("true")
	got = References(n)
	if got.Stages == nil || got.Inputs == nil || len(got.Stages)+len(got.Inputs)+len(got.Terms) != 0 {
		t.Errorf("References(true) = %#v, want empty non-nil lists", got)
	}
}

func TestBounds(t *testing.T) {
	cases := []struct {
		src  string
		want []Bound
	}{
		{"count(check.fail) < 3", []Bound{{Kind: KindCount, Stage: "check", Outcome: "fail", Max: 2}}},
		{"count(check.fail) <= 3", []Bound{{Kind: KindCount, Stage: "check", Outcome: "fail", Max: 3}}},
		{"attempts(draft) < 4", []Bound{{Kind: KindAttempts, Stage: "draft", Max: 3}}},
		{"3 > count(check.fail)", []Bound{{Kind: KindCount, Stage: "check", Outcome: "fail", Max: 2}}},
		{"3 >= count(check.fail)", []Bound{{Kind: KindCount, Stage: "check", Outcome: "fail", Max: 3}}},
		{`count(a.x) < 2 and (inputs.m == "f" and attempts(d) <= 5)`, []Bound{{Kind: KindCount, Stage: "a", Outcome: "x", Max: 1}, {Kind: KindAttempts, Stage: "d", Max: 5}}},
		{"count(a.x) < 3 or a.ok", []Bound{}},
		{"not (count(a.x) < 3)", []Bound{}},
		{"count(a.x) < 3 and (a.ok or attempts(d) < 2)", []Bound{{Kind: KindCount, Stage: "a", Outcome: "x", Max: 2}}},
		{"count(a.x) > 3", []Bound{}},
		{"count(a.x) < inputs.n", []Bound{}},
		{"count(a.x) == 3", []Bound{}},
		{"count(a.x) < 0", []Bound{{Kind: KindCount, Stage: "a", Outcome: "x", Max: -1}}},
		{"1 < 2", []Bound{}},
	}
	for _, tc := range cases {
		n, err := Parse(tc.src)
		if err != nil {
			t.Fatal(err)
		}
		if got := Bounds(n); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Bounds(%q) = %+v, want %+v", tc.src, got, tc.want)
		}
	}
}
