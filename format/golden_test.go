package format

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// symlinkError is why the platform cannot make a symbolic link, or nil.
func symlinkError(t *testing.T) error {
	t.Helper()
	return os.Symlink("target", filepath.Join(t.TempDir(), "link"))
}

// canSymlink skips the test when the platform cannot make symbolic links,
// the one capability these tests need beyond a file system.
func canSymlink(t *testing.T) {
	t.Helper()
	if err := symlinkError(t); err != nil {
		t.Skipf("the platform cannot make symbolic links: %v", err)
	}
}

// TestLoadGoldens loads every golden pipeline from its file and compares the
// problems, the hash and the normalised definition with what the reference
// implementation recorded. A YAML syntax problem and an invalid pattern are
// compared up to the third-party text (see sameProblems).
func TestLoadGoldens(t *testing.T) {
	compared, hashOnly, skipped := 0, 0, 0
	for _, g := range readGoldens(t) {
		t.Run(g.source+"/"+g.name, func(t *testing.T) {
			if g.name == "briefs-escape" {
				// The golden needs the link stored in git. Without symbolic
				// links on the platform it cannot be reproduced; with them,
				// a plain file there is a broken checkout.
				if err := symlinkError(t); err != nil {
					skipped++
					t.Skipf("the platform cannot make symbolic links: %v", err)
				}
				link := filepath.Join(filepath.Dir(g.file), "briefs", "link.md")
				if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("%s must be a symbolic link; check out with core.symlinks=true (%v)", link, err)
				}
			}
			l, err := Load(g.file)
			if err != nil {
				t.Fatal(err)
			}
			if l.Hash != g.hash {
				t.Errorf("hash %s, want %s", l.Hash, g.hash)
			}
			if !bytes.Equal(l.Source, g.pipeline) {
				t.Error("Source is not the pipeline file")
			}
			if g.name == "duration-overflow" {
				// The golden records a reference bug that is not ported (the
				// duration loads as Infinity); TestLoadDurationOverflow pins
				// the Go problems and definition. The hash is the same.
				hashOnly++
				return
			}
			if !sameProblems(l.Problems, g.problems) {
				t.Errorf("problems:\n%s\nwant:\n%s", strings.Join(l.Problems, "\n"), strings.Join(g.problems, "\n"))
			}
			b, err := l.Def.JSON()
			if err != nil {
				t.Fatal(err)
			}
			if b = append(b, '\n'); !bytes.Equal(b, g.definition) {
				t.Errorf("definition differs\n--- got\n%s\n--- want\n%s", b, g.definition)
			}
			compared++
		})
	}
	if !t.Failed() && (compared+skipped != 32 || hashOnly != 1) {
		t.Errorf("compared %d goldens fully, %d by hash and skipped %d, want 32 and 1 of 33", compared, hashOnly, skipped)
	}
}

// The duration-overflow golden: a 400-digit duration cannot be held, so it
// gets the problem an unparseable duration gets, and the turn cap is left
// out.
func TestLoadDurationOverflow(t *testing.T) {
	l, err := Load("../testdata/ts-golden-src/duration-overflow/pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Problems) != 1 || !strings.HasPrefix(l.Problems[0], `invalid duration: "99999`) || !strings.HasSuffix(l.Problems[0], `9s"`) {
		t.Errorf("problems %q", l.Problems)
	}
	if got := stageJSON(t, l.Def, "long"); !strings.Contains(got, `"turns":{"max":1}`) {
		t.Errorf("long %s", got)
	}
	if len(l.Briefs) == 0 {
		t.Error("the briefs are still read")
	}
}
