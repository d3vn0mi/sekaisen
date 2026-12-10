package docs

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"
)

func TestLinksResolve(t *testing.T) {
	root, tracked := repository(t)
	docs := linkScope(tracked)
	if err := checkScope(docs, []string{"README.md", "docs/format.md", "docs/serve.md", "testdata/ts-golden/README.md"}, linkFloor); err != nil {
		t.Fatal(err)
	}
	for _, p := range checkLinks(root, tracked, docs) {
		t.Error(p)
	}
}

// linkFloor is well below the tracked Markdown files outside .github/ today (79): a scope that
// reads fewer has lost files, and its pass would mean nothing.
const linkFloor = 60

// checkScope fails a repository run whose scope lacks a file it must hold or reads fewer
// files than floor.
func checkScope(docs, must []string, floor int) error {
	for _, f := range must {
		if !slices.Contains(docs, f) {
			return fmt.Errorf("the scope lacks %s; it reads %d files", f, len(docs))
		}
	}
	if len(docs) < floor {
		return fmt.Errorf("the scope reads %d Markdown files, fewer than the floor of %d", len(docs), floor)
	}
	return nil
}

func TestCheckScope(t *testing.T) {
	docs := []string{"README.md", "docs/a.md", "docs/b.md"}
	for _, tc := range []struct {
		must  []string
		floor int
		want  string
	}{
		{[]string{"README.md"}, 3, ""},
		{[]string{"README.md", "docs/c.md"}, 3, "the scope lacks docs/c.md; it reads 3 files"},
		{nil, 4, "the scope reads 3 Markdown files, fewer than the floor of 4"},
	} {
		err := checkScope(docs, tc.must, tc.floor)
		if got := fmt.Sprint(err); (err == nil) != (tc.want == "") || (err != nil && got != tc.want) {
			t.Errorf("checkScope(%q, %d) = %v, want %q", tc.must, tc.floor, err, tc.want)
		}
	}
}

// linkScope is the Markdown the link check reads: every tracked .md file outside .github/.
func linkScope(tracked []string) []string {
	var docs []string
	for _, f := range tracked {
		if strings.HasSuffix(f, ".md") && !strings.HasPrefix(f, ".github/") {
			docs = append(docs, f)
		}
	}
	return docs
}

// checkLinks checks every relative link in docs, files named from root: its path must be a
// file or folder in tracked, and its #anchor, when it points into a Markdown file, must be one
// of that file's headings. Links with a scheme are external and not checked; a path that
// starts with / is read from root, as GitHub reads it.
func checkLinks(root string, tracked, docs []string) []problem {
	files, dirs := map[string]bool{}, map[string]bool{".": true}
	for _, f := range tracked {
		files[f] = true
		for d := path.Dir(f); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	anchors := map[string]map[string]bool{}
	var problems []problem
	for _, doc := range docs {
		src, ok, err := readDoc(root, doc)
		if err != nil {
			problems = append(problems, problem{doc, 0, err.Error()})
			continue
		}
		if !ok {
			continue
		}
		text, _ := parseMarkdown(src)
		for _, l := range text {
			for _, dest := range linkTargets(l.text) {
				if msg := checkLink(root, doc, dest, files, dirs, anchors); msg != "" {
					problems = append(problems, problem{doc, l.n, fmt.Sprintf("link %q: %s", dest, msg)})
				}
			}
		}
	}
	return problems
}

// readDoc reads a tracked file under root. A symbolic link is skipped (ok false): the only
// one tracked sits in the frozen tree, whose bytes internal/frozen checks, and reading it
// would read whatever it points at.
func readDoc(root, rel string) (src []byte, ok bool, err error) {
	p := filepath.Join(root, filepath.FromSlash(rel))
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, false, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, false, nil
	}
	src, err = os.ReadFile(p) //nolint:gosec // a tracked file under the root the test names
	return src, err == nil, err
}

// checkLink returns why the link dest in doc does not resolve, or "".
func checkLink(root, doc, dest string, files, dirs map[string]bool, anchors map[string]map[string]bool) string {
	if external(dest) {
		return ""
	}
	p, frag, _ := strings.Cut(dest, "#")
	p, err := url.PathUnescape(p)
	if err != nil {
		return err.Error()
	}
	target := doc
	switch {
	case strings.HasPrefix(p, "/"):
		target = path.Clean(p[1:])
	case p != "":
		target = path.Join(path.Dir(doc), p)
	}
	if target == ".." || strings.HasPrefix(target, "../") {
		return "it leads out of the repository"
	}
	if !files[target] && !dirs[target] {
		return target + " is not a tracked file or folder"
	}
	if frag == "" || !files[target] || !strings.HasSuffix(target, ".md") {
		return ""
	}
	if frag, err = url.PathUnescape(frag); err != nil {
		return err.Error()
	}
	if _, read := anchors[target]; !read {
		src, ok, err := readDoc(root, target)
		if err != nil {
			return err.Error()
		}
		anchors[target] = map[string]bool{}
		if ok {
			for _, s := range headingSlugs(src) {
				anchors[target][s] = true
			}
		}
	}
	if !anchors[target][frag] {
		return fmt.Sprintf("%s has no heading with the anchor #%s", target, frag)
	}
	return ""
}

var scheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// external reports whether dest leaves the repository: it has a scheme or names a host.
func external(dest string) bool {
	return scheme.MatchString(dest) || strings.HasPrefix(dest, "//")
}

var referenceDefinition = regexp.MustCompile(`^ {0,3}\[[^\]]+\]:[ \t]*(<[^>]*>|\S+)`)

// linkTargets returns the destinations of the inline links, images and reference definitions
// on a line of Markdown text, leaving out what sits in code spans.
func linkTargets(line string) []string {
	line = blankCodeSpans(line)
	var dests []string
	if m := referenceDefinition.FindStringSubmatch(line); m != nil {
		dests = append(dests, strings.Trim(m[1], "<>"))
	}
	for i := strings.Index(line, "]("); i >= 0; {
		rest := line[i+2:]
		if d, ok := destination(rest); ok {
			dests = append(dests, d)
		}
		j := strings.Index(rest, "](")
		if j < 0 {
			break
		}
		i += 2 + j
	}
	return dests
}

// destination reads an inline link's destination from the text after its "(": one in angle
// brackets, or a run without spaces whose parentheses balance, then an optional quoted title,
// then the closing ")". Without that ")" the text is no link.
func destination(s string) (string, bool) {
	s = strings.TrimLeft(s, " \t")
	var dest, rest string
	if strings.HasPrefix(s, "<") {
		end := strings.IndexByte(s, '>')
		if end < 0 {
			return "", false
		}
		dest, rest = s[1:end], s[end+1:]
	} else {
		dest, rest = bareDestination(s)
	}
	rest = strings.TrimLeft(rest, " \t")
	if rest != "" && strings.ContainsRune(`"'(`, rune(rest[0])) {
		closer := map[byte]string{'"': `"`, '\'': "'", '(': ")"}[rest[0]]
		end := strings.Index(rest[1:], closer)
		if end < 0 {
			return "", false
		}
		rest = strings.TrimLeft(rest[end+2:], " \t")
	}
	return dest, dest != "" && strings.HasPrefix(rest, ")")
}

// bareDestination splits s after a destination with no spaces whose parentheses balance.
func bareDestination(s string) (dest, rest string) {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return s[:i], s[i:]
			}
			depth--
		case ' ', '\t':
			return s[:i], s[i:]
		}
	}
	return s, ""
}

// blankCodeSpans replaces each code span's content and backticks with spaces. A backtick run
// with no closing run of the same length is literal text.
func blankCodeSpans(line string) string {
	b := []byte(line)
	for i := 0; i < len(b); {
		if b[i] != '`' {
			i++
			continue
		}
		n := runLen(b, i)
		end := -1
		for j := i + n; j < len(b); {
			if b[j] != '`' {
				j++
				continue
			}
			m := runLen(b, j)
			if m == n {
				end = j + m
				break
			}
			j += m
		}
		if end < 0 {
			i += n
			continue
		}
		for k := i; k < end; k++ {
			b[k] = ' '
		}
		i = end
	}
	return string(b)
}

// runLen is the length of the run of b[i] starting at i.
func runLen(b []byte, i int) int {
	n := 0
	for i+n < len(b) && b[i+n] == b[i] {
		n++
	}
	return n
}

var (
	atxHeading   = regexp.MustCompile(`^ {0,3}#{1,6}(?:[ \t]+(.*?))?[ \t]*$`)
	closingHashs = regexp.MustCompile(`(?:^|[ \t]+)#+$`)
	htmlTag      = regexp.MustCompile(`<[^>]+>`)
	inlineLink   = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
)

// headingSlugs returns the anchors GitHub gives the ATX headings of a Markdown document, in
// order, a repeated one with -1, -2 and so on.
func headingSlugs(src []byte) []string {
	text, _ := parseMarkdown(src)
	seen := map[string]bool{}
	var slugs []string
	for _, l := range text {
		m := atxHeading.FindStringSubmatch(l.text)
		if m == nil {
			continue
		}
		base := slug(closingHashs.ReplaceAllString(m[1], ""))
		s := base
		for n := 1; seen[s]; n++ {
			s = fmt.Sprintf("%s-%d", base, n)
		}
		seen[s] = true
		slugs = append(slugs, s)
	}
	return slugs
}

// slug is GitHub's anchor for a heading's text: the rendered text in lower case, with every
// character that is not a letter, mark, number, connector, space or hyphen dropped and each
// space turned into a hyphen. Rendering drops HTML tags, keeps a link's or image's text, and
// drops emphasis marks; an underscore inside a word or a code span is text and stays.
func slug(heading string) string {
	heading = htmlTag.ReplaceAllString(heading, "")
	heading = inlineLink.ReplaceAllString(heading, "$1")
	var text strings.Builder
	inCode := false
	for i, r := range heading {
		switch {
		case r == '`':
			inCode = !inCode
		case r == '_' && !inCode && !inWord(heading, i):
			continue
		}
		text.WriteRune(r)
	}
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(text.String())) {
		switch {
		case r == ' ':
			b.WriteByte('-')
		case r == '-' || unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.Pc):
			b.WriteRune(r)
		}
	}
	return b.String()
}

// inWord reports whether the underscore at s[i] sits between two letters or digits, where
// it cannot open or close emphasis.
func inWord(s string, i int) bool {
	before, after := strings.TrimRight(s[:i], "_"), strings.TrimLeft(s[i:], "_")
	if before == "" || after == "" {
		return false
	}
	prev, next := []rune(before), []rune(after)
	return isWordRune(prev[len(prev)-1]) && isWordRune(next[0])
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }

func TestSlug(t *testing.T) {
	for heading, want := range map[string]string{
		"Getting started":                 "getting-started",
		"The `adapter.Harness` contract":  "the-adapterharness-contract",
		"`session_key` and *emphasis*":    "session_key-and-emphasis",
		"_Emphasis_ and __strong__ marks": "emphasis-and-strong-marks",
		"snake_case names":                "snake_case-names",
		"What's new? (0.x)":               "whats-new-0x",
		"A [link](other.md) in it":        "a-link-in-it",
		"Größe & Ümlaut":                  "größe--ümlaut",
		"Part 1: <em>tags</em>":           "part-1-tags",
	} {
		if got := slug(heading); got != want {
			t.Errorf("slug(%q) = %q, want %q", heading, got, want)
		}
	}
}

func TestHeadingSlugs(t *testing.T) {
	src := "# Title\n\n## Usage ##\n\n```\n# not a heading\n```\n\n## Usage\n#### Usage\n####### seven\n#nospace\n"
	got := headingSlugs([]byte(src))
	if want := []string{"title", "usage", "usage-1", "usage-2"}; !slices.Equal(got, want) {
		t.Errorf("headingSlugs = %q, want %q", got, want)
	}
}

func TestLinkTargets(t *testing.T) {
	for line, want := range map[string][]string{
		"see [a](a.md) and ![b](img/b.png \"title\")": {"a.md", "img/b.png"},
		"[x](<with space.md>) [y](f(1).md)":           {"with space.md", "f(1).md"},
		"[ref]: ../c.md#part":                         {"../c.md#part"},
		"`[not](a link)` but [yes](y.md)":             {"y.md"},
		"``[not `x`](n.md)`` [](empty) [e]()":         {"empty"},
		"[open](never closed":                         nil,
	} {
		if got := linkTargets(line); !slices.Equal(got, want) {
			t.Errorf("linkTargets(%q) = %q, want %q", line, got, want)
		}
	}
}

// writeTree writes files under a new folder and returns it and the files' names, sorted.
func writeTree(t *testing.T, files map[string]string) (root string, names []string) {
	t.Helper()
	root = t.TempDir()
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return root, names
}

func TestLinkFailures(t *testing.T) {
	root, tracked := writeTree(t, map[string]string{
		"README.md": "# Read me\n\n## Setup\n\nSee [the guide](docs/guide.md#install),\n" +
			"[a missing page](docs/gone.md),\n[a missing anchor](docs/guide.md#uninstall),\n" +
			"[the second setup](#setup-1), [nowhere](#nowhere).\n\n## Setup\n",
		"docs/guide.md":  "# Guide\n\n## Install\n\n[up](../../outside.md) [abs](/README.md#read-me)\n",
		"docs/image.png": "png",
	})
	got := checkLinks(root, tracked, linkScope(tracked))
	want := []string{
		`README.md:6: link "docs/gone.md": docs/gone.md is not a tracked file or folder`,
		`README.md:7: link "docs/guide.md#uninstall": docs/guide.md has no heading with the anchor #uninstall`,
		`README.md:8: link "#nowhere": README.md has no heading with the anchor #nowhere`,
		`docs/guide.md:5: link "../../outside.md": it leads out of the repository`,
	}
	if s := problemStrings(got); !slices.Equal(s, want) {
		t.Errorf("problems:\n%s\nwant:\n%s", strings.Join(s, "\n"), strings.Join(want, "\n"))
	}
}

func TestLinkPasses(t *testing.T) {
	root, tracked := writeTree(t, map[string]string{
		"README.md": "# Read me\n\n## Notes\n\n## Notes\n\n[repeat](#notes-1) [folder](docs/) [folder](docs)\n" +
			"[root](/) [image](docs/a%20b.png) [code](cmd/main.go#L3) [web](https://example.com/x)\n" +
			"[mail](mailto:a@example.com) [host](//example.com/y)\n\n```\n[in a fence](gone.md)\n```\n" +
			"`[in code](gone.md)`\n",
		"docs/a b.png": "png",
		"cmd/main.go":  "package main\n",
	})
	if got := checkLinks(root, tracked, linkScope(tracked)); len(got) > 0 {
		t.Errorf("problems on links that resolve:\n%s", strings.Join(problemStrings(got), "\n"))
	}
}

func TestLinkUntrackedFile(t *testing.T) {
	root, _ := writeTree(t, map[string]string{
		"README.md":    "[notes](notes.md)\n",
		"notes.md":     "# Notes\n",
		".github/x.md": "[gone](gone.md)\n",
	})
	tracked := []string{".github/x.md", "README.md"}
	got := problemStrings(checkLinks(root, tracked, linkScope(tracked)))
	if want := []string{`README.md:1: link "notes.md": notes.md is not a tracked file or folder`}; !slices.Equal(got, want) {
		t.Errorf("problems %q, want %q", got, want)
	}
}

func TestLinkSkipsSymlink(t *testing.T) {
	root, tracked := writeTree(t, map[string]string{"target.md": "[gone](gone.md)\n"})
	if err := os.Symlink("target.md", filepath.Join(root, "link.md")); err != nil {
		t.Fatal(err)
	}
	got := problemStrings(checkLinks(root, append(tracked, "link.md"), []string{"link.md", "missing.md"}))
	if len(got) != 1 || !strings.HasPrefix(got[0], "missing.md:0: ") {
		t.Errorf("problems %q, want only missing.md's read error", got)
	}
}

func problemStrings(ps []problem) []string {
	var s []string
	for _, p := range ps {
		s = append(s, p.String())
	}
	return s
}
