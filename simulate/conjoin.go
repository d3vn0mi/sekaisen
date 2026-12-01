package simulate

import (
	"bytes"
	"math"
	"slices"

	"github.com/d3vn0mi/sekaisen/format"
)

// conjoin returns schemas that each hold where both a and b hold: lower
// bounds take the larger, upper bounds the smaller, required joins, enum
// intersects, properties and items conjoin recursively. Any other keyword
// both give differently cannot be joined, so each side's value is offered
// in turn (b's first) and the caller keeps the variant whose value the
// whole schema accepts.
func conjoin(a, b *format.Object) []*format.Object {
	keys := a.Keys()
	for _, k := range b.Keys() {
		if !a.Has(k) {
			keys = append(keys, k)
		}
	}
	out := []*format.Object{format.NewObject()}
	for _, key := range keys {
		x, inA := a.Get(key)
		y, inB := b.Get(key)
		options := joinKeyword(key, x, inA, y, inB)
		next := make([]*format.Object, 0, len(out)*len(options))
		for _, s := range out {
			for _, v := range options {
				one := clone(s)
				one.Set(key, v)
				next = append(next, one)
			}
		}
		out = next[:min(len(next), maxVariants)]
	}
	return out
}

// joinKeyword is the values a keyword may take in the conjunction of two
// schemas.
func joinKeyword(key string, a any, inA bool, b any, inB bool) []any {
	if !inA {
		return []any{b}
	}
	if !inB {
		return []any{a}
	}
	if slices.Contains(lowerBounds, key) || slices.Contains(upperBounds, key) {
		x, _ := a.(float64)
		y, _ := b.(float64)
		if slices.Contains(lowerBounds, key) {
			return []any{math.Max(x, y)}
		}
		return []any{math.Min(x, y)}
	}
	switch key {
	case "required":
		x, _ := a.([]any)
		y, _ := b.([]any)
		names := slices.Clone(x)
		for _, n := range y {
			if !slices.ContainsFunc(names, func(m any) bool { return m == n }) {
				names = append(names, n)
			}
		}
		return []any{names}
	case "enum":
		x, _ := a.([]any)
		y, _ := b.([]any)
		both := []any{}
		for _, v := range x {
			if slices.ContainsFunc(y, func(w any) bool { return same(v, w) }) {
				both = append(both, v)
			}
		}
		return []any{both}
	case "items":
		return asValues(conjoin(schemaOf(a), schemaOf(b)))
	case "properties":
		return asValues(joinProperties(schemaOf(a), schemaOf(b)))
	}
	if same(a, b) {
		return []any{a}
	}
	return []any{b, a}
}

// joinProperties joins two property maps name by name, a shared name's
// schemas conjoined.
func joinProperties(a, b *format.Object) []*format.Object {
	merged := clone(a)
	for k, v := range b.All() {
		merged.Set(k, v)
	}
	out := []*format.Object{merged}
	for name, x := range a.All() {
		y, ok := b.Get(name)
		if !ok {
			continue
		}
		variants := conjoin(schemaOf(x), schemaOf(y))
		next := make([]*format.Object, 0, len(out)*len(variants))
		for _, m := range out {
			for _, v := range variants {
				one := clone(m)
				one.Set(name, v)
				next = append(next, one)
			}
		}
		out = next[:min(len(next), maxVariants)]
	}
	return out
}

// same is whether two values write the same JSON.
func same(a, b any) bool {
	x, errX := format.EncodeJSON(a)
	y, errY := format.EncodeJSON(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}
