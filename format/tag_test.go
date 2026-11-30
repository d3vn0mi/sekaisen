package format

import (
	"fmt"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The non-specific tag `!` makes a plain scalar a string. The wanted values
// are the reference parser's.
func TestNonSpecificTagIsAString(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"title: ! 123\n", "{\"title\":\"123\"}"},
		{"a: &x ! 123\nb: *x\n", "{\"a\":\"123\",\"b\":\"123\"}"},
		{"- ! 1\n- !  true\n", "[\"1\",\"true\"]"},
		{"{t: ! 1, u: !\t2}\n", "{\"t\":\"1\",\"u\":\"2\"}"},
		{"\u00e9: ! 7\n", "{\"\u00e9\":\"7\"}"},
		{"\ufeffa: ! 7\n", "{\"a\":\"7\"}"},
		{"a: !\n  5\n", "{\"a\":\"5\"}"},
		{"a: !\n", "{\"a\":\"\"}"},
		{"a: !", "{\"a\":\"\"}"},
		{"? ! 1\n: v\n", "{\"1\":\"v\"}"},
		{"a:\r\n  ! 1\r\n", "{\"a\":\"1\"}"},
		{"a: ! null\n", "{\"a\":\"null\"}"},
		{"a: ! ~\n", "{\"a\":\"~\"}"},
		{"a: ! -0.5\n", "{\"a\":\"-0.5\"}"},
		{"a: !  [1]\n", "{\"a\":[1]}"},
		{"a: ! &x 3\nb: *x\n", "{\"a\":\"3\",\"b\":\"3\"}"},
		{"a: &x\n  ! 3\n", "{\"a\":\"3\"}"},
		{"a: &x # c\n  ! 3\n", "{\"a\":\"3\"}"},
		{"a: 1 # q\u0085\ny: ! 4\n", "{\"a\":1,\"y\":\"4\"}"},
		{"x: \"q\u2028r\"\ny: ! 4\n", "{\"x\":\"q\u2028r\",\"y\":\"4\"}"},
		{"a: 1 # ! x\nb: ! 2\n", "{\"a\":1,\"b\":\"2\"}"},
		{"a: !!int 1\nb: ! 1\n", "{\"a\":1,\"b\":\"1\"}"},
		{"[! 1, ! 2]\n", "[\"1\",\"2\"]"},
		{"- - ! 1\n", "[[\"1\"]]"},
		{"a:\t! 1\n", "{\"a\":\"1\"}"},
		{"a: \"!\"\nb: 1\nc: x!y\n", "{\"a\":\"!\",\"b\":1,\"c\":\"x!y\"}"},
		{"a: \"\u00e9\u00e9\" \nb: ! 5\n", "{\"a\":\"\u00e9\u00e9\",\"b\":\"5\"}"},
		{"a: [1, 2]\nb: {c: ! 3}\n", "{\"a\":[1,2],\"b\":{\"c\":\"3\"}}"},
		{"b: ! 1\na: &x", "{\"b\":\"1\",\"a\":null}"},
	} {
		v, err := DecodeYAML([]byte(tc.in))
		if err != nil {
			t.Errorf("%q: %v", tc.in, err)
			continue
		}
		if got := valueJSON(t, v); got != tc.want {
			t.Errorf("%q\n got %s\nwant %s", tc.in, got, tc.want)
		}
	}
}

// The cursor crosses each character of the source once, however many
// scalars share a line.
func TestNonSpecificTagScanIsLinear(t *testing.T) {
	var b strings.Builder
	b.WriteString("{")
	for i := range 5000 {
		fmt.Fprintf(&b, "k%d: ! %d, ", i, i)
	}
	b.WriteString("z: 1}\n")
	src := []byte(b.String())
	c := newConverter()
	c.tags = newTagSource(src)
	var doc yaml.Node
	if err := yaml.Unmarshal(src, &doc); err != nil {
		t.Fatal(err)
	}
	v, err := c.value(doc.Content[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := v.(*Object).at("k4999"); got != "4999" {
		t.Errorf("k4999 = %#v", got)
	}
	if c.tags.stepped > len(src) {
		t.Errorf("stepped %d characters of %d", c.tags.stepped, len(src))
	}
	// A position before the cursor starts it again from the top; one past
	// the end of a line or the source is not found.
	s := newTagSource([]byte("a: ! 1\nb: 2\n"))
	if !s.nonSpecific(1, 4) || s.nonSpecific(2, 4) || !s.nonSpecific(1, 4) {
		t.Error("seeking back")
	}
	if s.nonSpecific(1, 40) || s.nonSpecific(9, 1) {
		t.Error("found a position the source does not have")
	}
	if newTagSource([]byte("a: 1\n")) != nil || newTagSource([]byte("\xff\xfea\x00!\x00")) != nil {
		t.Error("a source without '!', or in UTF-16, is read")
	}
}

func TestLoadReadsANonSpecificTagAsAString(t *testing.T) {
	src := "format: 1\nid: p\nversion: 1\ntitle: ! 123\nx-n: ! 456\nstart: a\nstages:\n  a: {type: end, status: completed}\n"
	l, err := LoadBytes("/demo/pipeline.yaml", []byte(src), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Problems) > 0 || l.Def.Title == nil || *l.Def.Title != "123" {
		t.Fatalf("problems %q, title %v", l.Problems, l.Def.Title)
	}
	if got := l.Def.Extensions.at("x-n"); got != "456" {
		t.Errorf("x-n = %#v, want the string 456", got)
	}
}
