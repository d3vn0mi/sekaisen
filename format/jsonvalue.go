package format

import (
	"errors"
	"fmt"
	"slices"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/d3vn0mi/sekaisen/internal/jstext"
)

// MaxJSONDepth bounds how deeply the arrays and objects of a JSON text
// DecodeJSON reads may nest. JavaScript's JSON.parse has no such bound; it
// keeps a deeper text from exhausting the stack of the code that walks the
// value afterwards, whose overflow would end the process. It lies well past
// the depth of any 64 KiB text, the most fields a completion may carry.
const MaxJSONDepth = 100_000

// DecodeJSON reads one JSON text as JavaScript's JSON.parse reads it, into
// the decoded set: nil, bool, float64, string, []any and *Object. The bytes
// are read as UTF-8, a sequence that is not UTF-8 as U+FFFD, as a JavaScript
// host decodes a file. Numbers are float64, rounded to the nearest; one past
// the range is an infinity and one below it zero. Objects keep JavaScript's
// key order (see Object), and a key given twice keeps its first position and
// takes its last value. An escaped surrogate without its partner is kept in
// its three-byte form (see jstext.DecodeRune), so EncodeJSON writes it back.
//
// The grammar is JSON's: no comments, trailing commas, leading zeros, plus
// signs, single quotes, or raw control characters in a string, and white
// space is only space, tab, line feed and carriage return. Text that breaks
// it, an empty text, text after the value, and nesting deeper than
// MaxJSONDepth are errors.
func DecodeJSON(data []byte) (any, error) {
	d := &jsonDecoder{data: data}
	d.space()
	v, err := d.value(0)
	if err != nil {
		return nil, err
	}
	d.space()
	if d.pos < len(d.data) {
		return nil, d.unexpected()
	}
	return v, nil
}

// EncodeJSON writes v as JavaScript's JSON.stringify writes it, without
// indentation: an object's keys in its order, numbers in JavaScript's
// shortest form (-0 as 0, NaN and the infinities as null), and strings with
// only the quote, the backslash, control characters and lone surrogates
// escaped; encoding/json would also escape <, >, &, U+2028 and U+2029. V is a
// decoded value or an ordinary Go value read as ValidateJSON reads one, and
// the error is the one ValidateJSON gives for a value it cannot read.
func EncodeJSON(v any) ([]byte, error) {
	plain, err := plainValue(v, "")
	if err != nil {
		return nil, err
	}
	return appendValue(nil, plain)
}

type jsonDecoder struct {
	data []byte
	pos  int
}

func (d *jsonDecoder) errorf(format string, args ...any) error {
	return fmt.Errorf("invalid JSON at byte %d: "+format, append([]any{d.pos}, args...)...)
}

var errJSONEnd = errors.New("invalid JSON: unexpected end of input")

// unexpected is the error for the byte at pos, or for the end.
func (d *jsonDecoder) unexpected() error {
	if d.pos >= len(d.data) {
		return errJSONEnd
	}
	r, _ := jstext.DecodeUTF8(string(d.data[d.pos:min(d.pos+utf8.UTFMax, len(d.data))]))
	return d.errorf("unexpected %q", r)
}

func (d *jsonDecoder) space() {
	for d.pos < len(d.data) {
		switch d.data[d.pos] {
		case ' ', '\t', '\n', '\r':
			d.pos++
		default:
			return
		}
	}
}

// literal consumes word, which the byte at pos begins.
func (d *jsonDecoder) literal(word string, v any) (any, error) {
	for i := 0; i < len(word); i++ {
		if d.pos >= len(d.data) {
			return nil, errJSONEnd
		}
		if d.data[d.pos] != word[i] {
			return nil, d.unexpected()
		}
		d.pos++
	}
	return v, nil
}

// value reads the value at pos, nested depth levels deep.
func (d *jsonDecoder) value(depth int) (any, error) {
	if d.pos >= len(d.data) {
		return nil, errJSONEnd
	}
	switch c := d.data[d.pos]; {
	case c == '{' || c == '[':
		if depth >= MaxJSONDepth {
			return nil, d.errorf("nested deeper than %d levels", MaxJSONDepth)
		}
		d.pos++
		if c == '{' {
			return d.object(depth + 1)
		}
		return d.array(depth + 1)
	case c == '"':
		return d.string()
	case c == 't':
		return d.literal("true", true)
	case c == 'f':
		return d.literal("false", false)
	case c == 'n':
		return d.literal("null", nil)
	case c == '-' || c >= '0' && c <= '9':
		return d.number()
	}
	return nil, d.unexpected()
}

func (d *jsonDecoder) array(depth int) (any, error) {
	out := []any{}
	d.space()
	if d.pos < len(d.data) && d.data[d.pos] == ']' {
		d.pos++
		return out, nil
	}
	for {
		d.space()
		v, err := d.value(depth)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		d.space()
		if d.pos >= len(d.data) {
			return nil, errJSONEnd
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
		case ']':
			d.pos++
			return out, nil
		default:
			return nil, d.unexpected()
		}
	}
}

func (d *jsonDecoder) object(depth int) (any, error) {
	out := NewObject()
	// Array-index keys are ordered once at the end, as the YAML decoder
	// orders them; Set would insert each in place.
	var indices []string
	d.space()
	if d.pos < len(d.data) && d.data[d.pos] == '}' {
		d.pos++
		return out, nil
	}
	for {
		d.space()
		if d.pos >= len(d.data) {
			return nil, errJSONEnd
		}
		if d.data[d.pos] != '"' {
			return nil, d.unexpected()
		}
		key, err := d.string()
		if err != nil {
			return nil, err
		}
		d.space()
		if d.pos >= len(d.data) {
			return nil, errJSONEnd
		}
		if d.data[d.pos] != ':' {
			return nil, d.unexpected()
		}
		d.pos++
		d.space()
		v, err := d.value(depth)
		if err != nil {
			return nil, err
		}
		k := key.(string)
		if _, exists := out.vals[k]; !exists {
			if _, isIndex := arrayIndex(k); isIndex {
				indices = append(indices, k)
			} else {
				out.keys = append(out.keys, k)
			}
		}
		out.vals[k] = v
		d.space()
		if d.pos >= len(d.data) {
			return nil, errJSONEnd
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
		case '}':
			d.pos++
			slices.SortFunc(indices, func(a, b string) int {
				m, _ := arrayIndex(a)
				n, _ := arrayIndex(b)
				switch {
				case m < n:
					return -1
				case m > n:
					return 1
				}
				return 0
			})
			out.keys = append(indices, out.keys...)
			out.nIndex = len(indices)
			return out, nil
		default:
			return nil, d.unexpected()
		}
	}
}

// number reads a number by JSON's grammar:
// -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?
func (d *jsonDecoder) number() (any, error) {
	start := d.pos
	if d.data[d.pos] == '-' {
		d.pos++
	}
	digits := func() error {
		n := d.pos
		for d.pos < len(d.data) && d.data[d.pos] >= '0' && d.data[d.pos] <= '9' {
			d.pos++
		}
		if d.pos == n {
			return d.unexpected()
		}
		return nil
	}
	if d.pos < len(d.data) && d.data[d.pos] == '0' {
		d.pos++
	} else if err := digits(); err != nil {
		return nil, err
	}
	if d.pos < len(d.data) && d.data[d.pos] == '.' {
		d.pos++
		if err := digits(); err != nil {
			return nil, err
		}
	}
	if d.pos < len(d.data) && (d.data[d.pos] == 'e' || d.data[d.pos] == 'E') {
		d.pos++
		if d.pos < len(d.data) && (d.data[d.pos] == '+' || d.data[d.pos] == '-') {
			d.pos++
		}
		if err := digits(); err != nil {
			return nil, err
		}
	}
	// The grammar has been checked, so the only error left is a range one,
	// for which ParseFloat returns the infinity or zero JavaScript gives.
	return parseDecimal(string(d.data[start:d.pos])), nil
}

// string reads the string whose opening quote is at pos.
func (d *jsonDecoder) string() (any, error) {
	d.pos++
	var b []byte
	for {
		// Copy the run of plain bytes up to the next quote, backslash or
		// control character.
		run := d.pos
		for d.pos < len(d.data) {
			c := d.data[d.pos]
			if c == '"' || c == '\\' || c < 0x20 {
				break
			}
			d.pos++
		}
		b = appendUTF8(b, d.data[run:d.pos])
		if d.pos >= len(d.data) {
			return nil, errJSONEnd
		}
		switch c := d.data[d.pos]; {
		case c == '"':
			d.pos++
			return string(b), nil
		case c < 0x20:
			return nil, d.errorf("control character %q in a string", rune(c))
		}
		var err error
		if b, err = d.escape(b); err != nil {
			return nil, err
		}
	}
}

// escape appends the character the escape at pos stands for.
func (d *jsonDecoder) escape(b []byte) ([]byte, error) {
	d.pos++
	if d.pos >= len(d.data) {
		return nil, errJSONEnd
	}
	c := d.data[d.pos]
	d.pos++
	switch c {
	case '"', '\\', '/':
		return append(b, c), nil
	case 'b':
		return append(b, '\b'), nil
	case 'f':
		return append(b, '\f'), nil
	case 'n':
		return append(b, '\n'), nil
	case 'r':
		return append(b, '\r'), nil
	case 't':
		return append(b, '\t'), nil
	case 'u':
		u, err := d.hex4()
		if err != nil {
			return nil, err
		}
		if u < 0xD800 || u > 0xDFFF {
			return utf8.AppendRune(b, u), nil
		}
		// A high surrogate followed by an escaped low one is one character.
		if u < 0xDC00 && d.pos+1 < len(d.data) && d.data[d.pos] == '\\' && d.data[d.pos+1] == 'u' {
			save := d.pos
			d.pos += 2
			lo, err := d.hex4()
			if err != nil {
				return nil, err
			}
			if lo >= 0xDC00 && lo <= 0xDFFF {
				return utf8.AppendRune(b, utf16.DecodeRune(u, lo)), nil
			}
			d.pos = save
		}
		return jstext.AppendSurrogate(b, u), nil
	}
	d.pos--
	return nil, d.errorf("bad escape \\%c", c)
}

// hex4 reads the four hexadecimal digits of a \u escape.
func (d *jsonDecoder) hex4() (rune, error) {
	if d.pos+4 > len(d.data) {
		for d.pos < len(d.data) {
			if _, ok := hexDigit(d.data[d.pos]); !ok {
				return 0, d.errorf("bad \\u escape")
			}
			d.pos++
		}
		return 0, errJSONEnd
	}
	var u rune
	for range 4 {
		n, ok := hexDigit(d.data[d.pos])
		if !ok {
			return 0, d.errorf("bad \\u escape")
		}
		u = u<<4 | n
		d.pos++
	}
	return u, nil
}

func hexDigit(c byte) (rune, bool) {
	switch {
	case c >= '0' && c <= '9':
		return rune(c - '0'), true
	case c >= 'a' && c <= 'f':
		return rune(c-'a') + 10, true
	case c >= 'A' && c <= 'F':
		return rune(c-'A') + 10, true
	}
	return 0, false
}

// appendUTF8 appends raw, replacing each sequence that is not UTF-8 (a
// surrogate's three-byte form among them) with U+FFFD.
func appendUTF8(b, raw []byte) []byte {
	if utf8.Valid(raw) {
		return append(b, raw...)
	}
	for s := string(raw); len(s) > 0; {
		r, n := jstext.DecodeUTF8(s)
		b = utf8.AppendRune(b, r)
		s = s[n:]
	}
	return b
}
