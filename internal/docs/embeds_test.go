package docs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// embed is a whole-file example a doc must hold a marked copy of.
type embed struct {
	doc, example string
}

// requiredEmbeds are the examples whose copy a doc must keep. The Go-block check compares a
// marked copy with its file, but passes just as well when the copy is gone; this check fails
// then, so the page cannot lose the example its readers are pointed to.
var requiredEmbeds = []embed{
	{doc: "README.md", example: "engine/example_test.go"},
	{doc: "docs/adapter.md", example: "adapter/example_memory_test.go"},
	{doc: "docs/openclaw.md", example: "adapter/openclaw/example_host_test.go"},
	{doc: "docs/embedding.md", example: "engine/example_embed_test.go"},
	{doc: "docs/embedding.md", example: "store/pgstore/example_test.go"},
}

func TestRequiredExamplesEmbedded(t *testing.T) {
	root, _ := repository(t)
	for _, p := range checkEmbeds(root, requiredEmbeds) {
		t.Error(p)
	}
}

// checkEmbeds returns a problem for each embed whose doc, a file named from root, has no go
// block marked <!-- example: <its example> -->. Whether the copy is current is for
// checkGoBlocks to say.
func checkEmbeds(root string, embeds []embed) []problem {
	var problems []problem
	for _, e := range embeds {
		src, ok, err := readDoc(root, e.doc)
		switch {
		case err != nil:
			problems = append(problems, problem{e.doc, 0, err.Error()})
		case !ok:
			problems = append(problems, problem{e.doc, 0, "is a symbolic link, not a doc"})
		case !embedsExample(src, e.example):
			problems = append(problems, problem{e.doc, 0, fmt.Sprintf(
				"has no go block marked <!-- example: %s --> on the line above it", e.example)})
		}
	}
	return problems
}

// embedsExample reports whether src holds a go block whose marker names example.
func embedsExample(src []byte, example string) bool {
	_, blocks := parseMarkdown(src)
	for _, b := range blocks {
		if !goInfo(b.info) {
			continue
		}
		m := blockMarker.FindStringSubmatch(strings.TrimSpace(b.above))
		if m == nil || m[1] != "example" {
			continue
		}
		if p, ok := inRoot(m[2]); ok && p == example {
			return true
		}
	}
	return false
}

func TestEmbedFailures(t *testing.T) {
	const example = "ex/example_test.go"
	cases := []struct {
		name, doc string
		want      string // "" when the doc passes
	}{
		{"marked copy", "# Doc\n\n<!-- example: ex/example_test.go -->\n```go\npackage p\n```\n", ""},
		{"marked copy, path not clean", "<!-- example: ./ex/../ex/example_test.go -->\n```Go\npackage p\n```\n", ""},
		{"no block", "# Doc\n\nSee ex/example_test.go.\n", "missing"},
		{"marker in prose only", "<!-- example: ex/example_test.go -->\n\nText.\n", "missing"},
		{"marker above a text block", "<!-- example: ex/example_test.go -->\n```text\npackage p\n```\n", "missing"},
		{"blank line under the marker", "<!-- example: ex/example_test.go -->\n\n```go\npackage p\n```\n", "missing"},
		{"another example", "<!-- example: ex/other_test.go -->\n```go\npackage p\n```\n", "missing"},
		{"a declaration of the folder", "<!-- declaration: ex -->\n```go\ntype T int\n```\n", "missing"},
		{"inside another block", "````markdown\n<!-- example: ex/example_test.go -->\n```go\npackage p\n```\n````\n", "missing"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root, _ := writeTree(t, map[string]string{"docs/page.md": c.doc})
			got := checkEmbeds(root, []embed{{doc: "docs/page.md", example: example}})
			if c.want == "" {
				if len(got) != 0 {
					t.Fatalf("want no problem, got %v", got)
				}
				return
			}
			want := "docs/page.md:0: has no go block marked <!-- example: ex/example_test.go --> on the line above it"
			if len(got) != 1 || got[0].String() != want {
				t.Fatalf("want [%s], got %v", want, got)
			}
		})
	}
}

func TestEmbedDocMissing(t *testing.T) {
	root := t.TempDir()
	got := checkEmbeds(root, []embed{{doc: "docs/gone.md", example: "ex/example_test.go"}})
	if len(got) != 1 || got[0].file != "docs/gone.md" || !strings.Contains(got[0].msg, "no such file") {
		t.Fatalf("want one problem naming the missing doc, got %v", got)
	}
}

func TestEmbedDocSymlink(t *testing.T) {
	root, _ := writeTree(t, map[string]string{"docs/real.md": "<!-- example: ex/example_test.go -->\n```go\npackage p\n```\n"})
	if err := os.Symlink("real.md", filepath.Join(root, "docs", "page.md")); err != nil {
		t.Fatal(err)
	}
	got := checkEmbeds(root, []embed{{doc: "docs/page.md", example: "ex/example_test.go"}})
	if len(got) != 1 || got[0].String() != "docs/page.md:0: is a symbolic link, not a doc" {
		t.Fatalf("want the link refused, got %v", got)
	}
}
