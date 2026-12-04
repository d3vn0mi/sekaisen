package cli

import (
	"testing"
	"unicode/utf8"
)

func TestPrintableControlCharacters(t *testing.T) {
	for r := rune(0); r <= 0xA0; r++ {
		want := string(r)
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			want = " "
		case r < 0x20 || (r >= 0x7F && r <= 0x9F):
			want = ""
		}
		if got := Printable("a" + string(r) + "b"); got != "a"+want+"b" {
			t.Errorf("Printable(%U) = %q, want %q", r, got, "a"+want+"b")
		}
	}
}

func TestPrintableText(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"plain text", "plain text"},
		{"line\r\nnext\tcolumn", "line  next column"},
		{"\x1b[31mred\x1b[0m", "[31mred[0m"},
		{"é → ✓ 𝄞 \u2028 \ufeff", "é → ✓ 𝄞 \u2028 \ufeff"},
		// A lone surrogate in WTF-8 is written as U+FFFD, as Node.js
		// writes one to a UTF-8 stream.
		{"a\xed\xa0\x80b", "a\ufffdb"},
		{"a\xed\xbf\xbfb", "a\ufffdb"},
		// Two halves of a pair, each in WTF-8, are the character they
		// stand for.
		{"\xed\xa0\xb4\xed\xb4\x9e", "𝄞"},
		// Bytes that are not UTF-8: one U+FFFD for each longest start of a
		// valid sequence.
		{"a\xffb", "a\ufffdb"},
		{"\xe2\x82A", "\ufffdA"},
		{"\xc2", "\ufffd"},
		// C1 controls written as UTF-8 are dropped; their lone bytes are not
		// UTF-8 and are replaced.
		{"a\u0085\u009bb", "ab"},
		{"a\x85b", "a\ufffdb"},
	} {
		got := Printable(c.in)
		if got != c.want {
			t.Errorf("Printable(%q) = %q, want %q", c.in, got, c.want)
		}
		if !utf8.ValidString(got) {
			t.Errorf("Printable(%q) = %q is not UTF-8", c.in, got)
		}
	}
}
