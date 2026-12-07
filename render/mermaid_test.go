package render

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/d3vn0mi/sekaisen/format"
)

func TestFlattenUsesJavaScriptWhiteSpace(t *testing.T) {
	// U+FEFF and U+2028 are white space to JavaScript; U+0085 is not.
	got := flatten("a\ufeff\u2028 \tb\u0085c\u00a0\u00a0d")
	if want := "a b\u0085c d"; got != want {
		t.Errorf("flatten = %q, want %q", got, want)
	}
	if g := guardText("\ufeff  x \u3000\n"); g != "x" {
		t.Errorf("guardText trims to %q, want x", g)
	}
}

func TestGuardCutCountsUTF16Units(t *testing.T) {
	prefix := strings.Repeat("a", 59)
	// The emoji is two units: units 59 and 60. The cut keeps 60 units, so
	// the pair is split and the lone high surrogate is written as U+FFFD,
	// as Node does.
	if got, want := guardText(prefix+"🚀"+"b"), prefix+"�…"; got != want {
		t.Errorf("split pair: got %q, want %q", got, want)
	}
	// An emoji ending exactly at unit 60 survives whole.
	whole := strings.Repeat("a", 58) + "🚀"
	if got := guardText(whole + "b"); got != whole+"…" {
		t.Errorf("whole pair: got %q", got)
	}
	// 60 units is not cut, 61 is.
	if got := guardText(strings.Repeat("a", 60)); strings.Contains(got, "…") {
		t.Errorf("60 units were cut: %q", got)
	}
	if got := guardText(strings.Repeat("a", 61)); !strings.HasSuffix(got, "…") || utf8.RuneCountInString(got) != 61 {
		t.Errorf("61 units: got %q", got)
	}
	// 31 emoji are 62 units: the cut keeps 30 of them.
	if got, want := guardText(strings.Repeat("🚀", 31)), strings.Repeat("🚀", 30)+"…"; got != want {
		t.Errorf("emoji run: got %q, want %q", got, want)
	}
}

func TestStateIDsStayDistinct(t *testing.T) {
	got := stateIDs([]string{"a-b", "a_b", "a-b-c"})
	if got["a-b"] != "s_a_b" || got["a_b"] != "s_a_b_2" || got["a-b-c"] != "s_a_b_c" {
		t.Errorf("ids = %v", got)
	}
	if s := sanitize("é🚀"); s != "___" {
		t.Errorf("sanitize = %q, want three underscores (one unit, two units)", s)
	}
}

func TestQuote(t *testing.T) {
	if got, want := quote("a;\n\n\"b\""), "a#59; #quot;b#quot;"; got != want {
		t.Errorf("quote = %q, want %q", got, want)
	}
}

func TestTakenEdgeMarksAndCurrent(t *testing.T) {
	l, err := format.Load("../testdata/fixtures/defs/review-loop/pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	d := l.Def
	// An unknown current stage and an unknown taken id change nothing.
	if Mermaid(d, Options{Current: "nope", Taken: map[string]bool{"x.y": true}}) != Mermaid(d, Options{}) {
		t.Error("unknown current or taken id changed the diagram")
	}
	out := Mermaid(d, Options{Current: d.Start})
	if !strings.Contains(out, "  class s_"+d.Start+" current\n") {
		t.Errorf("no current class:\n%s", out)
	}
}

func loadText(t *testing.T, src string) *format.Definition {
	t.Helper()
	l, err := format.LoadBytes("/p/pipeline.yaml", []byte(src), func(string) ([]byte, error) { return nil, errors.New("no briefs") })
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Problems) > 0 {
		t.Fatalf("problems: %q", l.Problems)
	}
	return l.Def
}

// The diagrams below are the reference's output for the same text.
func TestEmptyOnCancelDrawsNoCancelState(t *testing.T) {
	d := loadText(t, "format: 1\nid: p\nversion: 1\nstart: a\non_cancel: \"\"\nstages:\n  a: {type: end, status: completed}\n")
	want := "stateDiagram-v2\n  state \"a (end)\" as s_a\n  [*] --> s_a\n  s_a --> [*] : completed\n" +
		"  classDef current fill:#fde68a,stroke:#b45309,stroke-width:2px\n  classDef taken fill:#d1fae5,stroke:#047857\n"
	if got := Mermaid(d, Options{}); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestMissingTargetIDIsSanitised(t *testing.T) {
	// The reference writes s_gone-1; the fallback id is sanitised like a
	// stage's, so a missing target cannot write Mermaid of its own.
	d := loadText(t, "format: 1\nid: p\nversion: 1\nstart: a\nstages:\n  a: {type: wait, for: 1m, next: gone-1}\n  z: {type: end, status: completed}\n")
	want := "stateDiagram-v2\n  state \"a (wait)\" as s_a\n  state \"z (end)\" as s_z\n  [*] --> s_a\n  s_a --> s_gone_1\n  s_z --> [*] : completed\n" +
		"  classDef current fill:#fde68a,stroke:#b45309,stroke-width:2px\n  classDef taken fill:#d1fae5,stroke:#047857\n"
	if got := Mermaid(d, Options{}); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}

	inject := "zz\n%%{init: {'securityLevel': 'loose'}}%%\n  click s_a href \"javascript:alert(1)\""
	d = loadText(t, "format: 1\nid: p\nversion: 1\nstart: "+strconv.Quote("x\ny")+"\nstages:\n  a: {type: wait, for: 1m, next: "+strconv.Quote(inject)+"}\n")
	got := Mermaid(d, Options{})
	if !strings.Contains(got, "  [*] --> s_x_y\n") {
		t.Errorf("missing start not sanitised:\n%s", got)
	}
	if strings.Contains(got, "%%") || strings.Contains(got, "\n  click") {
		t.Errorf("a missing target wrote Mermaid of its own:\n%s", got)
	}
	if n := strings.Count(got, "\n"); n != 6 {
		t.Errorf("%d lines, want 6:\n%s", n, got)
	}
}
