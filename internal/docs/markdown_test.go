package docs

import (
	"bytes"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// problem is one finding of a checker, at a line of a file named from the root it ran on.
type problem struct {
	file string
	line int
	msg  string
}

func (p problem) String() string { return fmt.Sprintf("%s:%d: %s", p.file, p.line, p.msg) }

// repository returns the repository's root and its tracked files, as git lists them. A test
// that cannot run git fails: the checks would otherwise pass on nothing.
func repository(t *testing.T) (root string, tracked []string) {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("git rev-parse --show-toplevel: %v", err)
	}
	root = strings.TrimSpace(string(out))
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	if out, err = cmd.Output(); err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	for f := range bytes.SplitSeq(out, []byte{0}) {
		if len(f) > 0 {
			tracked = append(tracked, string(f))
		}
	}
	if len(tracked) == 0 {
		t.Fatal("git ls-files lists no file")
	}
	return root, tracked
}

// textLine is a line of Markdown outside every fenced block, numbered from 1.
type textLine struct {
	n    int
	text string
}

// fencedBlock is a fenced code block: the line of its opening fence, the first word of its
// info string, its content with each line ending in a newline, and the line above the fence.
type fencedBlock struct {
	line  int
	info  string
	body  string
	above string
}

var openingFence = regexp.MustCompile("^( {0,3})(`{3,}|~{3,})(.*)$")

// parseMarkdown splits a Markdown document into its lines outside fenced blocks and its fenced
// blocks, under CommonMark's fence rules: a fence is three or more backticks or tildes indented
// at most three spaces, closed by a run of the same character at least as long, and a block
// left open runs to the end of the document. Indented code blocks are not told apart from
// text.
func parseMarkdown(src []byte) (text []textLine, blocks []fencedBlock) {
	lines := strings.Split(strings.TrimSuffix(string(src), "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		m := openingFence.FindStringSubmatch(lines[i])
		if m == nil || (m[2][0] == '`' && strings.Contains(m[3], "`")) {
			text = append(text, textLine{n: i + 1, text: lines[i]})
			continue
		}
		b := fencedBlock{line: i + 1}
		if f := strings.Fields(m[3]); len(f) > 0 {
			b.info = f[0]
		}
		if i > 0 {
			b.above = lines[i-1]
		}
		indent, fence := len(m[1]), m[2]
		var body strings.Builder
		for i++; i < len(lines); i++ {
			if closesFence(lines[i], fence) {
				break
			}
			body.WriteString(dropIndent(lines[i], indent))
			body.WriteByte('\n')
		}
		b.body = body.String()
		blocks = append(blocks, b)
	}
	return text, blocks
}

// closesFence reports whether line closes a block opened by fence.
func closesFence(line, fence string) bool {
	s := strings.TrimLeft(line, " ")
	if len(line)-len(s) > 3 {
		return false
	}
	run := len(s) - len(strings.TrimLeft(s, fence[:1]))
	return run >= len(fence) && strings.TrimSpace(s[run:]) == ""
}

// dropIndent removes up to n leading spaces, as CommonMark does for the content of a block
// whose opening fence is indented by n.
func dropIndent(line string, n int) string {
	for n > 0 && strings.HasPrefix(line, " ") {
		line, n = line[1:], n-1
	}
	return line
}

func TestParseMarkdown(t *testing.T) {
	src := "# T\n\n<!-- above -->\n```go extra\nx := 1\n\n``\n```\nafter\n  ~~~\n  y\n  ~~~~\n```js\nopen\n"
	text, blocks := parseMarkdown([]byte(src))
	var got []string
	for _, l := range text {
		got = append(got, fmt.Sprintf("%d:%s", l.n, l.text))
	}
	if want := "1:# T|2:|3:<!-- above -->|9:after"; strings.Join(got, "|") != want {
		t.Errorf("text lines %q, want %q", strings.Join(got, "|"), want)
	}
	want := []fencedBlock{
		{line: 4, info: "go", body: "x := 1\n\n``\n", above: "<!-- above -->"},
		{line: 10, info: "", body: "y\n", above: "after"},
		{line: 13, info: "js", body: "open\n", above: "  ~~~~"},
	}
	if fmt.Sprint(blocks) != fmt.Sprint(want) {
		t.Errorf("blocks %+v, want %+v", blocks, want)
	}
}
