package jstext

import (
	"unicode/utf16"
	"unicode/utf8"
)

// A JavaScript string is a sequence of UTF-16 code units and may hold a
// surrogate that has no partner, which UTF-8 cannot write. Such a lone
// surrogate is kept in a Go string as its three-byte generalised UTF-8 form
// (WTF-8): 0xED, then 0xA0 to 0xBF, then a continuation byte. Every function
// here reads that form as the surrogate it stands for, so a value decoded
// from JSON keeps its text exactly.

// DecodeRune decodes the first character of s as JavaScript sees it. It
// returns a lone surrogate (U+D800 to U+DFFF) for its three-byte form, and
// the character a high and a low surrogate stand for when the two forms
// follow each other, as joining two JavaScript strings pairs them. A byte
// sequence that is not UTF-8 is U+FFFD, consuming the longest start of a
// valid sequence (at least one byte), as a UTF-8 decoder in a browser or
// Node.js does. An empty s gives (utf8.RuneError, 0).
func DecodeRune(s string) (rune, int) {
	if hi, ok := surrogate(s); ok {
		if hi < 0xDC00 {
			if lo, ok := surrogate(s[3:]); ok && lo >= 0xDC00 {
				return utf16.DecodeRune(hi, lo), 6
			}
		}
		return hi, 3
	}
	return DecodeUTF8(s)
}

// DecodeUTF8 is utf8.DecodeRuneInString, except that an invalid sequence
// consumes the longest start of a valid one, as a browser's or Node.js's
// UTF-8 decoder does, rather than one byte. So "\xe2\x82A" gives one
// U+FFFD and then "A". A surrogate's three-byte form is invalid UTF-8.
func DecodeUTF8(s string) (rune, int) {
	r, n := utf8.DecodeRuneInString(s)
	if r != utf8.RuneError || n != 1 {
		return r, n
	}
	return utf8.RuneError, invalidLen(s)
}

// invalidLen is how many bytes of s, whose first sequence is not UTF-8, one
// U+FFFD replaces: the lead byte and the continuation bytes that could still
// have begun a valid sequence.
func invalidLen(s string) int {
	lo, hi := byte(0x80), byte(0xBF)
	need := 0
	switch b := s[0]; {
	case b >= 0xC2 && b <= 0xDF:
		need = 2
	case b == 0xE0:
		need, lo = 3, 0xA0
	case b == 0xED:
		need, hi = 3, 0x9F
	case b >= 0xE1 && b <= 0xEF:
		need = 3
	case b == 0xF0:
		need, lo = 4, 0x90
	case b >= 0xF1 && b <= 0xF3:
		need = 4
	case b == 0xF4:
		need, hi = 4, 0x8F
	default:
		return 1
	}
	n := 1
	for n < need && n < len(s) && s[n] >= lo && s[n] <= hi {
		lo, hi = 0x80, 0xBF
		n++
	}
	return n
}

// surrogate reads the three-byte form of a surrogate at the start of s.
func surrogate(s string) (rune, bool) {
	if len(s) < 3 || s[0] != 0xED || s[1] < 0xA0 || s[1] > 0xBF || s[2] < 0x80 || s[2] > 0xBF {
		return 0, false
	}
	return 0xD000 | rune(s[1]&0x3F)<<6 | rune(s[2]&0x3F), true
}

// AppendSurrogate appends the three-byte form of the lone surrogate u
// (U+D800 to U+DFFF); any other u appends U+FFFD.
func AppendSurrogate(b []byte, u rune) []byte {
	if u < 0xD800 || u > 0xDFFF {
		return utf8.AppendRune(b, utf8.RuneError)
	}
	low := u & 0xFFF
	return append(b, 0xED, 0x80|byte(low>>6), 0x80|byte(low&0x3F))
}

// Units is s as UTF-16 code units, one rune per unit: a character outside
// the Basic Multilingual Plane becomes its two surrogates, a lone surrogate
// stays one unit.
func Units(s string) []rune {
	out := make([]rune, 0, len(s))
	for len(s) > 0 {
		r, n := DecodeRune(s)
		s = s[n:]
		if r >= 0x10000 {
			hi, lo := utf16.EncodeRune(r)
			out = append(out, hi, lo)
			continue
		}
		out = append(out, r)
	}
	return out
}

// UnitLen is JavaScript's length of s: its count of UTF-16 code units.
func UnitLen(s string) int {
	n := 0
	for len(s) > 0 {
		r, size := DecodeRune(s)
		s = s[size:]
		n++
		if r >= 0x10000 {
			n++
		}
	}
	return n
}

// CodePointLen is the count of code points JavaScript iterates in s
// ([...s].length): a pair of surrogates is one, and so is a lone one.
func CodePointLen(s string) int {
	n := 0
	for len(s) > 0 {
		_, size := DecodeRune(s)
		s = s[size:]
		n++
	}
	return n
}
