package engine

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
)

// detailValue is the value of key in a transition's detail, or nil when
// the detail is not an object holding it.
func detailValue(detail json.RawMessage, key string) any {
	if detail == nil {
		return nil
	}
	v, err := format.DecodeJSON(detail)
	if err != nil {
		return nil
	}
	o, ok := v.(*format.Object)
	if !ok || o == nil {
		return nil
	}
	got, _ := o.Get(key)
	return got
}

// stableJSON is v written as JSON with every object's keys sorted, so two
// values that differ only in key order write the same text.
func stableJSON(v any) (string, error) {
	var b strings.Builder
	err := writeStable(&b, v)
	return b.String(), err
}

func writeStable(b *strings.Builder, v any) error {
	switch v := v.(type) {
	case []any:
		b.WriteByte('[')
		for i, x := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeStable(b, x); err != nil {
				return err
			}
		}
		b.WriteByte(']')
		return nil
	case *format.Object:
		if v == nil {
			b.WriteString("null")
			return nil
		}
		keys := slices.Sorted(slices.Values(v.Keys()))
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			key, err := format.EncodeJSON(k)
			if err != nil {
				return err
			}
			b.Write(key)
			b.WriteByte(':')
			x, _ := v.Get(k)
			if err := writeStable(b, x); err != nil {
				return err
			}
		}
		b.WriteByte('}')
		return nil
	}
	text, err := format.EncodeJSON(v)
	b.Write(text)
	return err
}
