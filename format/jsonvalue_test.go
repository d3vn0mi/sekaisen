package format

import (
	"encoding/json"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// jsonValueRow is one row of the json-values golden: JSON text, and what
// JSON.stringify(JSON.parse(text)) gave with its length in UTF-8 bytes.
type jsonValueRow struct {
	Case      string `json:"case"`
	Text      string `json:"text"`
	Stringify string `json:"stringify"`
	Bytes     int    `json:"bytes"`
}

// TestEncodeJSONStringify reads every text of the json-values golden with
// DecodeJSON and writes it back with EncodeJSON, which must give what
// JSON.stringify gave, byte for byte: key order, duplicate keys, <, >, &,
// U+2028 and U+2029 raw, lone surrogates escaped, -0, exponent forms and
// deep nesting. A second round trip changes nothing.
func TestEncodeJSONStringify(t *testing.T) {
	b, err := os.ReadFile("../testdata/ts-golden/json-values.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []jsonValueRow
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 54 {
		t.Errorf("%d rows, want 54", len(rows))
	}
	for _, r := range rows {
		t.Run(r.Case, func(t *testing.T) {
			v, err := DecodeJSON([]byte(r.Text))
			if err != nil {
				t.Fatal(err)
			}
			out, err := EncodeJSON(v)
			if err != nil {
				t.Fatal(err)
			}
			if string(out) != r.Stringify {
				t.Errorf("EncodeJSON = %q, want %q", out, r.Stringify)
			}
			if len(out) != r.Bytes {
				t.Errorf("%d bytes, want %d", len(out), r.Bytes)
			}
			again, err := DecodeJSON(out)
			if err != nil {
				t.Fatal(err)
			}
			if out2, err := EncodeJSON(again); err != nil || string(out2) != string(out) {
				t.Errorf("second round trip %q, %v", out2, err)
			}
		})
	}
}

func decodeJSON(t *testing.T, text string) any {
	t.Helper()
	v, err := DecodeJSON([]byte(text))
	if err != nil {
		t.Fatalf("DecodeJSON(%q): %v", text, err)
	}
	return v
}

func TestDecodeJSONKeyOrder(t *testing.T) {
	o := decodeJSON(t, `{"b":1,"2":2,"10":3,"a":{"z":0,"1":1},"b":4,"10":5}`).(*Object)
	if got := o.Keys(); !slices.Equal(got, []string{"2", "10", "b", "a"}) {
		t.Errorf("keys %q", got)
	}
	if v, _ := o.Get("b"); v != 4.0 {
		t.Errorf("b = %v", v)
	}
	if v, _ := o.Get("10"); v != 5.0 {
		t.Errorf("10 = %v", v)
	}
	inner := o.at("a").(*Object)
	if got := inner.Keys(); !slices.Equal(got, []string{"1", "z"}) {
		t.Errorf("inner keys %q", got)
	}
	// Set after decoding keeps the JavaScript order too.
	o.Set("0", true)
	o.Set("c", true)
	if got := o.Keys(); !slices.Equal(got, []string{"0", "2", "10", "b", "a", "c"}) {
		t.Errorf("keys after Set %q", got)
	}
	out, err := EncodeJSON(o)
	if err != nil || string(out) != `{"0":true,"2":2,"10":5,"b":4,"a":{"1":1,"z":0},"c":true}` {
		t.Errorf("EncodeJSON = %s, %v", out, err)
	}
}

func TestDecodeJSONValues(t *testing.T) {
	for _, c := range []struct {
		text string
		want any
	}{
		{`true`, true},
		{`false`, false},
		{`null`, nil},
		{`"x"`, "x"},
		{`0`, 0.0},
		{`-12.5e+2`, -1250.0},
		{`1E-2`, 0.01},
		{`1e400`, math.Inf(1)},
		{`-1e400`, math.Inf(-1)},
		{`2e-400`, 0.0},
		{`"\"\\\/\b\f\n\r\t"`, "\"\\/\b\f\n\r\t"},
		{`"\u00e9\u20AC"`, "é€"},
		{`"\ud83d\ude00"`, "😀"},
		{`"\ud800"`, "\xed\xa0\x80"},
		{`"\udc00\ud800"`, "\xed\xb0\x80\xed\xa0\x80"},
		{`"\ud83dA"`, "\xed\xa0\xbdA"},
		{`"\ud83d\\"`, "\xed\xa0\xbd\\"},
		{"\"\xe2\x82A\"", "�A"},
		{"\"\xed\xa0\x80\"", "���"},
		{"\"\xff\"", "�"},
		{"\"�\"", "�"},
		{" \t\r\n1 \t\r\n", 1.0},
	} {
		got, err := DecodeJSON([]byte(c.text))
		if err != nil {
			t.Errorf("DecodeJSON(%q): %v", c.text, err)
			continue
		}
		if f, ok := c.want.(float64); ok {
			if g, ok := got.(float64); !ok || g != f || math.Signbit(g) != math.Signbit(f) {
				t.Errorf("DecodeJSON(%q) = %v, want %v", c.text, got, c.want)
			}
			continue
		}
		if got != c.want {
			t.Errorf("DecodeJSON(%q) = %q, want %q", c.text, got, c.want)
		}
	}
	if v := decodeJSON(t, `-0`).(float64); v != 0 || !math.Signbit(v) {
		t.Errorf("-0 decodes as %v", v)
	}
	if v := decodeJSON(t, `[]`).([]any); v == nil || len(v) != 0 {
		t.Errorf("[] decodes as %#v", v)
	}
	if v := decodeJSON(t, `{}`).(*Object); v == nil || v.Len() != 0 {
		t.Errorf("{} decodes as %#v", v)
	}
}

// The grammar is JSON's and nothing more, as in JSON.parse.
func TestDecodeJSONRefuses(t *testing.T) {
	for _, c := range []struct{ text, err string }{
		{``, `unexpected end of input`},
		{`  `, `unexpected end of input`},
		{`01`, `at byte 1: unexpected '1'`},
		{`[01]`, `at byte 2: unexpected '1'`},
		{`+1`, `at byte 0: unexpected '+'`},
		{`.5`, `at byte 0: unexpected '.'`},
		{`1.`, `unexpected end of input`},
		{`1.e2`, `at byte 2: unexpected 'e'`},
		{`1e`, `unexpected end of input`},
		{`1e+`, `unexpected end of input`},
		{`-`, `unexpected end of input`},
		{`-a`, `at byte 1: unexpected 'a'`},
		{`NaN`, `at byte 0: unexpected 'N'`},
		{`Infinity`, `at byte 0: unexpected 'I'`},
		{`[1,]`, `at byte 3: unexpected ']'`},
		{`{"a":1,}`, `at byte 7: unexpected '}'`},
		{`[1 2]`, `at byte 3: unexpected '2'`},
		{`{"a" 1}`, `at byte 5: unexpected '1'`},
		{`{"a":1 "b":2}`, `at byte 7: unexpected '"'`},
		{`{a:1}`, `at byte 1: unexpected 'a'`},
		{`{'a':1}`, `at byte 1: unexpected '\''`},
		{`[`, `unexpected end of input`},
		{`[1`, `unexpected end of input`},
		{`{`, `unexpected end of input`},
		{`{"a"`, `unexpected end of input`},
		{`{"a":`, `unexpected end of input`},
		{`{"a":1`, `unexpected end of input`},
		{`"abc`, `unexpected end of input`},
		{`"\`, `unexpected end of input`},
		{`"\x"`, `at byte 2: bad escape \x`},
		{`"\u12"`, `bad \u escape`},
		{`"\u12`, `unexpected end of input`},
		{`"\u12g4"`, `bad \u escape`},
		{`"\ud83d\u12"`, `bad \u escape`},
		{"\"a\tb\"", `at byte 2: control character '\t' in a string`},
		{"\"\x00\"", `control character '\x00' in a string`},
		{`tru`, `unexpected end of input`},
		{`trUe`, `at byte 2: unexpected 'U'`},
		{`nul`, `unexpected end of input`},
		{`falsy`, `at byte 4: unexpected 'y'`},
		{`1 2`, `at byte 2: unexpected '2'`},
		{`{} x`, `at byte 3: unexpected 'x'`},
		{"\uFEFF1", `at byte 0: unexpected '\ufeff'`},
		{"\v1", `at byte 0: unexpected '\v'`},
		{"\f1", `at byte 0: unexpected '\f'`},
		{"\u00a01", `at byte 0: unexpected '\u00a0'`},
		{"\xff", `at byte 0: unexpected '�'`},
		{`/* */1`, `at byte 0: unexpected '/'`},
	} {
		_, err := DecodeJSON([]byte(c.text))
		if err == nil || !strings.Contains(err.Error(), c.err) || !strings.HasPrefix(err.Error(), "invalid JSON") {
			t.Errorf("DecodeJSON(%q) error %v, want %s", c.text, err, c.err)
		}
	}
}

// A value nested MaxJSONDepth levels deep decodes, validates and encodes;
// one level more is refused.
func TestDecodeJSONDepth(t *testing.T) {
	deep := strings.Repeat("[", MaxJSONDepth) + strings.Repeat("]", MaxJSONDepth)
	v := decodeJSON(t, deep)
	out, err := EncodeJSON(v)
	if err != nil || string(out) != deep {
		t.Errorf("EncodeJSON of %d levels: %v", MaxJSONDepth, err)
	}
	wantProblems(t, validate(t, `{type: array, items: {type: array}}`, v))
	wantProblems(t, validate(t, `{type: object}`, v), ": must be object")
	objects := strings.Repeat(`{"a":`, MaxJSONDepth) + "1" + strings.Repeat("}", MaxJSONDepth)
	o := decodeJSON(t, objects)
	wantProblems(t, validate(t, `{required: [b]}`, o), "/b: is required")
	if out, err := EncodeJSON(o); err != nil || string(out) != objects {
		t.Errorf("EncodeJSON of %d object levels: %v", MaxJSONDepth, err)
	}
	for _, c := range []struct{ text, at string }{{"[" + deep + "]", "100000"}, {`{"a":` + deep + "}", "100004"}} {
		_, err := DecodeJSON([]byte(c.text))
		if err == nil || err.Error() != "invalid JSON at byte "+c.at+": nested deeper than 100000 levels" {
			t.Errorf("error %v", err)
		}
	}
}

func TestEncodeJSONPlainValues(t *testing.T) {
	type named string
	for _, c := range []struct {
		v    any
		want string
	}{
		{map[string]any{"b": 1, "a": []int{1, 2}, "10": nil, "2": uint8(3)}, `{"2":3,"10":null,"a":[1,2],"b":1}`},
		{[]string{"<>&", "  "}, "[\"<>&\",\"  \"]"},
		{named("x"), `"x"`},
		{float32(0.1), `0.1`},
		{json.Number("1e400"), `null`},
		{math.NaN(), `null`},
		{math.Inf(-1), `null`},
		{math.Copysign(0, -1), `0`},
		{1e21, `1e+21`},
		{1e-7, `1e-7`},
		{[2]bool{true, false}, `[true,false]`},
		{[]any(nil), `[]`},
		{map[string]int(nil), `{}`},
		{(*Object)(nil), `null`},
		{"\xed\xa0\xbd\xed\xb8\x80", `"😀"`},
		{"\xed\xb8\x80", `"\ude00"`},
		{"a\x00\x1f\x7f", `"a\u0000\u001f` + "\x7f" + `"`},
		{"\xe2\x82", "\"�\""},
		{"\xff\xfe", "\"��\""},
	} {
		out, err := EncodeJSON(c.v)
		if err != nil || string(out) != c.want {
			t.Errorf("EncodeJSON(%#v) = %s, %v; want %s", c.v, out, err, c.want)
		}
		if !utf8.Valid(out) {
			t.Errorf("EncodeJSON(%#v) is not UTF-8", c.v)
		}
	}
	self := []any{nil}
	self[0] = self
	for _, c := range []struct {
		v   any
		err string
	}{
		{map[int]string{1: "a"}, ": unsupported value of Go type map[int]string"},
		{[]any{make(chan int)}, "/0: unsupported value of Go type chan int"},
		{map[string]any{"a/b": []byte("x")}, "/a~1b: unsupported value of Go type []uint8"},
		{json.Number("+1"), `: json.Number "+1" is not a number`},
		{self, "/0: value holds itself"},
	} {
		if _, err := EncodeJSON(c.v); err == nil || err.Error() != c.err {
			t.Errorf("EncodeJSON(%T) error %v, want %s", c.v, err, c.err)
		}
	}
}

// A lone surrogate decoded from JSON is one character to the validator, as
// it is to JavaScript: one for the length keywords, one code unit for a
// pattern.
func TestValidateLoneSurrogate(t *testing.T) {
	v := decodeJSON(t, `"\ud800"`)
	wantProblems(t, validate(t, `{maxLength: 1, minLength: 1, pattern: "^.$"}`, v))
	wantProblems(t, validate(t, `{maxLength: 0}`, v), ": must have at most 0 characters")
	pair := decodeJSON(t, `"\ud83d\ude00"`)
	wantProblems(t, validate(t, `{maxLength: 1, pattern: "^..$"}`, pair))
}

// FuzzDecodeJSON holds DecodeJSON to JSON's grammar, as encoding/json's
// Valid states it independently, and EncodeJSON to a fixed point: what it
// writes decodes and writes back the same.
func FuzzDecodeJSON(f *testing.F) {
	b, err := os.ReadFile("../testdata/ts-golden/json-values.json")
	if err != nil {
		f.Fatal(err)
	}
	var rows []jsonValueRow
	if err := json.Unmarshal(b, &rows); err != nil {
		f.Fatal(err)
	}
	for _, r := range rows {
		f.Add([]byte(r.Text))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := DecodeJSON(data)
		if (err == nil) != json.Valid(data) {
			if err != nil && strings.Contains(err.Error(), "nested deeper") {
				return
			}
			t.Fatalf("DecodeJSON error %v, json.Valid %v", err, json.Valid(data))
		}
		if err != nil {
			return
		}
		out, err := EncodeJSON(v)
		if err != nil || !utf8.Valid(out) || !json.Valid(out) {
			t.Fatalf("EncodeJSON = %q, %v", out, err)
		}
		again, err := DecodeJSON(out)
		if err != nil {
			t.Fatal(err)
		}
		if out2, err := EncodeJSON(again); err != nil || string(out2) != string(out) {
			t.Fatalf("not a fixed point: %q then %q", out, out2)
		}
	})
}
