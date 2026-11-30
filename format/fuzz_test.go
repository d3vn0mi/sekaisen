package format

import (
	"encoding/hex"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// maxFuzzInput bounds the files the fuzz target loads. The loader reads a
// file whole, as the reference does, so the bound keeps each run small and
// the run count high; within it, alias expansion, schema steps and pattern
// time have bounds of their own. The schema-steps seed (about 200 KB) is
// above it and is covered by the golden test instead.
const maxFuzzInput = 64 << 10

// fuzzBriefs is an in-memory folder: every brief ending in .md exists
// except those with "link" in the name, which lead out of the folder.
func fuzzBriefs(t *testing.T) func(string) ([]byte, error) {
	return func(rel string) ([]byte, error) {
		// The schema gives a brief at least one character, so IsLocal is an
		// independent statement of the loader's folder rule.
		if !filepath.IsLocal(rel) {
			t.Fatalf("asked for brief %q, which is outside the folder", rel)
		}
		switch {
		case strings.Contains(rel, "link"):
			return nil, ErrBriefOutside
		case strings.HasSuffix(rel, ".md"):
			return []byte("brief " + rel + "\n"), nil
		}
		return nil, fs.ErrNotExist
	}
}

func FuzzLoad(f *testing.F) {
	for _, g := range readGoldens(f) {
		f.Add(g.pipeline)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			return
		}
		l, err := LoadBytes("/fuzz/pipeline.yaml", data, fuzzBriefs(t))
		if err != nil {
			t.Fatal(err)
		}
		if l.Def == nil || l.Briefs == nil || l.BriefBytes == nil || l.Problems == nil {
			t.Fatalf("loaded %+v", l)
		}
		if b, err := hex.DecodeString(l.Hash); err != nil || len(b) != 32 {
			t.Fatalf("hash %q", l.Hash)
		}
		if _, err := l.Def.JSON(); err != nil {
			t.Fatal(err)
		}
	})
}
