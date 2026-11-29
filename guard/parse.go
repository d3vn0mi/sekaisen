// Package guard is the guard language of a branch's `if`: it parses a guard
// into a tree, lists what the guard reads, finds the bounds the termination
// check counts, and evaluates a guard against a run.
//
// Positions and lengths are JavaScript string indices (UTF-16 code units),
// so error columns match the TypeScript reference. Invalid UTF-8 reads as
// U+FFFD, one code unit per bad byte. The package imports nothing from the
// module.
package guard

import (
	"strconv"
	"unicode/utf16"
)

// MaxLength is the longest accepted guard source, in UTF-16 code units (the
// length JavaScript reports).
const MaxLength = 1000

// MaxDepth is the deepest accepted nesting of parentheses and `not`.
const MaxDepth = 64

// maxSafeInt is 2^53 - 1, the largest integer a float64 holds exactly.
const maxSafeInt = 1<<53 - 1

// SyntaxError is a guard that does not parse.
type SyntaxError struct {
	Message string
	// Column is 1-based, in UTF-16 code units.
	Column int
}

func (e *SyntaxError) Error() string {
	return e.Message + " (column " + strconv.Itoa(e.Column) + ")"
}

func syntaxError(msg string, column int) error {
	return &SyntaxError{Message: msg, Column: column}
}

// Kind says what a node is.
type Kind string

// The node kinds, named as the TypeScript tree names them.
const (
	KindInt      Kind = "int"
	KindStr      Kind = "str"
	KindBool     Kind = "bool"
	KindCount    Kind = "count"
	KindAttempts Kind = "attempts"
	KindInput    Kind = "input"
	KindField    Kind = "field"
	KindNot      Kind = "not"
	KindAnd      Kind = "and"
	KindOr       Kind = "or"
	KindCmp      Kind = "cmp"
)

// Op is a comparison operator.
type Op string

// The comparison operators.
const (
	OpEq Op = "=="
	OpNe Op = "!="
	OpLt Op = "<"
	OpLe Op = "<="
	OpGt Op = ">"
	OpGe Op = ">="
)

// Node is one node of a parsed guard. Which fields are set depends on Kind.
type Node struct {
	Kind Kind
	// Text is the source this node was parsed from.
	Text string

	Int  int64  // int: below 2^53
	Str  string // str
	Bool bool   // bool

	Stage   string // count, attempts, field
	Outcome string // count
	Path    string // input: the dotted path after "inputs."
	Name    string // field: the dotted path after the stage

	Operand *Node   // not
	Terms   []*Node // and, or: two or more
	Op      Op      // cmp
	Left    *Node   // cmp
	Right   *Node   // cmp
}

type tokKind int

const (
	tokInt tokKind = iota
	tokStr
	tokID
	tokOp
	tokEOF
)

type token struct {
	kind tokKind
	// text is the identifier, operator or decoded string; num the integer.
	text    string
	num     int64
	at, end int
}

func isDigit(c uint16) bool { return c >= '0' && c <= '9' }

func isIdentStart(c uint16) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_'
}

func isIdentPart(c uint16) bool { return isIdentStart(c) || isDigit(c) || c == '-' }

func decode(u []uint16) string { return string(utf16.Decode(u)) }

func tokenize(src []uint16) ([]token, error) {
	var out []token
	i := 0
	for i < len(src) {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case isDigit(c):
			at := i
			var v int64
			for i < len(src) && isDigit(src[i]) {
				if v <= maxSafeInt {
					v = v*10 + int64(src[i]-'0')
				}
				i++
			}
			if v > maxSafeInt {
				return nil, syntaxError("integer too large", at+1)
			}
			out = append(out, token{kind: tokInt, num: v, at: at, end: i})
		case c == '"':
			at := i
			i++
			var v []uint16
			for {
				if i >= len(src) {
					return nil, syntaxError("unterminated string", at+1)
				}
				d := src[i]
				if d == '"' {
					i++
					break
				}
				if d == '\\' {
					if i+1 >= len(src) || src[i+1] != '"' && src[i+1] != '\\' {
						return nil, syntaxError("unknown escape", i+1)
					}
					v = append(v, src[i+1])
					i += 2
				} else {
					v = append(v, d)
					i++
				}
			}
			out = append(out, token{kind: tokStr, text: decode(v), at: at, end: i})
		case isIdentStart(c):
			at := i
			for i < len(src) && isIdentPart(src[i]) {
				i++
			}
			out = append(out, token{kind: tokID, text: decode(src[at:i]), at: at, end: i})
		default:
			if i+1 < len(src) && src[i+1] == '=' && (c == '=' || c == '!' || c == '<' || c == '>') {
				out = append(out, token{kind: tokOp, text: decode(src[i : i+2]), at: i, end: i + 2})
				i += 2
				continue
			}
			switch c {
			case '<', '>', '(', ')', '.', ',':
				out = append(out, token{kind: tokOp, text: string(rune(c)), at: i, end: i + 1})
				i++
			default:
				return nil, syntaxError("unexpected character "+jsonUnit(c), i+1)
			}
		}
	}
	out = append(out, token{kind: tokEOF, at: len(src), end: len(src)})
	return out, nil
}

// jsonUnit is JavaScript's JSON.stringify of a one-code-unit string: a lone
// surrogate and the control characters are escaped with lowercase hex,
// everything else is written as is.
func jsonUnit(c uint16) string {
	const hex = "0123456789abcdef"
	switch c {
	case '"':
		return `"\""`
	case '\\':
		return `"\\"`
	case '\b':
		return `"\b"`
	case '\f':
		return `"\f"`
	case '\n':
		return `"\n"`
	case '\r':
		return `"\r"`
	case '\t':
		return `"\t"`
	}
	if c < 0x20 || c >= 0xd800 && c <= 0xdfff {
		return `"\u` + string([]byte{hex[c>>12], hex[c>>8&0xf], hex[c>>4&0xf], hex[c&0xf]}) + `"`
	}
	return `"` + string(rune(c)) + `"`
}

var reserved = map[string]bool{"and": true, "or": true, "not": true, "true": true, "false": true}

type parser struct {
	src   []uint16
	toks  []token
	pos   int
	depth int
}

func (p *parser) tok() token { return p.toks[p.pos] }

func (p *parser) col() int { return p.tok().at + 1 }

func (p *parser) isWord(w string) bool {
	t := p.tok()
	return t.kind == tokID && t.text == w
}

func (p *parser) isOp(o string) bool {
	t := p.tok()
	return t.kind == tokOp && t.text == o
}

func (p *parser) expectOp(o string) error {
	if !p.isOp(o) {
		return syntaxError(`expected "`+o+`"`, p.col())
	}
	p.pos++
	return nil
}

func (p *parser) ident(what string) (string, error) {
	t := p.tok()
	if t.kind != tokID || reserved[t.text] {
		return "", syntaxError("expected "+what, p.col())
	}
	p.pos++
	return t.text, nil
}

// text is the source from offset from to the end of the last consumed token.
func (p *parser) text(from int) string {
	return decode(p.src[from:p.toks[p.pos-1].end])
}

func (p *parser) enter() error {
	p.depth++
	if p.depth > MaxDepth {
		return syntaxError("nested deeper than "+strconv.Itoa(MaxDepth), p.col())
	}
	return nil
}

func (p *parser) parse() (*Node, error) {
	n, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.tok().kind != tokEOF {
		return nil, syntaxError("unexpected input", p.col())
	}
	return n, nil
}

// list parses `next { word next }` for and/or.
func (p *parser) list(kind Kind, word string, next func() (*Node, error)) (*Node, error) {
	from := p.tok().at
	first, err := next()
	if err != nil || !p.isWord(word) {
		return first, err
	}
	terms := []*Node{first}
	for p.isWord(word) {
		p.pos++
		t, err := next()
		if err != nil {
			return nil, err
		}
		terms = append(terms, t)
	}
	return &Node{Kind: kind, Terms: terms, Text: p.text(from)}, nil
}

func (p *parser) or() (*Node, error) { return p.list(KindOr, "or", p.and) }

func (p *parser) and() (*Node, error) { return p.list(KindAnd, "and", p.not) }

func (p *parser) not() (*Node, error) {
	if !p.isWord("not") {
		return p.comparison()
	}
	from := p.tok().at
	p.pos++
	if err := p.enter(); err != nil {
		return nil, err
	}
	operand, err := p.not()
	if err != nil {
		return nil, err
	}
	p.depth--
	return &Node{Kind: KindNot, Operand: operand, Text: p.text(from)}, nil
}

func (p *parser) comparison() (*Node, error) {
	from := p.tok().at
	left, err := p.primary()
	if err != nil {
		return nil, err
	}
	t := p.tok()
	if t.kind != tokOp {
		return left, nil
	}
	switch op := Op(t.text); op {
	case OpEq, OpNe, OpLt, OpLe, OpGt, OpGe:
		p.pos++
		right, err := p.primary()
		if err != nil {
			return nil, err
		}
		return &Node{Kind: KindCmp, Op: op, Left: left, Right: right, Text: p.text(from)}, nil
	}
	return left, nil
}

func (p *parser) primary() (*Node, error) {
	t := p.tok()
	from := t.at
	switch {
	case t.kind == tokInt:
		p.pos++
		return &Node{Kind: KindInt, Int: t.num, Text: p.text(from)}, nil
	case t.kind == tokStr:
		p.pos++
		return &Node{Kind: KindStr, Str: t.text, Text: p.text(from)}, nil
	case t.kind == tokOp && t.text == "(":
		p.pos++
		if err := p.enter(); err != nil {
			return nil, err
		}
		inner, err := p.or()
		if err != nil {
			return nil, err
		}
		p.depth--
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		return inner, nil
	case t.kind != tokID:
		return nil, syntaxError("expected a value", p.col())
	}
	switch t.text {
	case "true", "false":
		p.pos++
		return &Node{Kind: KindBool, Bool: t.text == "true", Text: p.text(from)}, nil
	case "count":
		p.pos++
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		stage, err := p.ident("a stage name")
		if err != nil {
			return nil, err
		}
		if err := p.expectOp("."); err != nil {
			return nil, err
		}
		outcome, err := p.ident("an outcome name")
		if err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		return &Node{Kind: KindCount, Stage: stage, Outcome: outcome, Text: p.text(from)}, nil
	case "attempts":
		p.pos++
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		stage, err := p.ident("a stage name")
		if err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		return &Node{Kind: KindAttempts, Stage: stage, Text: p.text(from)}, nil
	case "inputs":
		p.pos++
		if err := p.expectOp("."); err != nil {
			return nil, err
		}
		path, err := p.path()
		if err != nil {
			return nil, err
		}
		return &Node{Kind: KindInput, Path: path, Text: p.text(from)}, nil
	}
	stage, err := p.ident("a value")
	if err != nil {
		return nil, err
	}
	if err := p.expectOp("."); err != nil {
		return nil, err
	}
	name, err := p.path()
	if err != nil {
		return nil, err
	}
	return &Node{Kind: KindField, Stage: stage, Name: name, Text: p.text(from)}, nil
}

func (p *parser) path() (string, error) {
	path, err := p.ident("a field name")
	if err != nil {
		return "", err
	}
	for p.isOp(".") {
		p.pos++
		part, err := p.ident("a field name")
		if err != nil {
			return "", err
		}
		path += "." + part
	}
	return path, nil
}

// utf16Len is the JavaScript length of s, counted no further than limit+1.
func utf16Len(s string, limit int) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
		if n > limit {
			break
		}
	}
	return n
}

// Parse parses a guard. Its error is a *SyntaxError whose text is the
// TypeScript reference's word for word.
func Parse(src string) (Node, error) {
	if utf16Len(src, MaxLength) > MaxLength {
		return Node{}, syntaxError("guard longer than "+strconv.Itoa(MaxLength)+" characters", MaxLength+1)
	}
	u := utf16.Encode([]rune(src))
	toks, err := tokenize(u)
	if err != nil {
		return Node{}, err
	}
	n, err := (&parser{src: u, toks: toks}).parse()
	if err != nil {
		return Node{}, err
	}
	return *n, nil
}
