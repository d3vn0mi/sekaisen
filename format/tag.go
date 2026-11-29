package format

import (
	"bytes"
	"unicode/utf8"
)

// The YAML parser drops the non-specific tag "!", so `a: ! 123` reaches the
// converter as a plain 123. The reference parser reads such a scalar as a
// string, the meaning YAML gives "!". A node's line and column point at the
// start of its properties (an anchor and a tag, in either order), so the
// converter reads the source there to tell the two apart.

// tagSource finds a node's position in the source. Nodes are visited in
// source order, so a cursor that only moves forward finds them all in one
// pass over the bytes.
type tagSource struct {
	data      []byte
	start     int // the offset of line 1, column 1: after a byte order mark
	off       int // the cursor's offset
	line, col int // the cursor's position, both from 1, as the parser counts
	// stepped counts the characters the cursor has crossed; a test holds
	// it to one pass.
	stepped int
}

// newTagSource returns nil when the source has no "!" or is not UTF-8.
func newTagSource(data []byte) *tagSource {
	if bytes.IndexByte(data, '!') < 0 || bytes.HasPrefix(data, []byte{0xFE, 0xFF}) || bytes.HasPrefix(data, []byte{0xFF, 0xFE}) {
		return nil
	}
	start := 0
	if bytes.HasPrefix(data, []byte("\xEF\xBB\xBF")) {
		start = 3
	}
	return &tagSource{data: data, start: start, off: start, line: 1, col: 1}
}

// lineBreak is the length of the line break at the start of b, 0 for none.
// The parser counts CR LF as one break and CR, LF, NEL, LS and PS each as
// one.
func lineBreak(b []byte) int {
	switch {
	case bytes.HasPrefix(b, []byte("\r\n")):
		return 2
	case len(b) > 0 && (b[0] == '\r' || b[0] == '\n'):
		return 1
	case bytes.HasPrefix(b, []byte("\u0085")):
		return 2
	case bytes.HasPrefix(b, []byte(" ")), bytes.HasPrefix(b, []byte(" ")):
		return 3
	}
	return 0
}

// seek moves the cursor to line and column and returns its offset; false
// when the source has no such position.
func (s *tagSource) seek(line, col int) (int, bool) {
	if line < s.line || (line == s.line && col < s.col) {
		s.off, s.line, s.col = s.start, 1, 1
	}
	for s.line < line || (s.line == line && s.col < col) {
		if s.off >= len(s.data) {
			return 0, false
		}
		s.stepped++
		if n := lineBreak(s.data[s.off:]); n > 0 {
			s.off += n
			s.line++
			s.col = 1
			continue
		}
		_, size := utf8.DecodeRune(s.data[s.off:])
		s.off += size
		s.col++
	}
	return s.off, s.line == line && s.col == col
}

// nonSpecific reports whether the properties at line and column hold the
// tag "!" alone: "!" followed by white space, a line break or the end.
func (s *tagSource) nonSpecific(line, col int) bool {
	off, ok := s.seek(line, col)
	if !ok {
		return false
	}
	d := s.data
	for off < len(d) {
		switch d[off] {
		case '!':
			return off+1 == len(d) || d[off+1] == ' ' || d[off+1] == '\t' || lineBreak(d[off+1:]) > 0
		case '&':
			off++
			for off < len(d) && isAnchorChar(d[off]) {
				off++
			}
			off = skipSeparation(d, off)
		default:
			return false
		}
	}
	return false
}

// isAnchorChar reports whether c can be part of an anchor name as the
// parser reads one.
func isAnchorChar(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c == '-'
}

// skipSeparation skips white space, line breaks and comments.
func skipSeparation(d []byte, off int) int {
	for off < len(d) {
		switch {
		case d[off] == ' ' || d[off] == '\t':
			off++
		case lineBreak(d[off:]) > 0:
			off += lineBreak(d[off:])
		case d[off] == '#':
			for off < len(d) && lineBreak(d[off:]) == 0 {
				off++
			}
		default:
			return off
		}
	}
	return off
}
