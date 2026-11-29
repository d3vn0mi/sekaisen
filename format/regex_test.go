package format

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// patternCorpus holds patterns and inputs with what Node 25 says for
// new RegExp(pattern).test(input): "true", "false", or "error" when the
// constructor refuses the pattern. Go agrees on every row.
var patternCorpus = []struct{ pattern, input, want string }{
	{"^.$", "😀", "false"},
	{"^..$", "😀", "true"},
	{"^[😀]$", "😀", "false"},
	{"^\\😀$", "😀", "true"},
	{"\\_", "_", "true"},
	{"a{", "a{", "true"},
	{"a{1", "a{1", "true"},
	{"a{,2}", "a{,2}", "true"},
	{"x{2,1}", "xx", "error"},
	{"]", "]", "true"},
	{"}", "}", "true"},
	{"{", "{", "true"},
	{"^\\d$", "١", "false"},
	{"^\\w$", "é", "false"},
	{"^\\s$", "\u00a0", "true"},
	{"^\\s$", "\ufeff", "true"},
	{"^\\s$", "\u2028", "true"},
	{"^\\s$", "\u1680", "true"},
	{"^\\s$", "\u0085", "false"},
	{"^\\s$", "\u180e", "false"},
	{"^.$", "\u2028", "false"},
	{"^.$", "\u000d", "false"},
	{"^.$", "\u000a", "false"},
	{"^[^]$", "\u000a", "true"},
	{"^[]$", "a", "false"},
	{"^(a)\\1$", "aa", "true"},
	{"^\\1(a)$", "a", "true"},
	{"^(?<n>a)\\k<n>$", "aa", "true"},
	{"^\\k<n>$", "k<n>", "true"},
	{"(?<=a)b", "ab", "true"},
	{"(?<!a)b", "ab", "false"},
	{"^\\cA$", "\u0001", "true"},
	{"^\\c1$", "\\c1", "true"},
	{"^\\0$", "\u0000", "true"},
	{"^\\01$", "\u0001", "true"},
	{"^[\\b]$", "\u0008", "true"},
	{"\\bfoo\\b", "a foo b", "true"},
	{"(?i)a", "A", "error"},
	{"(?#c)a", "a", "error"},
	{"(?>a)", "a", "error"},
	{"(?'n'a)", "a", "error"},
	{"(?:a)", "a", "true"},
	{"(?=a)a", "a", "true"},
	{"(?!b)a", "a", "true"},
	{"^\\p{L}$", "p{L}", "true"},
	{"^\\p{L}$", "a", "false"},
	{"^\\A$", "A", "true"},
	{"^\\Z$", "Z", "true"},
	{"^\\z$", "z", "true"},
	{"^\\G$", "G", "true"},
	{"^\\x4$", "x4", "true"},
	{"^\\u00e9$", "é", "true"},
	{"^\\u{3}$", "uuu", "true"},
	{"^\\u12$", "u12", "true"},
	{"a**", "a", "error"},
	{"^*", "a", "error"},
	{"(?=a)*", "a", "true"},
	{"^[a-\\d]$", "-", "true"},
	{"[z-a]", "a", "error"},
	{"(?<a>x)|(?<a>y)", "x", "true"},
	{"(?<a>x)(?<a>y)", "xy", "error"},
	{"^\\8$", "8", "true"},
	{"a{2}{3}", "aaaaaa", "error"},
	{"^[\\s\\S]$", "\u000a", "true"},
	{"^\\/$", "/", "true"},
	{"^\\-$", "-", "true"},
	{"^[\\-]$", "-", "true"},
	{"^\\e$", "e", "true"},
	{"^\\a$", "a", "true"},
	{"^\\i$", "i", "true"},
	{"(?<n>a)\\k'n'", "aa", "error"},
	{"^\\k$", "k", "true"},
	{"^(?<n>a)\\k$", "ak", "error"},
	{"(?P<n>a)", "a", "error"},
	{"^\\N$", "N", "true"},
	{"^\\R$", "R", "true"},
	{"^\\h$", "h", "true"},
	{"^\\X$", "X", "true"},
	{"^a$", "a\u000a", "false"},
	{"^a", "b\u000aa", "false"},
	{"[[:alpha:]]", "a", "false"},
	{"^[\\w-z]$", "-", "true"},
	{"(a)(b)(c)(d)(e)(f)(g)(h)(i)(j)\\10", "abcdefghijj", "true"},
	{"^(a)\\2$", "a\u0002", "true"},
	{"^\\12$", "\u000a", "true"},
	{"^\\$$", "$", "true"},
	{"a{0,1}?b", "b", "true"},
	{"(", "x", "error"},
	{")", "x", "error"},
	{"[", "x", "error"},
	{"a|*", "a", "error"},
	{"\\", "x", "error"},
	{"^\\x$", "x", "true"},
	{"^\\xg$", "xg", "true"},
	{"^[\\B]$", "B", "true"},
	{"^[\\k]$", "k", "true"},
	{"^(?<a>x)[\\k]$", "xk", "error"},
	{"^[\\c1]$", "\u0011", "true"},
	{"^[\\c_]$", "\u001f", "true"},
	{"^[\\c*]$", "\\", "true"},
	{"^[\\c*]$", "*", "true"},
	{"^[\\c*]$", "c", "true"},
	{"^[\\p{L}]+$", "p{L}", "true"},
	{"^[\\1]$", "\u0001", "true"},
	{"^[\\8]$", "8", "true"},
	{"^[a-z-[aeiou]]$", "b]", "true"},
	{"^[a-z-[aeiou]]$", "b", "false"},
	{"^[[]$", "[", "true"},
	{"^[\\d-a]+$", "-a5", "true"},
	{"^[a-\\d]+$", "-a5", "true"},
	{"^[\\w-\\d]$", "-", "true"},
	{"^\\<$", "<", "true"},
	{"^\\'$", "'", "true"},
	{"^\\\"$", "\"", "true"},
	{"^\\ $", " ", "true"},
	{"^\\#$", "#", "true"},
	{"^\\%$", "%", "true"},
	{"^\\&$", "&", "true"},
	{"^\\=$", "=", "true"},
	{"^\\!$", "!", "true"},
	{"^\\@$", "@", "true"},
	{"^\\~$", "~", "true"},
	{"^\\`$", "`", "true"},
	{"^\\,$", ",", "true"},
	{"^\\:$", ":", "true"},
	{"^\\;$", ";", "true"},
	{"(?=a)+", "a", "true"},
	{"\\b+", "a", "error"},
	{"$*", "a", "error"},
	{"(?<=a)+", "a", "error"},
	{"(?<!a)?", "a", "error"},
	{"^{2}", "a", "error"},
	{"^{", "{", "true"},
	{"*a", "a", "error"},
	{"(*)", "a", "error"},
	{"{1}", "a", "error"},
	{"a{1}{2}", "a", "error"},
	{"(?<$a>x)\\k<$a>", "xx", "true"},
	{"(?<_a1>x)", "x", "true"},
	{"(?<1a>x)", "x", "error"},
	{"(?<é>x)\\k<é>", "xx", "true"},
	{"((?<a>x)|(?<a>y))(?<a>z)", "xz", "error"},
	{"(?<a>x)|((?<a>y)|(?<a>z))", "z", "true"},
	{"((?<a>x))(?<a>y)", "xy", "error"},
	{"^\\😀$", "😀", "true"},
	{"^.😀$", "a😀", "true"},
	{"^[^a]$", "😀", "false"},
	{"^[^a]{2}$", "😀", "true"},
	{"^\\S$", "😀", "false"},
	{"^\\W\\W$", "😀", "true"},
	{"^\\x41$", "A", "true"},
	{"^\\u0041$", "A", "true"},
	{"^\\v$", "\u000b", "true"},
	{"^\\f\\n\\r\\t$", "\u000c\u000a\u000d\u0009", "true"},
	{"^\\D$", "a", "true"},
	{"a(?:b|c)d", "acd", "true"},
	{"^(a)?\\1b$", "b", "true"},
	{"^(?:(a)|b)\\1$", "b", "true"},
	{"^a#b$", "a#b", "true"},
	{"^a b$", "a b", "true"},
	{"^\\.$", ".", "true"},
	{"^.$", "\u0085", "true"},
	{"^-$", "-", "true"},
	{"^/$", "/", "true"},
	{"^\\u{1F600}$", "u", "false"},
	{"(?<a>.)\\k<a>", "aa", "true"},
	{"(?<a>.)\\k<b>", "aa", "error"},
	{"(?<a>.)\\k", "ak", "error"},
	{"^[-a]$", "-", "true"},
	{"^[a-]$", "-", "true"},
	{"^[\\s-a]$", "-", "true"},
	{"^[\\^]$", "^", "true"},
	{"^[^]a]$", "]a", "false"},
	{"^[]a]$", "]a", "false"},
	{"^\\ca$", "\u0001", "true"},
	{"^\\cZ$", "\u001a", "true"},
	{"^\\c$", "\\c", "true"},
	{"^[\\c]$", "c", "true"},
	{"^[\\c]$", "\\", "true"},
	{"^(?<n>a)(b)\\1$", "aba", "true"},
	{"^(?<n>a)(b)\\1$", "abb", "false"},
	{"^(a)(?<n>b)\\2$", "abb", "true"},
	{"^(a)(?<n>b)\\2$", "aba", "false"},
	{"^(?<x>a)(b)\\k<x>\\2$", "abab", "true"},
	{"^(?<x>a)(b)\\k<x>\\2$", "abba", "false"},
	{"^(?:(?<a>x)|(?<a>y))\\k<a>$", "yy", "true"},
	{"^(?:(?<a>x)|(?<a>y))\\k<a>$", "xx", "true"},
	{"^(?:(?<a>x)|(?<a>y))\\k<a>$", "xy", "false"},
	{"^(?<n>a)(b)\\2$", "abb", "true"},
	{"^(a)(?<n>b)\\1$", "aba", "true"},
	{"^\\k<n>(?<n>a)$", "a", "true"},
	{"^(?<n>a)\\1$", "aa", "true"},
	{"^(?<n>a)(?<m>b)\\2\\1$", "abba", "true"},
	{"^(?<1a>x)$", "x", "error"},
	{"^(?<>x)$", "x", "error"},
	{"^(?<a-b>x)$", "x", "error"},
	{"^(?<é>x)\\k<é>$", "xx", "true"},
	{"^(?<a1_$>x)\\k<a1_$>$", "xx", "true"},
	{"^(?<a>x)\\k<b>$", "xx", "error"},
	{"^(?<a>x)\\k$", "xk", "error"},
	{"^(?<a>x)\\k<a$", "x", "error"},
	{"^(?<a>x)(?<b>y)\\k<b>\\k<a>$", "xyyx", "true"},
	{"^(?<a>x)(y)(z)\\3\\k<a>$", "xyzzx", "true"},
	{"^((?<a>x)|(?<a>y))\\k<a>\\1$", "xxx", "true"},
	{"^(?<a>x)\\10$", "x\u0008", "true"},
	{"^(?<a>x)\\k<a>0$", "xx0", "true"},
	{"^(?<a>x)(?<b>y)\\2$", "xyy", "true"},
	{"^(?<a>x)(?<b>y)\\1$", "xyx", "true"},
	{"^(?<n>a)(b)\\1$", "aba", "true"},
	// Word boundaries count ASCII word characters only.
	{"^[a-z]+\\b", "abcé", "true"},
	{"\\bcaf", "écaf", "true"},
	{"\\Bé", "é", "true"},
	{"\\b", "é", "false"},
	{"\\B", "", "true"},
	{"\\b", "", "false"},
	{"(?<=\\b)a", "a", "true"},
	{"(?<=a\\b)", "aé", "true"},
	{"(?<=a\\b)", "ab", "false"},
	{"(?<=\\B)é", "é", "true"},
	{"a\\b\\B", "a", "false"},
	{"^\\b$", "", "false"},
	{"ß\\b", "ßa", "true"},
	{"\\bΩ", "Ω", "false"},
	{"^[\\b]$", "\b", "true"},
	{"(?<!\\b)x", "ax", "true"},
	{"x\\B", "xé", "false"},
	{"\\B{2}", "a", "error"},
	// A quantifier cannot follow the opening of a group, named or not.
	{"^(?<n>?i)a$", "A", "error"},
	{"^(?<n>?:a)$", "a", "error"},
	{"(?<n>?=a)", "a", "error"},
	{"(?<n>?!b)", "a", "error"},
	{"(?<n>?<x>a)", "a", "error"},
	{"(?<n>?>a)", "a", "error"},
	{"(?<n>?(a)a|b)", "a", "error"},
	{"(?<n>*a)", "a", "error"},
	{"(?<n>+a)", "a", "error"},
	{"(?<n>{1}a)", "a", "error"},
	{"(?<n>{a)", "{a", "true"},
	{"(?<n>{1)", "{1", "true"},
	{"(?:?a)", "a", "error"},
	{"(?=?a)", "a", "error"},
	{"(?<=?a)", "a", "error"},
	{"(?<!?a)", "a", "error"},
	{"(?!?a)", "b", "error"},
	// A name from an earlier alternative of a closed group is still in use.
	{"((?<a>x)|y)(?<a>z)", "xz", "error"},
	// A repeated group clears its captures at the start of every iteration.
	{"^(?:(a)|b)+\\1$", "ab", "true"},
	{"^(?:(a)|b)+\\1$", "aba", "false"},
	{"^(?:(a)|b)+\\1$", "aa", "true"},
	{"^(?:(?<a>x)|(?<a>y))+\\k<a>$", "xyy", "true"},
	{"^(?:(?<a>x)|(?<a>y))+\\k<a>$", "xyx", "false"},
	{"^((a)|b)+\\2$", "ab", "true"},
	{"^(?:\\1(a)|b)+$", "aa", "true"},
	{"^(?:\\1(a)|b)+$", "ab", "true"},
	{"^(?<m>\\k<m>[ab]){2,}$", "ab", "true"},
	{"^(?<m>\\k<m>[ab]){2,}$", "aab", "true"},
	{"^(?:(a)|b){2}\\1$", "ab", "true"},
	{"^(?:(a)|b){1,2}\\1$", "ab", "true"},
	{"^(?:(a)|b)?\\1$", "b", "true"},
	{"^(?:(a)|b){0,1}\\1$", "a", "false"},
	{"(?<=^(?:(a)|b)+)\\1$", "ab", "false"},
	{"(?<=^(?:(a)|b)+)\\1$", "ba", "true"},
	{"(?<=^(?:(a)|b)+)\\1$", "aba", "true"},
	{"(?<=(?:(a)|b)+)c\\1", "abca", "true"},
	{"(?<=(?:(a)|b)+)c\\1", "bac", "true"},
	{"^(?:(a)|b)+?\\1$", "aba", "false"},
	{"^(?:(a)|b)*\\1$", "ab", "true"},
	{"^(?:(a)?b)+\\1$", "abb", "true"},
	{"^(?:(a)\\1)+$", "aa", "true"},
	{"^(?:(a)|b)+\\1(?:(c)|d)+$", "aad", "true"},
	{"^(?:x(a)*)+\\1$", "xa", "false"},
	// A lookahead inside a lookbehind matches forwards again, so its repetitions clear captures before the body.
	{"(?<=b(?=(?:(a)|b)+\\1$))", "bba", "false"},
	{"(?<=(?=(?:(a)|b)+\\1$)..)", "ba", "false"},
	{"(?<=b(?=(?:(a)|b)+\\1$))", "bab", "true"},
	{"(?<=(?=(?:(a)|b)+\\1$)..)", "ab", "true"},
}

func TestPatternMatchesJavaScript(t *testing.T) {
	for _, c := range patternCorpus {
		got := "error"
		if p, err := compilePattern(c.pattern); err == nil {
			m, err := p.match(c.input)
			if err != nil {
				t.Fatalf("%q on %q: %v", c.pattern, c.input, err)
			}
			got = map[bool]string{true: "true", false: "false"}[m]
		}
		if got != c.want {
			tr, _ := translatePattern(c.pattern)
			t.Errorf("%q on %q: got %s, want %s (regexp2 source %q)", c.pattern, c.input, got, c.want, tr)
		}
	}
}

// allocated is the memory fn allocates.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Reading the group names is linear in the pattern: an unterminated name
// ends where a name cannot go on, instead of at the end of the pattern.
func TestPatternGroupScanIsLinear(t *testing.T) {
	source := strings.Repeat("(?<", 10_000)
	var err error
	if n := allocated(func() { _, err = translatePattern(source) }); n > 4<<20 {
		t.Errorf("translating %d units allocated %d bytes", len(source), n)
	}
	if err == nil {
		t.Error("an unterminated group name was accepted")
	}
}

// Groups nest at most 256 levels deep; the translator's work grows with
// depth times group names.
func TestPatternGroupDepth(t *testing.T) {
	const depth = 256
	nested := func(depth int) string {
		return strings.Repeat("(?:", depth) + "a" + strings.Repeat(")", depth)
	}
	if _, err := compilePattern(nested(depth)); err != nil {
		t.Errorf("%d levels: %.80v", depth, err)
	}
	_, err := compilePattern(nested(depth + 1))
	if err == nil || !strings.HasPrefix(err.Error(), "groups nested too deeply (over 256 levels) in `") {
		t.Errorf("%d levels: got %.80v", depth+1, err)
	}
	// The deepest nesting with many names inside it stays cheap.
	var b strings.Builder
	b.WriteString(strings.Repeat("(?:", depth-1))
	for i := range 1000 {
		fmt.Fprintf(&b, "(?<a%d>x)", i)
	}
	b.WriteString(strings.Repeat(")", depth-1))
	// About 31 MB today, for the name sets of 255 open groups.
	if n := allocated(func() { _, err = compilePattern(b.String()) }); n > 128<<20 {
		t.Errorf("compiling allocated %d bytes", n)
	}
	if err != nil {
		t.Fatalf("%.80v", err)
	}
}

// wantPatternRefused requires compilePattern to refuse source with an error
// that starts with prefix.
func wantPatternRefused(t *testing.T, source, prefix string) {
	t.Helper()
	_, err := compilePattern(source)
	if err == nil || !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("%.40q (%d bytes): got %.100v, want %q", source, len(source), err, prefix)
	}
}

func wantPatternCompiles(t *testing.T, source string) {
	t.Helper()
	if _, err := compilePattern(source); err != nil {
		t.Errorf("%.40q (%d bytes): %.100v", source, len(source), err)
	}
}

// A pattern is bounded in length, in the groups its named references stand
// for and in the size of its translation, so a hostile one cannot make
// compiling it slow.
func TestPatternBounds(t *testing.T) {
	wantPatternCompiles(t, strings.Repeat("a", 32_768))
	wantPatternRefused(t, strings.Repeat("a", 32_769), "pattern too long (over 32768 UTF-16 code units) in `")
	// Length counts UTF-16 code units, as JavaScript's length does.
	wantPatternCompiles(t, strings.Repeat("😀", 16_384))
	wantPatternRefused(t, strings.Repeat("😀", 16_384)+"a", "pattern too long")

	// \k<a> stands for every group named a.
	wantPatternCompiles(t, "(?<a>x)"+strings.Repeat(`\k<a>`, 1000))
	wantPatternRefused(t, "(?<a>x)"+strings.Repeat(`\k<a>`, 1001), "too many backreferences (over 1000) in `")
	alternatives := func(groups, refs int) string {
		return "(?:" + strings.Repeat("(?<a>x)|", groups-1) + "(?<a>x))" + strings.Repeat(`\k<a>`, refs)
	}
	wantPatternCompiles(t, alternatives(100, 10))
	wantPatternRefused(t, alternatives(100, 11), "too many backreferences")
	// Before the bound this one compiled, allocating about 4 GB.
	if n := allocated(func() { wantPatternRefused(t, alternatives(1000, 1000), "too many backreferences") }); n > 64<<20 {
		t.Errorf("refusing allocated %d bytes", n)
	}

	// \b is written as lookarounds of about 70 bytes.
	wantPatternCompiles(t, strings.Repeat(`\b`, 14_000))
	wantPatternRefused(t, strings.Repeat(`\b`, 16_000), "pattern too large (over 1048576 bytes once translated) in `")
}

// patternRefused holds patterns JavaScript accepts and the translator
// refuses, with what Node 25 says for new RegExp(pattern).test(input) and
// the start of the translator's error.
var patternRefused = []struct{ pattern, input, node, err string }{
	// regexp2 keeps an iteration that matches nothing, with the captures it
	// cleared; JavaScript refuses that iteration.
	{"^(?:(a)|)+\\1$", "a", "false", "backreference to a group inside a repeated group that can match empty text"},
	{"^(?:(a)|\\b)+\\1", "a", "true", "backreference to a group inside a repeated group that can match empty text"},
	{"^(?:(a)|(?=b))+\\1", "ab", "false", "backreference to a group inside a repeated group that can match empty text"},
	// An optional atom, an earlier empty alternative and a backreference
	// can each match nothing.
	{"^(?:(a)|b?)+\\1$", "a", "false", "backreference to a group inside a repeated group that can match empty text"},
	{"^(?:|(a))+\\1$", "a", "false", "backreference to a group inside a repeated group that can match empty text"},
	{"^(?:(a)|\\1)+\\1$", "a", "false", "backreference to a group inside a repeated group that can match empty text"},
	// regexp2 refuses a repeat count past its integer range; V8 takes it.
	{"^a{99999999999}$", "a", "false", "error parsing regexp: "},
}

func TestPatternRefusedWhereJavaScriptAccepts(t *testing.T) {
	for _, c := range patternRefused {
		wantPatternRefused(t, c.pattern, c.err)
	}
	// Without a backreference into it, a repeated group that can match
	// nothing compiles.
	wantPatternCompiles(t, "^(?:(a)|)+$")

	// Clearing captures writes a few bytes per referenced group and
	// repeated group around it; the translation bound holds that too.
	var b strings.Builder
	b.WriteString(strings.Repeat("(?:x", 200))
	b.WriteString(strings.Repeat("(a)", 3000))
	b.WriteString(strings.Repeat(")+", 200))
	for i := 1; i <= 3000; i++ {
		fmt.Fprintf(&b, `\%d`, i)
	}
	wantPatternRefused(t, b.String(), "pattern too large")
}
