// Package jstext holds the text rules sekaisen shares with JavaScript, the
// language of the reference implementation, so that every package applies
// the same ones.
package jstext

import "strings"

// IsSpace reports whether r is white space or a line terminator as
// JavaScript's `\s`, `trim` and `trimEnd` count it. unicode.IsSpace and Go's
// `\s` differ: the first has U+0085 and lacks U+FEFF, the second is ASCII.
func IsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// Trim removes leading and trailing white space as JavaScript's trim does.
func Trim(s string) string {
	return strings.TrimFunc(s, IsSpace)
}
