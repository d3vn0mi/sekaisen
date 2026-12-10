package render

import (
	"os"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
)

const supervised = "../testdata/fixtures/defs/supervised/pipeline.yaml"

func sameFile(t *testing.T, file, got string) {
	t.Helper()
	want, err := os.ReadFile(file) //nolint:gosec // a golden file of this repository
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs\ngot:\n%s\nwant:\n%s", file, got, want)
	}
}

// TestRenderSupervisorEdges: a state diagram cannot dash or dot one
// transition, so the default failure edges into the supervisor say
// "(default)" and the $resume edges "($resume)". A run marks one $resume
// edge by its key, never every edge that shares its ID.
func TestRenderSupervisorEdges(t *testing.T) {
	l, err := format.Load(supervised)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Problems) > 0 {
		t.Fatalf("problems: %q", l.Problems)
	}
	sameFile(t, "testdata/supervised.mmd", Mermaid(l.Def, Options{}))

	run := Options{Current: "test", Taken: map[string]bool{
		"build.built": true, "test.on_exhausted": true, "operate.retry[0]>test": true,
	}}
	sameFile(t, "testdata/supervised-run.mmd", Mermaid(l.Def, run))

	// The ID alone names no $resume edge.
	got := Mermaid(l.Def, Options{Taken: map[string]bool{"operate.retry[0]": true}})
	if strings.Contains(got, "✓") || strings.Contains(got, " taken\n") {
		t.Errorf("an ID shared by $resume edges marked one:\n%s", got)
	}
}
