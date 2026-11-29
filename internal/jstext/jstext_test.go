package jstext

import "testing"

func TestIsSpaceIsJavaScriptsSet(t *testing.T) {
	space := []rune{'\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2000, 0x2005, 0x200A, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF}
	for _, r := range space {
		if !IsSpace(r) {
			t.Errorf("IsSpace(%U) = false", r)
		}
	}
	// U+0085 and U+180E are white space to Go's unicode package or to old
	// engines, not to JavaScript; U+200B is a zero-width space, not white
	// space.
	for _, r := range []rune{'a', 0x85, 0x180E, 0x1FFF, 0x200B, 0xFFFE} {
		if IsSpace(r) {
			t.Errorf("IsSpace(%U) = true", r)
		}
	}
}

func TestTrim(t *testing.T) {
	if got := Trim("\ufeff\u2028 a b\u3000\t"); got != "a b" {
		t.Errorf("Trim = %q", got)
	}
	if got := Trim("\u0085a\u0085"); got != "\u0085a\u0085" {
		t.Errorf("Trim removed U+0085: %q", got)
	}
}
