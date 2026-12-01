package simulate

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
)

// refChain is a schema whose search for a minimal value doubles at each of
// n definitions: each is an anyOf of two refs to the next, and the last is
// leaf.
func refChain(n int, leaf string) string {
	var b strings.Builder
	b.WriteString(`{"$ref":"#/$defs/d0","$defs":{`)
	for i := range n {
		next := `{"$ref":"#/$defs/d` + strconv.Itoa(i+1) + `"}`
		b.WriteString(`"d` + strconv.Itoa(i) + `":{"anyOf":[` + next + `,` + next + `]},`)
	}
	b.WriteString(`"d` + strconv.Itoa(n) + `":` + leaf + `}}`)
	return b.String()
}

// The search for a minimal value is bounded by steps, as a validation is,
// and stops when its context ends.
func TestMinimalFieldsBound(t *testing.T) {
	want := "the value: minimal value search too large (over 100000 steps)"
	if _, err := minimalFields(context.Background(), schema(t, refChain(30, `{"type":"string","pattern":"^y"}`))); err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := minimalFields(ctx, schema(t, refChain(30, `{"type":"string","pattern":"^y"}`))); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: err = %v", err)
	}
	// A small schema is far from the bound.
	if v, err := minimalFields(context.Background(), schema(t, refChain(8, `{"type":"string"}`))); err != nil || v != "x" {
		t.Errorf("small: %v %v", v, err)
	}
}

// A length or a count past the bound is refused before anything that size
// is built, with the bound's own error, even beside a branch that would
// do.
func TestMinimalFieldsHuge(t *testing.T) {
	want := "the value: minimal value search too large (over 100000 steps)"
	for _, src := range []string{
		`{"type":"array","minItems":1e12,"items":{}}`,
		`{"type":"string","minLength":1e11}`,
		`{"type":"string","minLength":100001}`,
		`{"anyOf":[{"type":"string","minLength":1e11},{"type":"boolean"}]}`,
	} {
		if _, err := minimalFields(context.Background(), schema(t, src)); err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %q", src, err, want)
		}
	}
	// Within the bound a string is still built.
	if v, err := minimalFields(context.Background(), schema(t, `{"type":"string","minLength":99999}`)); err != nil || v != strings.Repeat("x", 99999) {
		t.Errorf("within the bound: %v", err)
	}
}

// What a minimal value builds counts against the same budget as its
// steps: each item of an array, and each character of a string, so sizes
// each within the bound do not multiply past it.
func TestMinimalFieldsSizeCounted(t *testing.T) {
	for _, c := range []struct{ src, want string }{
		{`{"type":"array","minItems":100000,"items":{"type":"array","minItems":100000,"items":{}}}`, "the value"},
		{`{"type":"array","minItems":100000,"items":{"type":"string","minLength":100000}}`, "the value"},
		{`{"type":"array","minItems":10,"items":{"type":"array","minItems":10000,"items":{}}}`, ""},
		{`{"type":"array","minItems":1000,"items":{"type":"string","minLength":100000}}`, "field 0"},
		{`{"type":"array","minItems":10,"items":{"type":"string","minLength":10000}}`, "field 9"},
	} {
		// An empty want stands for any field of the value.
		want := c.want + ": minimal value search too large (over 100000 steps)"
		_, err := minimalFields(context.Background(), schema(t, c.src))
		if err == nil || c.want != "" && err.Error() != want || c.want == "" && !strings.HasPrefix(err.Error(), "field ") || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", c.src, err, want)
		}
	}
	// Well within the bound the value is built as before.
	v, err := minimalFields(context.Background(), schema(t, `{"type":"array","minItems":3,"items":{"type":"string","minLength":2}}`))
	if items, _ := v.([]any); err != nil || len(items) != 3 || items[2] != "xx" {
		t.Errorf("small: %v %v", v, err)
	}
}
