package render

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/d3vn0mi/sekaisen/checks"
	"github.com/d3vn0mi/sekaisen/format"
)

func goldenSource(source, name string) string {
	switch source {
	case "conformance":
		return filepath.Join("..", "conformance", "cases", name, "pipeline.yaml")
	case "fixtures":
		return filepath.Join("..", "testdata", "fixtures", "defs", name, "pipeline.yaml")
	}
	return filepath.Join("..", "testdata", "ts-golden-src", name, "pipeline.yaml")
}

// TestMermaidGoldens renders every golden pipeline plain and with a run at
// its start stage that has followed the first edge leaving it, and compares
// the text byte for byte.
func TestMermaidGoldens(t *testing.T) {
	n := 0
	for _, source := range []string{"conformance", "fixtures", "negative"} {
		dirs, err := os.ReadDir(filepath.Join("..", "testdata", "ts-golden", source))
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range dirs {
			name := d.Name()
			t.Run(source+"/"+name, func(t *testing.T) {
				dir := filepath.Join("..", "testdata", "ts-golden", source, name)
				l, err := format.Load(goldenSource(source, name))
				if err != nil {
					t.Fatal(err)
				}
				plain, err := os.ReadFile(filepath.Join(dir, "mermaid.mmd")) //nolint:gosec // a golden folder of this repository
				if err != nil {
					t.Fatal(err)
				}
				if got := Mermaid(l.Def, Options{}); got != string(plain) {
					t.Errorf("plain diagram:\ngot:\n%s\nwant:\n%s", got, plain)
				}
				run, err := os.ReadFile(filepath.Join(dir, "mermaid-run.mmd")) //nolint:gosec // a golden folder of this repository
				if err != nil {
					t.Fatal(err)
				}
				o := Options{Current: l.Def.Start, Taken: map[string]bool{}}
				for _, e := range checks.Edges(l.Def) {
					if e.From == l.Def.Start {
						o.Taken[e.ID()] = true
						break
					}
				}
				if got := Mermaid(l.Def, o); got != string(run) {
					t.Errorf("run diagram:\ngot:\n%s\nwant:\n%s", got, run)
				}
				n++
			})
		}
	}
	if n != 33 {
		t.Errorf("compared %d pipelines, want 33", n)
	}
}
