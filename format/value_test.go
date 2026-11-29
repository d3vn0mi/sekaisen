package format

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Each case was checked against the reference parser: the decoded value
// written as JSON, or that the document is refused.
func TestDecodeYAML(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"a: 0777", `{"a":777}`},
		{"a: 0o17", `{"a":15}`},
		{"a: 0x1F", `{"a":31}`},
		{"a: 1_000", `{"a":"1_000"}`},
		{"a: 0b101", `{"a":"0b101"}`},
		{"a: 2024-01-01", `{"a":"2024-01-01"}`},
		{"a: 1e3", `{"a":1000}`},
		{"a: .5", `{"a":0.5}`},
		{"a: 1.", `{"a":1}`},
		{"a: +12", `{"a":12}`},
		{"a: -0", `{"a":0}`},
		{"a: .inf", `{"a":null}`},
		{"a: -.Inf", `{"a":null}`},
		{"a: .NaN", `{"a":null}`},
		{"a: ~", `{"a":null}`},
		{"a:", `{"a":null}`},
		{"a: Null", `{"a":null}`},
		{"a: yes", `{"a":"yes"}`},
		{"a: TRUE", `{"a":true}`},
		{"a: !!str 12", `{"a":"12"}`},
		{"a: '12'", `{"a":"12"}`},
		{"a: !!int x", `{"a":"x"}`},
		{"a: !foo x", `{"a":"x"}`},
		{"a: |\n  12\n", `{"a":"12\n"}`},
		{"a: 123456789012345678901234", `{"a":1.2345678901234569e+23}`},
		{"a: [1e-6, 1.5e-7, 123e18, 1e21, -0.0, 0.1, 100]", `{"a":[0.000001,1.5e-7,123000000000000000000,1e+21,0,0.1,100]}`},
		{`a: "<&> \u0001\t"`, "{\"a\":\"<&> \\u0001\\t\"}"},
		{"{b: 1, 2: x, a: 2, 1: y, -1: w, 10: q, 4294967294: m, 4294967295: n, 007: o}",
			`{"1":"y","2":"x","7":"o","10":"q","4294967294":"m","b":1,"a":2,"-1":"w","4294967295":"n"}`},
		{"{0.5: a, 1e3: b, .inf: c, .nan: d}", `{"1000":"b","0.5":"a","Infinity":"c","NaN":"d"}`},
		{"{1: a, '1': b}", `{"1":"b"}`},
		{"{null: a, true: b, <<: c}", `{"":"a","true":"b","<<":"c"}`},
		{"a: [&x 1, *x]", `{"a":[1,1]}`},
		{"a: &a []\nb: [" + strings.Repeat("*a,", 199) + "*a]", `{"a":[],"b":[` + strings.Repeat("[],", 199) + `[]]}`},
		{"a: &a x\nb: [" + strings.Repeat("*a,", 98) + "*a]", `{"a":"x","b":[` + strings.Repeat(`"x",`, 98) + `"x"]}`},
		{"", "null"},
		{"# only a comment\n", "null"},
		{"- 1", "[1]"},
	} {
		v, err := decodeYAML([]byte(tc.in))
		if err != nil {
			t.Errorf("%q: %v", tc.in, err)
			continue
		}
		if got := valueJSON(t, v); got != tc.want {
			t.Errorf("%q\n got %s\nwant %s", tc.in, got, tc.want)
		}
	}
}

func TestDecodeYAMLRefuses(t *testing.T) {
	aliases := func(anchor, alias string, n int) string {
		return anchor + "\nb: [" + strings.Repeat(alias+",", n-1) + alias + "]\n"
	}
	for _, tc := range []struct{ in, want string }{
		{"start: a\nstart: b\n", "map keys must be unique"},
		{"{1: a, 1.0: b}", "map keys must be unique"},
		{"{b: 1, 1: y, 01: z}", "map keys must be unique"},
		{"a: 1\n---\nb: 2\n", "source contains multiple documents"},
		{aliases("a: &a x", "*a", 100), "excessive alias count indicates a resource exhaustion attack"},
		{aliases("a: &a {k: v}", "*a", 100), "excessive alias count indicates a resource exhaustion attack"},
		// b weighs 3 (a's anchor and two aliases), so 33 uses of b are too many.
		{"a: &a x\nb: &b [*a, *a]\nc: [" + strings.Repeat("*b,", 32) + "*b]", "excessive alias count indicates a resource exhaustion attack"},
		{"a: [", "yaml: "},
		// The reference parser accepts these two, building a circular value
		// and a key "[ a ]"; the Go loader refuses them.
		{"a: &x [*x]", "an alias refers to the node that holds it"},
		{"? [a]\n: b\n", "a mapping key must be a scalar"},
	} {
		_, err := decodeYAML([]byte(tc.in))
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%q: error %v, want %q", tc.in, err, tc.want)
		}
	}
	if _, err := decodeYAML([]byte("a: &a x\nb: &b [*a, *a]\nc: [" + strings.Repeat("*b,", 31) + "*b]")); err != nil {
		t.Errorf("32 uses of a weight-3 anchor: %v", err)
	}
	if _, err := decodeYAML([]byte("a: 1\n---\nb: 2\n")); !errors.Is(err, errMultipleDocuments) {
		t.Errorf("multiple documents: %v", err)
	}
}

func TestObjectOrder(t *testing.T) {
	o := NewObject()
	for _, k := range []string{"b", "10", "a", "2", "02", "-1", "4294967295", "0", "b"} {
		o.Set(k, k)
	}
	if got := strings.Join(o.Keys(), " "); got != "0 2 10 b a 02 -1 4294967295" {
		t.Errorf("keys %s", got)
	}
	if o.Len() != 8 {
		t.Errorf("len %d", o.Len())
	}
	o.Set("a", 1.0)
	if v, _ := o.Get("a"); v != 1.0 {
		t.Errorf("a = %v", v)
	}
	var keys []string
	for k := range o.All() {
		keys = append(keys, k)
		if k == "10" {
			break
		}
	}
	if strings.Join(keys, " ") != "0 2 10" {
		t.Errorf("All stopped at %v", keys)
	}
	var nilObj *Object
	if nilObj.Len() != 0 || nilObj.Has("a") || nilObj.Keys() != nil {
		t.Error("a nil object is not empty")
	}
	b, err := o.MarshalJSON()
	if err != nil || string(b) != `{"0":"0","2":"2","10":"10","b":"b","a":1,"02":"02","-1":"-1","4294967295":"4294967295"}` {
		t.Errorf("MarshalJSON %s %v", b, err)
	}
	if _, err := appendValue(nil, []any{1}); err == nil {
		t.Error("an int is not a decoded value")
	}
}

func TestMap(t *testing.T) {
	var m Map[int]
	m.Set("b", 1)
	m.Set("a", 2)
	m.Set("b", 3)
	if got := strings.Join(m.Keys(), " "); got != "b a" || m.Len() != 2 {
		t.Errorf("keys %s", got)
	}
	if v, ok := m.Get("b"); !ok || v != 3 {
		t.Errorf("b = %v", v)
	}
	for k := range m.All() {
		if k != "b" {
			t.Errorf("first key %s", k)
		}
		break
	}
}

// A large mapping keeps JavaScript's key order, array-index keys first in
// ascending order, and builds it in n log n key comparisons: one map probe
// per key for duplicates and one sort of the index keys. The quadratic
// version compared every key with every earlier one (3.2 billion
// comparisons here) and inserted each index key in place. The count is
// exact for a given input, so the test does not depend on the machine.
func TestDecodeYAMLLargeMapping(t *testing.T) {
	const n = 40_000
	var mapping strings.Builder
	for i := n; i > 0; i-- {
		fmt.Fprintf(&mapping, "%d: v\nk%d: v\n", i, i)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(mapping.String()), &doc); err != nil {
		t.Fatal(err)
	}
	c := newConverter()
	v, err := c.value(doc.Content[0])
	if err != nil {
		t.Fatal(err)
	}
	keys := v.(*Object).Keys()
	if len(keys) != 2*n || keys[n] != "k"+strconv.Itoa(n) || keys[2*n-1] != "k1" {
		t.Errorf("%d keys, from %q", len(keys), keys[:3])
	}
	for i := range n {
		if keys[i] != strconv.Itoa(i+1) {
			t.Fatalf("key %d is %q", i, keys[i])
		}
	}
	// 2n duplicate checks, plus the sort of the n index keys: at least n-1
	// comparisons (so the keys are sorted, not placed one by one) and at
	// most about n log2 n (log2 40,000 is about 15.3).
	if least, most := 3*n-1, 2*n+2*n*16; c.keyComparisons < least || c.keyComparisons > most {
		t.Errorf("%d key comparisons, want between %d and %d", c.keyComparisons, least, most)
	}
}

// Decoding a mapping orders its keys as Object.Set does, member by member.
func TestDecodeYAMLMappingOrder(t *testing.T) {
	members := []struct {
		key string
		set string // the key as Set sees it
	}{
		{"b", "b"}, {"10", "10"}, {"a", "a"}, {"2", "2"}, {"'02'", "02"}, {"-1", "-1"},
		{"4294967295", "4294967295"}, {"0", "0"}, {"'2'", "2"}, {"~", ""}, {"''", ""},
		{"1.0", "1"}, {"0x10", "16"}, {".nan", "NaN"}, {".nan", "NaN"}, {"true", "true"},
	}
	var doc strings.Builder
	want := NewObject()
	for i, m := range members {
		fmt.Fprintf(&doc, "%s: %d\n", m.key, i)
		want.Set(m.set, float64(i))
	}
	v, err := decodeYAML([]byte(doc.String()))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := appendValue(nil, v)
	wantJSON, _ := appendValue(nil, want)
	if string(got) != string(wantJSON) {
		t.Errorf("decoded %s\nwant    %s", got, wantJSON)
	}
	// 1 and 1.0 are one key; so are 0 and -0.
	for _, dup := range []string{"1: a\n1.0: b\n", "0: a\n-0: b\n"} {
		if _, err := decodeYAML([]byte(dup)); err == nil || err.Error() != "map keys must be unique" {
			t.Errorf("%q: %v", dup, err)
		}
	}
}
