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
	// At the bound a string is still built.
	if v, err := minimalFields(context.Background(), schema(t, `{"type":"string","minLength":100000}`)); err != nil || v != strings.Repeat("x", 100000) {
		t.Errorf("at the bound: %v", err)
	}
}
