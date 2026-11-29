package format

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/dlclark/regexp2"
	"github.com/dlclark/regexp2/syntax"
)

// patternTimeout bounds one match of a schema pattern against one string.
// Patterns run against untrusted text; the nested-quantifier refusal stops
// the usual exponential forms, and this stops the rest.
const patternTimeout = 100 * time.Millisecond

// pattern is a compiled schema pattern. It matches as a JavaScript RegExp
// without flags does: over UTF-16 code units, so `.` is one unit and a
// character outside the Basic Multilingual Plane is two.
type pattern struct {
	re *regexp2.Regexp
}

// compilePattern compiles an ECMA-262 pattern, without flags, for matching
// as JavaScript does. The error text describes what is wrong with the
// pattern; the regular expression engine words part of it.
func compilePattern(source string) (*pattern, error) {
	translated, err := translatePattern(source)
	if err != nil {
		return nil, fmt.Errorf("%w in `%s`", err, source)
	}
	re, err := regexp2.Compile(translated, regexp2.ECMAScript)
	if err != nil {
		// regexp2 quotes the pattern it was given; quote the one the
		// schema wrote instead.
		var syntaxErr *syntax.Error
		if errors.As(err, &syntaxErr) {
			syntaxErr.Expr = source
		}
		return nil, err
	}
	re.MatchTimeout = patternTimeout
	return &pattern{re: re}, nil
}

// errPatternTimeout is returned when a match runs past patternTimeout.
var errPatternTimeout = errors.New("pattern match timed out")

// match reports whether the pattern matches somewhere in s, as RegExp.test
// does.
func (p *pattern) match(s string) (bool, error) {
	m, err := p.re.MatchRunes(utf16Units(s))
	if err != nil {
		return false, errPatternTimeout
	}
	return m, nil
}

// utf16Units is s as JavaScript sees it: one rune per UTF-16 code unit, so a
// character outside the Basic Multilingual Plane becomes its two surrogates.
func utf16Units(s string) []rune {
	units := utf16.Encode([]rune(s))
	out := make([]rune, len(units))
	for i, u := range units {
		out[i] = rune(u)
	}
	return out
}

// hasNestedQuantifiers refuses a quantified group that itself contains a
// quantifier, such as `(a+)+`, `(a*)*`, `(a|b+)*` or `(?:x+){2,}`. Such
// patterns backtrack exponentially, and patterns run against untrusted
// strings. The scan is deliberately conservative: it ignores escapes and
// character classes, and only `*`, `+` and `{n,m}` count as quantifiers.
// Every character it looks at is ASCII, so scanning bytes finds what a scan
// of UTF-16 code units finds.
func hasNestedQuantifiers(p string) bool {
	var stack []bool
	hasQuantifier := false
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '\\':
			i++
		case '[':
			i++
			for i < len(p) && p[i] != ']' {
				if p[i] == '\\' {
					i++
				}
				i++
			}
		case '(':
			stack = append(stack, hasQuantifier)
			hasQuantifier = false
		case ')':
			inner := hasQuantifier
			hasQuantifier = false
			if len(stack) > 0 {
				hasQuantifier = stack[len(stack)-1]
				stack = stack[:len(stack)-1]
			}
			if q := quantifierAt(p, i+1); q > 0 {
				if inner {
					return true
				}
				hasQuantifier = true
				i += q
			} else {
				hasQuantifier = hasQuantifier || inner
			}
		default:
			if q := quantifierAt(p, i); q > 0 {
				hasQuantifier = true
				i += q - 1
			}
		}
	}
	return false
}

// quantifierAt is the length of the quantifier `*`, `+` or `{n}`, `{n,}`,
// `{n,m}` that starts at byte i of p, or 0.
func quantifierAt(p string, i int) int {
	if i >= len(p) {
		return 0
	}
	switch p[i] {
	case '*', '+':
		return 1
	case '{':
		return bracedQuantifier(p[i:])
	}
	return 0
}

// bracedQuantifier is the length of the `{n}`, `{n,}` or `{n,m}` at the
// start of s, or 0.
func bracedQuantifier(s string) int {
	if len(s) == 0 || s[0] != '{' {
		return 0
	}
	i := 1
	start := i
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	if i == start {
		return 0
	}
	if i < len(s) && s[i] == ',' {
		i++
		for i < len(s) && isDigit(s[i]) {
			i++
		}
	}
	if i < len(s) && s[i] == '}' {
		return i + 1
	}
	return 0
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isASCIILetter(u uint16) bool {
	return (u >= 'a' && u <= 'z') || (u >= 'A' && u <= 'Z')
}

// syntaxCharacters may be escaped with a backslash in regexp2 and keep the
// meaning they have in JavaScript.
const syntaxCharacters = `^$\.*+?()[]{}|/`

// escapesKept are the letters whose escape means the same in JavaScript and
// regexp2, or that the translator rewrites before it gets here (\B, \k).
// Every other escaped letter is an identity escape in JavaScript (`\e` is
// `e`), which regexp2 would read as something else.
const escapesKept = "bBdDfnrsStvwWxuk"

// wordBoundary and notWordBoundary are \b and \B as JavaScript reads them
// without the u flag: a word character is [A-Za-z0-9_]. regexp2 counts every
// Unicode letter and digit, even in ECMAScript mode.
const (
	wordBoundary    = `(?:(?<=[A-Za-z0-9_])(?![A-Za-z0-9_])|(?<![A-Za-z0-9_])(?=[A-Za-z0-9_]))`
	notWordBoundary = `(?:(?<=[A-Za-z0-9_])(?=[A-Za-z0-9_])|(?<![A-Za-z0-9_])(?![A-Za-z0-9_]))`
)

// classEscapes match a set of characters.
const classEscapes = "dDsSwW"

// translator rewrites a JavaScript pattern into regexp2 source of the same
// meaning. It reads the pattern as JavaScript does, as UTF-16 code units,
// and writes every unit outside ASCII as a \uXXXX escape, so the regexp2
// pattern matches the code units utf16Units gives it. Along the way it
// refuses what JavaScript refuses and regexp2 would accept: the .NET group
// forms, a quantifier after an assertion, and a capture group name used
// twice where both groups could take part in one match. It also clears the
// captures of a repeated group at each iteration, as JavaScript does (see
// open), and refuses the one case it cannot clear them in.
type translator struct {
	u   []uint16
	i   int
	out strings.Builder
	// backreferences counts the groups the named references so far
	// stand for.
	backreferences int
	// The open groups: the kind of each and the group names each
	// alternative declared. frames[0] is the whole pattern.
	frames []groupFrame
	// afterAssertion is set right after ^, $, \b, \B and a lookbehind,
	// which JavaScript does not let a quantifier follow.
	afterAssertion bool
	// groups holds, for each capture group name, the numbers JavaScript
	// gives the groups of that name. A pattern with a named group anywhere
	// reads \k strictly.
	groups map[string][]int
	shape  *patternShape
}

type groupFrame struct {
	lookbehind bool
	// backward is set inside a lookbehind, which regexp2 matches right to
	// left, until a lookahead turns the direction again.
	backward bool
	// closing is what the group's `)` is written as.
	closing string
	current map[string]bool // names in the alternative being read
	earlier map[string]bool // names in the group's earlier alternatives
}

// Bounds on a pattern, so that a hostile one cannot make translating or
// compiling it slow. Each is far above what a schema pattern needs.
const (
	// maxPatternLength bounds the pattern, in UTF-16 code units.
	maxPatternLength = 32_768
	// maxBackreferences bounds the groups that named references stand
	// for: \k<name> is written as a reference to every group of that name,
	// so references times groups of one name would otherwise grow the
	// translation without bound.
	maxBackreferences = 1_000
	// maxTranslatedLength bounds the regexp2 source the translator writes.
	maxTranslatedLength = 1 << 20
)

// maxGroupDepth bounds how deeply a pattern nests groups. The translator
// keeps the group names of every open group, so its work grows with depth
// times names; real patterns nest a few levels.
const maxGroupDepth = 256

// patternShape is what the translator needs to know of the whole pattern
// before it writes the first unit.
type patternShape struct {
	// names holds the numbers JavaScript gives the groups of each name.
	// Groups are numbered left to right, named or not; a name used in two
	// alternatives has two numbers. regexp2 numbers named groups after the
	// others, so the translator writes every group unnamed and every named
	// reference by number.
	names map[string][]int
	// referenced marks, by number, the groups a backreference refers to.
	referenced []bool
	// repeats maps the unit index of a group's `(` to the numbers, first
	// and last, of the capture groups it holds (itself included), for a
	// group whose quantifier lets it run more than once.
	repeats map[int]repetition
}

// repetition describes a group whose quantifier lets it run more than once.
type repetition struct {
	// first and last number the capture groups the group holds, itself
	// included.
	first, last int
	// nullable is set when the group's body may match the empty text.
	nullable bool
}

// scanPattern reads the groups and backreferences of a pattern. The scan is
// linear in the pattern: a name ends at the first unit that cannot be part
// of one, and a name without its `>` is not recorded (the translator
// refuses that group). Whether a body may match the empty text is judged
// generously: a backreference or an assertion always may.
func scanPattern(u []uint16) (*patternShape, error) {
	sh := &patternShape{names: map[string][]int{}, repeats: map[int]repetition{}}
	type open struct {
		at, first  int
		lookaround bool
		// Whether an earlier alternative, and the alternative being read
		// so far, may match the empty text.
		altNullable, seqNullable bool
	}
	stack := []open{{seqNullable: true}}
	var numbered []int     // decimal escapes outside a class
	var namedRefs []string // the names of \k<name>
	n := 0
	// atom records an atom that ends before unit j, with its quantifier
	// if one follows, and returns where the next token starts.
	atom := func(j int, nullable bool) (int, quantifier) {
		q := readQuantifier(u, j)
		if q.minZero {
			nullable = true
		}
		top := &stack[len(stack)-1]
		top.seqNullable = top.seqNullable && nullable
		return j + q.length, q
	}
	for i := 0; i < len(u); {
		switch u[i] {
		case '\\':
			end := i + 2
			nullable := false
			switch next := unitAt(u, i+1); {
			case next >= '1' && next <= '9':
				v := 0
				for end = i + 1; end < len(u) && u[end] >= '0' && u[end] <= '9'; end++ {
					if v <= maxPatternLength {
						v = v*10 + int(u[end]-'0')
					}
				}
				numbered = append(numbered, v)
				nullable = true
			case next == 'k' && unitAt(u, i+2) == '<':
				nameStop := nameEnd(u, i+3)
				if unitAt(u, nameStop) == '>' {
					namedRefs = append(namedRefs, string(utf16.Decode(u[i+3:nameStop])))
					end = nameStop + 1
					nullable = true
				}
			case next == 'b' || next == 'B':
				nullable = true
			case next == 'c' && isASCIILetter(unitAt(u, i+2)):
				end = i + 3
			case next == 'x' && hexDigits(u, i+2, 2):
				end = i + 4
			case next == 'u' && hexDigits(u, i+2, 4):
				end = i + 6
			}
			i, _ = atom(min(end, len(u)), nullable)
		case '[':
			end := i + 1
			for ; end < len(u) && u[end] != ']'; end++ {
				if u[end] == '\\' {
					end++
				}
			}
			i, _ = atom(min(end+1, len(u)), false)
		case '|':
			top := &stack[len(stack)-1]
			top.altNullable = top.altNullable || top.seqNullable
			top.seqNullable = true
			i++
		case ')':
			if len(stack) == 1 {
				i++
				continue
			}
			g := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			nullable := g.lookaround || g.altNullable || g.seqNullable
			var q quantifier
			i, q = atom(i+1, nullable)
			if g.first <= n && q.repeats {
				sh.repeats[g.at] = repetition{first: g.first, last: n, nullable: nullable}
			}
		case '(':
			if len(stack) > maxGroupDepth {
				return nil, fmt.Errorf("groups nested too deeply (over %d levels)", maxGroupDepth)
			}
			// A repeated group clears its own capture too, so the captures
			// it holds start with its own number when it has one.
			g := open{at: i, first: n + 1, seqNullable: true}
			switch {
			case unitAt(u, i+1) != '?':
				n++
				i++
			case unitAt(u, i+2) == '<' && unitAt(u, i+3) != '=' && unitAt(u, i+3) != '!':
				n++
				end := nameEnd(u, i+3)
				if unitAt(u, end) == '>' {
					name := string(utf16.Decode(u[i+3 : end]))
					sh.names[name] = append(sh.names[name], n)
					end++
				}
				i = end
			case unitAt(u, i+2) == '<':
				g.lookaround = true
				i += 4
			default:
				g.lookaround = unitAt(u, i+2) == '=' || unitAt(u, i+2) == '!'
				i += 3
			}
			stack = append(stack, g)
		case '^', '$':
			i, _ = atom(i+1, true)
		case '*', '+', '?':
			// Nothing to repeat: the translator refuses it.
			i++
		case '{':
			if q := readQuantifier(u, i); q.length > 0 {
				// Nothing to repeat, as above.
				i += q.length
				continue
			}
			i, _ = atom(i+1, false)
		default:
			i, _ = atom(i+1, false)
		}
	}
	// A decimal escape is a backreference when the pattern has that many
	// groups; otherwise it is an octal or identity escape. \k<name> is a
	// reference only in a pattern with named groups.
	sh.referenced = make([]bool, n+1)
	for _, v := range numbered {
		if v <= n {
			sh.referenced[v] = true
		}
	}
	if len(sh.names) > 0 {
		for _, name := range namedRefs {
			for _, g := range sh.names[name] {
				sh.referenced[g] = true
			}
		}
	}
	return sh, nil
}

// unitAt is u[i], or 0 past the end.
func unitAt(u []uint16, i int) uint16 {
	if i < len(u) {
		return u[i]
	}
	return 0
}

// hexDigits reports whether the n units from i on are hexadecimal digits.
func hexDigits(u []uint16, i, n int) bool {
	if i+n > len(u) {
		return false
	}
	for _, c := range u[i : i+n] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// quantifier is the quantifier at some unit of a pattern: its length in
// units, lazy marker included (0 when there is none), whether it lets its
// atom match nothing, and whether it lets its atom run more than once.
type quantifier struct {
	length           int
	minZero, repeats bool
}

// readQuantifier reads the quantifier that starts at unit i: `*`, `+`, `?`,
// `{n}`, `{n,}` or `{n,m}`, each optionally followed by the lazy `?`. A `{`
// that does not start a braced quantifier is a literal.
func readQuantifier(u []uint16, i int) quantifier {
	var q quantifier
	switch unitAt(u, i) {
	case '*':
		q = quantifier{length: 1, minZero: true, repeats: true}
	case '+':
		q = quantifier{length: 1, repeats: true}
	case '?':
		q = quantifier{length: 1, minZero: true}
	case '{':
		// number reads the digits from j: where they end, whether there
		// were any, whether they spell 0 and whether at least 2.
		number := func(j int) (end int, ok, zero, many bool) {
			start := j
			for unitAt(u, j) == '0' {
				j++
			}
			significant := j
			for c := unitAt(u, j); c >= '0' && c <= '9'; c = unitAt(u, j) {
				j++
			}
			digits := j - significant
			return j, j > start, digits == 0, digits > 1 || (digits == 1 && u[significant] >= '2')
		}
		j, ok, zero, many := number(i + 1)
		if !ok {
			return q
		}
		switch unitAt(u, j) {
		case '}':
			q = quantifier{length: j + 1 - i, minZero: zero, repeats: many}
		case ',':
			if unitAt(u, j+1) == '}' {
				q = quantifier{length: j + 2 - i, minZero: zero, repeats: true}
				break
			}
			k, ok, _, manyMax := number(j + 1)
			if !ok || unitAt(u, k) != '}' {
				return q
			}
			q = quantifier{length: k + 1 - i, minZero: zero, repeats: manyMax}
		default:
			return q
		}
	default:
		return q
	}
	if unitAt(u, i+q.length) == '?' {
		q.length++
	}
	return q
}

// nameEnd is the index of the first unit from i on that cannot be part of a
// group name: an ASCII unit other than a letter, a digit, `$` or `_`. Units
// outside ASCII may belong to a name; validGroupName judges them.
func nameEnd(u []uint16, i int) int {
	for ; i < len(u); i++ {
		c := u[i]
		if c < 0x80 && !isASCIILetter(c) && (c < '0' || c > '9') && c != '$' && c != '_' {
			return i
		}
	}
	return i
}

// validGroupName reports whether name is a JavaScript IdentifierName, as a
// group name must be. Unicode escapes in a name are not read.
func validGroupName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		start := r == '$' || r == '_' || unicode.IsLetter(r) || unicode.In(r, unicode.Nl, unicode.Other_ID_Start)
		if i == 0 && !start {
			return false
		}
		if !start && !unicode.In(r, unicode.Mn, unicode.Mc, unicode.Nd, unicode.Pc, unicode.Other_ID_Continue) && r != 0x200C && r != 0x200D {
			return false
		}
	}
	return true
}

func translatePattern(source string) (string, error) {
	t := &translator{
		u:      utf16.Encode([]rune(source)),
		frames: []groupFrame{{current: map[string]bool{}, earlier: map[string]bool{}}},
	}
	if len(t.u) > maxPatternLength {
		return "", fmt.Errorf("pattern too long (over %d UTF-16 code units)", maxPatternLength)
	}
	shape, err := scanPattern(t.u)
	if err != nil {
		return "", err
	}
	t.groups = shape.names
	t.shape = shape
	for t.i < len(t.u) {
		if err := t.step(); err != nil {
			return "", err
		}
		if t.out.Len() > maxTranslatedLength {
			return "", fmt.Errorf("pattern too large (over %d bytes once translated)", maxTranslatedLength)
		}
	}
	return t.out.String(), nil
}

func (t *translator) peek(k int) (uint16, bool) {
	if t.i+k < len(t.u) {
		return t.u[t.i+k], true
	}
	return 0, false
}

// unit writes code unit c as a literal character.
func (t *translator) unit(c uint16) {
	switch {
	case c < 0x80 && !strings.ContainsRune(syntaxCharacters+"-#", rune(c)) && c > ' ':
		t.out.WriteRune(rune(c))
	default:
		fmt.Fprintf(&t.out, `\u%04X`, c)
	}
}

func (t *translator) step() error {
	c := t.u[t.i]
	assertion := false
	switch c {
	case '\\':
		next, ok := t.peek(1)
		assertion = ok && (next == 'b' || next == 'B')
		if _, err := t.escape(false); err != nil {
			return err
		}
	case '.':
		t.out.WriteString(`[^\n\r\u2028\u2029]`)
		t.i++
	case '[':
		if err := t.class(); err != nil {
			return err
		}
	case '(':
		if err := t.open(); err != nil {
			return err
		}
	case ')':
		assertion = t.close()
	case '|':
		top := &t.frames[len(t.frames)-1]
		for name := range top.current {
			top.earlier[name] = true
		}
		top.current = map[string]bool{}
		t.out.WriteByte('|')
		t.i++
	case '^', '$':
		assertion = true
		t.out.WriteRune(rune(c))
		t.i++
	case '*', '+', '?':
		if t.afterAssertion {
			return errors.New("nothing to repeat")
		}
		t.out.WriteRune(rune(c))
		t.i++
	case '{':
		if t.afterAssertion && bracedQuantifier(t.ascii(t.i)) > 0 {
			return errors.New("nothing to repeat")
		}
		t.out.WriteByte('{')
		t.i++
	case '}', ']':
		t.out.WriteRune(rune(c))
		t.i++
	default:
		t.unit(c)
		t.i++
	}
	t.afterAssertion = assertion
	return nil
}

// ascii is the ASCII prefix of the pattern from unit i on, enough to read a
// braced quantifier.
func (t *translator) ascii(i int) string {
	var b strings.Builder
	for ; i < len(t.u) && t.u[i] < 0x80 && b.Len() < 32; i++ {
		b.WriteByte(byte(t.u[i]))
	}
	return b.String()
}

// escape writes the escape that starts at the backslash at t.i. It reports
// whether the escape is a class escape such as \d.
func (t *translator) escape(inClass bool) (classEscape bool, err error) {
	c, ok := t.peek(1)
	if !ok {
		// A trailing backslash: regexp2 refuses it, as JavaScript does.
		t.out.WriteByte('\\')
		t.i++
		return false, nil
	}
	switch {
	case c == 'c':
		letter, ok := t.peek(2)
		switch {
		case ok && isASCIILetter(letter):
			t.out.WriteString(`\c`)
			t.out.WriteRune(rune(letter))
			t.i += 3
		case ok && inClass && (letter == '_' || (letter >= '0' && letter <= '9')):
			// In a class, \c1 is the control character of 1.
			t.unit(letter % 32)
			t.i += 3
		default:
			// Not a control escape: a backslash, then c.
			t.unit('\\')
			t.i++
		}
		return false, nil
	case c == 'k':
		t.i += 2
		if inClass || len(t.groups) == 0 {
			if inClass && len(t.groups) > 0 {
				return false, errors.New("invalid escape")
			}
			// Without named groups, \k is k.
			t.unit('k')
			return false, nil
		}
		if next, ok := t.peek(0); !ok || next != '<' {
			return false, errors.New("invalid named reference")
		}
		name, ok := t.readName()
		numbers := t.groups[name]
		if !ok || len(numbers) == 0 {
			return false, errors.New("invalid named capture referenced")
		}
		if t.backreferences += len(numbers); t.backreferences > maxBackreferences {
			return false, fmt.Errorf("too many backreferences (over %d)", maxBackreferences)
		}
		// A group that did not take part matches the empty text, so the
		// groups of one name can all be referenced in a row. Inside a
		// repeated group that holds for the current iteration too, since
		// each iteration clears the captures (see open).
		t.out.WriteString("(?:")
		for _, n := range numbers {
			fmt.Fprintf(&t.out, `\%d`, n)
		}
		t.out.WriteByte(')')
		return false, nil
	case c == 'B' && inClass:
		t.unit('B')
		t.i += 2
		return false, nil
	case c == 'b' && !inClass:
		t.out.WriteString(wordBoundary)
		t.i += 2
		return false, nil
	case c == 'B':
		t.out.WriteString(notWordBoundary)
		t.i += 2
		return false, nil
	case c < 0x80 && (strings.ContainsRune(escapesKept, rune(c)) || (c >= '0' && c <= '9')):
		t.out.WriteByte('\\')
		t.out.WriteRune(rune(c))
		t.i += 2
		return strings.ContainsRune(classEscapes, rune(c)), nil
	case c < 0x80 && strings.ContainsRune(syntaxCharacters, rune(c)):
		t.out.WriteByte('\\')
		t.out.WriteRune(rune(c))
		t.i += 2
		return false, nil
	default:
		// An identity escape: the character itself.
		fmt.Fprintf(&t.out, `\u%04X`, c)
		t.i += 2
		return false, nil
	}
}

// readName reads a group name, from the `<` at t.i through the `>`, and
// reports whether the `>` was there.
func (t *translator) readName() (string, bool) {
	start := t.i + 1
	end := start
	for end < len(t.u) && t.u[end] != '>' {
		end++
	}
	if end == len(t.u) {
		t.i = end
		return "", false
	}
	t.i = end + 1
	return string(utf16.Decode(t.u[start:end])), true
}

// open writes the group that opens at t.i.
//
// JavaScript clears the captures inside a quantified group at the start of
// every iteration; regexp2 keeps the last iteration's. So in a group that
// may run more than once, each iteration starts by popping the capture of
// every group inside it that a backreference refers to, as a balancing
// group (?<-n>) does, which leaves the group unset; an unset group matches
// the empty text, as an undefined capture does in JavaScript. An iteration
// holds at most one capture of each such group by then, so one optional
// pop, made atomic, clears it. Inside a lookbehind regexp2 matches right to
// left, so there the pops are written after the body.
func (t *translator) open() error {
	at := t.i
	parent := t.frames[len(t.frames)-1]
	frame := groupFrame{current: map[string]bool{}, earlier: map[string]bool{}, backward: parent.backward}
	if err := t.opening(&frame); err != nil {
		return err
	}
	pops, err := t.pops(at)
	if err != nil {
		return err
	}
	if pops != "" {
		if frame.backward {
			t.out.WriteString("(?:")
			frame.closing = ")" + pops + ")"
		} else {
			t.out.WriteString(pops + "(?:")
			frame.closing = "))"
		}
	}
	t.frames = append(t.frames, frame)
	return nil
}

// pops is the regexp2 source that clears, at the start of an iteration of
// the group whose `(` is at unit at, the captures inside it that a
// backreference reads; it is empty when there are none or the group does
// not repeat.
//
// JavaScript also refuses an iteration past the minimum that matches the
// empty text, which undoes that iteration's clearing; regexp2 keeps such an
// iteration. A backreference to a group inside a repeated group that may
// match the empty text is therefore refused.
func (t *translator) pops(at int) (string, error) {
	r, ok := t.shape.repeats[at]
	if !ok {
		return "", nil
	}
	var b strings.Builder
	for n := r.first; n <= r.last; n++ {
		if t.shape.referenced[n] {
			if r.nullable {
				return "", errors.New("backreference to a group inside a repeated group that can match empty text")
			}
			fmt.Fprintf(&b, "(?>(?<-%d>)?)", n)
		}
	}
	return b.String(), nil
}

// opening writes the opening of the group at t.i, up to its body.
func (t *translator) opening(frame *groupFrame) error {
	q, _ := t.peek(1)
	if q != '?' {
		t.out.WriteByte('(')
		t.i++
		return nil
	}
	kind, _ := t.peek(2)
	switch kind {
	case ':':
		t.out.WriteString("(?:")
		t.i += 3
	case '=', '!':
		t.out.WriteString("(?")
		t.out.WriteRune(rune(kind))
		t.i += 3
		frame.backward = false
	case '<':
		next, _ := t.peek(3)
		if next == '=' || next == '!' {
			t.out.WriteString("(?<")
			t.out.WriteRune(rune(next))
			t.i += 4
			frame.lookbehind = true
			frame.backward = true
			return nil
		}
		t.i += 2
		name, ok := t.readName()
		if !ok || !validGroupName(name) {
			return errors.New("invalid capture group name")
		}
		// The group is written as a bare `(`, so a `?` after the name
		// would turn it into a regexp2 construct such as (?i). JavaScript
		// has nothing to repeat there.
		if next, ok := t.peek(0); ok && (next == '?' || next == '*' || next == '+' || (next == '{' && bracedQuantifier(t.ascii(t.i)) > 0)) {
			return errors.New("nothing to repeat")
		}
		t.out.WriteByte('(')
		for _, f := range t.frames {
			if f.current[name] {
				return errors.New("duplicate capture group name")
			}
		}
		t.frames[len(t.frames)-1].current[name] = true
	default:
		return errors.New("invalid group")
	}
	return nil
}

// close writes the `)` at t.i and reports whether it closed a lookbehind.
func (t *translator) close() bool {
	t.i++
	if len(t.frames) == 1 {
		// Unbalanced: regexp2 refuses it, as JavaScript does.
		t.out.WriteByte(')')
		return false
	}
	top := t.frames[len(t.frames)-1]
	t.frames = t.frames[:len(t.frames)-1]
	if top.closing != "" {
		t.out.WriteString(top.closing)
	} else {
		t.out.WriteByte(')')
	}
	parent := t.frames[len(t.frames)-1].current
	for name := range top.earlier {
		parent[name] = true
	}
	for name := range top.current {
		parent[name] = true
	}
	return top.lookbehind
}

// class writes the character class that opens at t.i. A range with a class
// escape at either end, such as [a-\d], is not a range in JavaScript but the
// two sets and a hyphen; its hyphen is written escaped.
func (t *translator) class() error {
	t.out.WriteByte('[')
	t.i++
	if c, ok := t.peek(0); ok && c == '^' {
		t.out.WriteByte('^')
		t.i++
	}
	prevClassEscape := false
	for t.i < len(t.u) {
		c := t.u[t.i]
		switch c {
		case ']':
			t.out.WriteByte(']')
			t.i++
			return nil
		case '\\':
			var err error
			if prevClassEscape, err = t.escape(true); err != nil {
				return err
			}
			continue
		case '-':
			next, _ := t.peek(1)
			after, _ := t.peek(2)
			nextClassEscape := next == '\\' && after < 0x80 && strings.ContainsRune(classEscapes, rune(after))
			if prevClassEscape || nextClassEscape {
				t.out.WriteString(`\u002D`)
			} else {
				t.out.WriteByte('-')
			}
		case '[':
			t.out.WriteString(`\[`)
		case '^':
			t.out.WriteByte('^')
		default:
			t.unit(c)
		}
		prevClassEscape = false
		t.i++
	}
	// Unterminated: regexp2 refuses it, as JavaScript does.
	return nil
}
