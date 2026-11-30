package jstext

import (
	"slices"
	"testing"
	"unicode/utf8"
)

// The three-byte forms of U+D83D (a high surrogate) and U+DE00 (a low one).
const (
	high = "\xed\xa0\xbd"
	low  = "\xed\xb8\x80"
)

func TestDecodeRune(t *testing.T) {
	for _, c := range []struct {
		s    string
		r    rune
		size int
	}{
		{"", utf8.RuneError, 0},
		{"a", 'a', 1},
		{"é", 'é', 2},
		{"😀", 0x1F600, 4},
		{high, 0xD83D, 3},
		{low, 0xDE00, 3},
		{high + low, 0x1F600, 6},
		{low + high, 0xDE00, 3},
		{high + high, 0xD83D, 3},
		{high + "x", 0xD83D, 3},
		{"\xed\xa0", utf8.RuneError, 1}, // cut short: ED allows only 80 to 9F next
		{"\xe2\x82A", utf8.RuneError, 2},
		{"\xe2\x82", utf8.RuneError, 2},
		{"\xe0\x80", utf8.RuneError, 1}, // overlong
		{"\xf0\x9f\x98", utf8.RuneError, 3},
		{"\xf0\x8f", utf8.RuneError, 1},
		{"\xf4\x90", utf8.RuneError, 1}, // past U+10FFFF
		{"\xf4\x8f\xbf", utf8.RuneError, 3},
		{"\xf1\x80", utf8.RuneError, 2},
		{"\xe1\x80", utf8.RuneError, 2},
		{"\xc2", utf8.RuneError, 1},
		{"\x80", utf8.RuneError, 1},
		{"\xff", utf8.RuneError, 1},
		{"�", utf8.RuneError, 3},
	} {
		r, size := DecodeRune(c.s)
		if r != c.r || size != c.size {
			t.Errorf("DecodeRune(%q) = %U, %d; want %U, %d", c.s, r, size, c.r, c.size)
		}
	}
}

func TestDecodeUTF8RefusesSurrogates(t *testing.T) {
	if r, n := DecodeUTF8(high); r != utf8.RuneError || n != 1 {
		t.Errorf("DecodeUTF8(high) = %U, %d", r, n)
	}
}

func TestAppendSurrogate(t *testing.T) {
	for _, u := range []rune{0xD800, 0xD83D, 0xDBFF, 0xDC00, 0xDE00, 0xDFFF} {
		b := AppendSurrogate(nil, u)
		if r, n := DecodeRune(string(b)); r != u || n != 3 {
			t.Errorf("AppendSurrogate(%U) = %q, reads %U, %d", u, b, r, n)
		}
	}
	if got := string(AppendSurrogate(nil, 0xD83D)); got != high {
		t.Errorf("AppendSurrogate(U+D83D) = %q", got)
	}
}

func TestLengths(t *testing.T) {
	for _, c := range []struct {
		s             string
		units, points int
		unitSlice     []rune
	}{
		{"", 0, 0, []rune{}},
		{"ab", 2, 2, []rune{'a', 'b'}},
		{"é€", 2, 2, []rune{'é', '€'}},
		{"😀", 2, 1, []rune{0xD83D, 0xDE00}},
		{high, 1, 1, []rune{0xD83D}},
		{"x" + low + "y", 3, 3, []rune{'x', 0xDE00, 'y'}},
		{high + low, 2, 1, []rune{0xD83D, 0xDE00}},
		{low + high, 2, 2, []rune{0xDE00, 0xD83D}},
		{"\xff", 1, 1, []rune{0xFFFD}},
	} {
		if got := UnitLen(c.s); got != c.units {
			t.Errorf("UnitLen(%q) = %d, want %d", c.s, got, c.units)
		}
		if got := CodePointLen(c.s); got != c.points {
			t.Errorf("CodePointLen(%q) = %d, want %d", c.s, got, c.points)
		}
		if got := Units(c.s); !slices.Equal(got, c.unitSlice) {
			t.Errorf("Units(%q) = %U, want %U", c.s, got, c.unitSlice)
		}
	}
}

func TestAppendSurrogateRefusesOtherRunes(t *testing.T) {
	for _, r := range []rune{'a', 0xD7FF, 0xE000, 0x1F600} {
		if got := string(AppendSurrogate(nil, r)); got != "�" {
			t.Errorf("AppendSurrogate(%U) = %q", r, got)
		}
	}
}
