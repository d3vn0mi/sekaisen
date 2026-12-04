package cli

import (
	"strings"
	"unicode/utf8"

	"github.com/d3vn0mi/sekaisen/internal/jstext"
)

// Printable is text fit for a terminal: tab, LF and CR become a space; every
// other C0 and C1 control character (U+0000 to U+001F, U+007F to U+009F) is
// dropped, so a value from a store cannot move the cursor, clear the screen
// or recolour what follows. Everything else is kept.
//
// s is read by code point as JavaScript reads a string, since a value from a
// store may hold a lone surrogate in its three-byte WTF-8 form. The result
// is UTF-8: a lone surrogate is written as U+FFFD, as Node.js writes one to
// a UTF-8 stream, and so is each run of bytes that is not UTF-8.
func Printable(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for len(s) > 0 {
		r, n := jstext.DecodeRune(s)
		s = s[n:]
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			b.WriteByte(' ')
		case r < 0x20 || (r >= 0x7F && r <= 0x9F):
		case r >= 0xD800 && r <= 0xDFFF:
			b.WriteRune(utf8.RuneError)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
