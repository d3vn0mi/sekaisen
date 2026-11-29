package format

import (
	"encoding/json"
	"testing"
)

type score int

type label string

// Ordinary Go values validate as the JSON they stand for, the same as the
// decoded value would.
func TestValidateAcceptsGoValues(t *testing.T) {
	obj := `{type: object, required: [a], properties: {a: {type: integer}}}`
	for _, v := range []any{
		map[string]any{"a": 1},
		map[string]int{"a": 1},
		map[string]any{"a": int64(1)},
		map[string]any{"a": uint8(1)},
		map[string]any{"a": float32(1)},
		map[string]any{"a": json.Number("1")},
		map[string]any{"a": score(1)},
	} {
		wantProblems(t, validate(t, obj, v))
	}
	wantProblems(t, validate(t, obj, map[string]any{"a": 1.5}), "/a: must be integer")
	wantProblems(t, validate(t, obj, map[string]any{}), "/a: is required")

	for _, v := range []any{3, int8(3), int16(3), int32(3), int64(3), uint(3), uint16(3), uint32(3), uint64(3), uintptr(3), float32(3), json.Number("3"), json.Number("3e0")} {
		wantProblems(t, validate(t, `{type: integer, minimum: 3, maximum: 3}`, v))
	}
	// A float32 stands for the number encoding/json writes for it, its
	// shortest form at 32-bit precision, not its widened bits.
	for _, sch := range []string{`{const: 0.1}`, `{maximum: 0.1}`, `{enum: [0.1]}`, `{minimum: 0.1}`} {
		wantProblems(t, validate(t, sch, float32(0.1)))
	}
	wantProblems(t, validate(t, `{const: 16777217}`, float32(16777217)), ": must equal 16777217")
	wantProblems(t, validate(t, `{const: 16777216}`, float32(16777217)))
	wantProblems(t, validate(t, `{const: 0.30000001192092896}`, float64(float32(0.3))))
	type ratio float64
	wantProblems(t, validate(t, `{const: 0.1}`, ratio(0.1)))
	for _, n := range []string{"-0.5", "1e400", "0", "-0", "12.5E-3"} {
		if _, err := ValidateJSON(sch(t, `{}`), json.Number(n), ""); err != nil {
			t.Errorf("json.Number(%q): %v", n, err)
		}
	}
	wantProblems(t, validate(t, `{type: string, enum: [x]}`, label("x")))
	wantProblems(t, validate(t, `{type: array, items: {type: integer}}`, []int{1, 2}))
	wantProblems(t, validate(t, `{type: array, items: {type: string}}`, [2]string{"a", "b"}))
	wantProblems(t, validate(t, `{type: array, items: {type: string}}`, []any{"a", 1}), "/1: must be string")
	wantProblems(t, validate(t, `{const: {a: [1, {b: true}]}}`, map[string]any{"a": []any{1, map[string]bool{"b": true}}}))
	wantProblems(t, validate(t, `{enum: [[1, 2]]}`, []uint{1, 2}))
	// Inside a decoded object or array too.
	o := NewObject()
	o.Set("a", 7)
	wantProblems(t, validate(t, obj, o))
	wantProblems(t, validate(t, `{items: {type: integer}}`, []any{int32(1)}))
	o = NewObject()
	o.Set("1", "kept")
	o.Set("k", true)
	o.Set("n", uint(4))
	if got, err := plainValue(o, ""); err != nil || string(mustJSON(t, got)) != `{"1":"kept","k":true,"n":4}` || got == any(o) {
		t.Errorf("converted object: %v, %v", got, err)
	}
	if got, _ := plainValue(o, ""); o.at("n") != uint(4) || got.(*Object).at("n") != 4.0 {
		t.Error("conversion changed the object it was given")
	}
	type flag bool
	wantProblems(t, validate(t, `{const: true}`, flag(true)))
	wantProblems(t, validate(t, `{type: object}`, (*Object)(nil)), ": must be object")
	wantProblems(t, validate(t, `{type: array}`, []any(nil)))
	// A nil slice is an empty array and a nil map an empty object, as a
	// nil []any already is.
	wantProblems(t, validate(t, `{type: array, maxItems: 0}`, []int(nil)))
	wantProblems(t, validate(t, `{type: object, additionalProperties: false}`, map[string]int(nil)))
}

// A map has no order of its own: its keys are taken in sorted order, then
// placed as a JavaScript object places them, array indices first.
func TestValidateGoMapKeyOrder(t *testing.T) {
	m := map[string]any{"b": 1, "a": 1, "10": 1, "2": 1, "c": 1}
	for range 20 {
		wantProblems(t, validate(t, `{additionalProperties: false}`, m),
			"/2: unexpected property", "/10: unexpected property", "/a: unexpected property", "/b: unexpected property", "/c: unexpected property")
	}
}

func TestValidateRefusesOtherGoValues(t *testing.T) {
	c := struct{}{}
	one := 1
	bad := NewObject()
	bad.Set("a", 1.0)
	bad.Set("b", func() {})
	for _, tc := range []struct {
		v  any
		re string
	}{
		{c, `^/x: unsupported value of Go type struct \{\}$`},
		{&one, `^/x: unsupported value of Go type \*int$`},
		{map[int]any{1: 1}, `^/x: unsupported value of Go type map\[int\]interface \{\}$`},
		{[]byte("ab"), `^/x: unsupported value of Go type \[\]uint8$`},
		{map[string]any{"a/b": []any{1, make(chan int)}}, `^/x/a~1b/1: unsupported value of Go type chan int$`},
		{json.Number("x"), `^/x: json.Number "x" is not a number$`},
		{json.Number("+1"), `^/x: json.Number "\+1" is not a number$`},
		{json.Number("NaN"), `^/x: json.Number "NaN" is not a number$`},
		{json.Number("Inf"), `^/x: json.Number "Inf" is not a number$`},
		{json.Number("0x1p-2"), `^/x: json.Number "0x1p-2" is not a number$`},
		{json.Number("01"), `^/x: json.Number "01" is not a number$`},
		{json.Number("1."), `^/x: json.Number "1\." is not a number$`},
		{json.Number(".5"), `^/x: json.Number "\.5" is not a number$`},
		{json.Number("1_0"), `^/x: json.Number "1_0" is not a number$`},
		{json.Number(""), `^/x: json.Number "" is not a number$`},
		{json.RawMessage(`1`), `^/x: unsupported value of Go type (json\.RawMessage|jsontext\.Value)$`},
		{bad, `^/x/b: unsupported value of Go type func\(\)$`},
	} {
		_, err := ValidateJSON(sch(t, `{}`), tc.v, "/x")
		wantError(t, err, tc.re)
	}
}

// A value that holds itself cannot be written as JSON; one that holds the
// same value twice is converted once.
func TestValidateGoValueCycles(t *testing.T) {
	loop := []any{nil}
	loop[0] = loop
	_, err := ValidateJSON(sch(t, `{}`), loop, "")
	wantError(t, err, `^/0: value holds itself$`)

	m := map[string]any{}
	m["m"] = m
	_, err = ValidateJSON(sch(t, `{}`), m, "")
	wantError(t, err, `^/m: value holds itself$`)

	// 2^60 paths through 60 levels, each level converted once.
	var v any = 1
	for range 60 {
		v = []any{v, v}
	}
	wantProblems(t, validate(t, `{type: array}`, v))
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
