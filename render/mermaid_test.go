package render

import (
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
	l, err := format.Load("../test/fixtures/defs/review-loop/pipeline.yaml")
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
