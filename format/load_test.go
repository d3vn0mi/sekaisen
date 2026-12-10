package format

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

const reviewLoopDir = "../testdata/fixtures/defs/review-loop"

// workCopy copies the review-loop fixture into a fresh folder and returns
// the pipeline file's path there.
func workCopy(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "work")
	if err := os.CopyFS(dir, os.DirFS(reviewLoopDir)); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "pipeline.yaml")
}

// rewrite replaces old with new in the file, once each pair; every old text
// must be there.
func rewrite(t *testing.T, file string, pairs ...string) {
	t.Helper()
	b, err := os.ReadFile(file) //nolint:gosec // a file of the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for i := 0; i+1 < len(pairs); i += 2 {
		if !strings.Contains(text, pairs[i]) {
			t.Fatalf("%q is not in the pipeline", pairs[i])
		}
		text = strings.Replace(text, pairs[i], pairs[i+1], 1)
	}
	write(t, file, text)
}

func write(t *testing.T, file, text string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil { //nolint:gosec // a file of the test's own folder
		t.Fatal(err)
	}
}

func mustLoadFile(t *testing.T, file string) *Loaded {
	t.Helper()
	l, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func briefKeys(l *Loaded) []string {
	keys := make([]string, 0, len(l.Briefs))
	for k := range l.Briefs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func wantLoadProblems(t *testing.T, l *Loaded, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(l.Problems, want) {
		t.Errorf("problems:\n%s\nwant:\n%s", strings.Join(l.Problems, "\n"), strings.Join(want, "\n"))
	}
}

func wantProblem(t *testing.T, l *Loaded, want string) {
	t.Helper()
	if !slices.Contains(l.Problems, want) {
		t.Errorf("no problem %q in:\n%s", want, strings.Join(l.Problems, "\n"))
	}
}

func TestLoadReviewLoop(t *testing.T) {
	l := mustLoadFile(t, filepath.Join(reviewLoopDir, "pipeline.yaml"))
	wantLoadProblems(t, l)
	if got := l.Def.Stages.Keys(); !slices.Equal(got, []string{"draft", "check", "publish", "done", "failed"}) {
		t.Errorf("stages %q", got)
	}
	if got := briefKeys(l); !slices.Equal(got, []string{"briefs/check.md", "briefs/draft.md"}) {
		t.Errorf("briefs %q", got)
	}
	abs, err := filepath.Abs(reviewLoopDir)
	if err != nil {
		t.Fatal(err)
	}
	if l.Dir != abs || l.File != filepath.Join(abs, "pipeline.yaml") {
		t.Errorf("file %s, dir %s", l.File, l.Dir)
	}
	text, err := os.ReadFile(filepath.Join(reviewLoopDir, "briefs", "draft.md"))
	if err != nil {
		t.Fatal(err)
	}
	if l.Briefs["briefs/draft.md"] != string(text) {
		t.Errorf("brief text %q", l.Briefs["briefs/draft.md"])
	}
}

// The hash is SHA-256 over the file, then "\x00<path>\x00<text>" for each
// brief, in brief order.
func TestLoadHash(t *testing.T) {
	file := filepath.Join(reviewLoopDir, "pipeline.yaml")
	a, b := mustLoadFile(t, file), mustLoadFile(t, file)
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(a.Hash) || a.Hash != b.Hash {
		t.Fatalf("hashes %s and %s", a.Hash, b.Hash)
	}
	h := sha256.New()
	for _, part := range []string{"pipeline.yaml", "briefs/check.md", "briefs/draft.md"} {
		data, err := os.ReadFile(filepath.Join(reviewLoopDir, part)) //nolint:gosec // a fixture of this repository
		if err != nil {
			t.Fatal(err)
		}
		if part != "pipeline.yaml" {
			h.Write([]byte("\x00" + part + "\x00"))
		}
		h.Write(data)
	}
	if want := hex.EncodeToString(h.Sum(nil)); a.Hash != want {
		t.Errorf("hash %s, want %s", a.Hash, want)
	}

	work := workCopy(t)
	before := mustLoadFile(t, work).Hash
	if before != a.Hash {
		t.Errorf("a copy hashes %s, the fixture %s", before, a.Hash)
	}
	write(t, filepath.Join(filepath.Dir(work), "briefs", "draft.md"), "A different brief.\n")
	afterBrief := mustLoadFile(t, work).Hash
	if afterBrief == before {
		t.Error("the hash did not change with a brief")
	}
	rewrite(t, work, "version: 1", "version: 2")
	if mustLoadFile(t, work).Hash == afterBrief {
		t.Error("the hash did not change with the definition")
	}

	// A file that fails to parse hashes its bytes alone.
	write(t, work, "a: [1, 2\n")
	sum := sha256.Sum256([]byte("a: [1, 2\n"))
	if got := mustLoadFile(t, work).Hash; got != hex.EncodeToString(sum[:]) {
		t.Errorf("unparseable file hash %s", got)
	}
}

func TestLoadRules(t *testing.T) {
	const end = "  done: { type: end, status: completed }"
	cases := []struct {
		name  string
		edits []string
		want  []string
	}{
		{"reserved stage types", []string{end, "  sub: { type: subpipeline }\n  par: { type: parallel }\n" + end},
			[]string{"stage sub: type subpipeline is reserved for a later format", "stage par: type parallel is reserved for a later format"}},
		{"reserved id run", []string{end, "  run: { type: end, status: failed }\n" + end}, []string{"stage id run is reserved"}},
		{"reserved id stage", []string{end, "  stage: { type: end, status: failed }\n" + end}, []string{"stage id stage is reserved"}},
		{"reserved id inputs", []string{end, "  inputs: { type: end, status: failed }\n" + end}, []string{"stage id inputs is reserved"}},
		{"reserved outcome", []string{"      drafted:\n", "      on_exhausted: { next: failed }\n      drafted:\n"},
			[]string{"stage draft: outcome name on_exhausted is reserved"}},
		{"who and poll", []string{"    who: operator\n", "    who: operator\n    poll: { fact: demo.ready, every: 5m }\n"},
			[]string{"stage publish: a gate has either who: operator or poll, not both"}},
		{"neither who nor poll", []string{"    who: operator\n", ""}, []string{"stage publish: a gate needs who: operator or poll"}},
		{"wait with neither", []string{end, "  pause: { type: wait, next: done }\n" + end}, []string{"stage pause: a wait has either for or until"}},
		{"wait with both", []string{end, `  pause: { type: wait, for: 1h, until: "2026-03-01T09:00:00Z", next: done }` + "\n" + end},
			[]string{"stage pause: a wait has either for or until"}},
		{"poll gate outcomes", []string{"    who: operator\n", "    poll: { fact: demo.ready, every: 5m }\n"},
			[]string{"stage publish: a poll gate declares exactly one outcome"}},
		{"timeout pointer", []string{"timeout: 24h", "timeout: tomorrow"}, []string{"/stages/publish/timeout: must match pattern ^[0-9]+[smhd]$"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			file := workCopy(t)
			rewrite(t, file, c.edits...)
			l := mustLoadFile(t, file)
			for _, w := range c.want {
				wantProblem(t, l, w)
			}
			if l.Def.Stages.Len() != 0 {
				t.Error("a definition that fails the schema must be empty")
			}
		})
	}

	t.Run("wait with one of for or until", func(t *testing.T) {
		file := workCopy(t)
		rewrite(t, file, end, "  pause: { type: wait, for: 1h, next: done }\n"+end)
		wantLoadProblems(t, mustLoadFile(t, file))
	})
	t.Run("allow list", func(t *testing.T) {
		file := workCopy(t)
		rewrite(t, file, "start: draft", "providers: { allow: [] }\nstart: draft")
		l := mustLoadFile(t, file)
		if len(l.Problems) != 1 || !strings.Contains(l.Problems[0], "providers") {
			t.Errorf("problems %q", l.Problems)
		}
		rewrite(t, file, "providers: { allow: [] }", "providers: { allow: [demo] }")
		wantLoadProblems(t, mustLoadFile(t, file))
	})
	// A key written as null is there, as in the reference: the gate below
	// has a who, so only the schema speaks.
	t.Run("null counts as present", func(t *testing.T) {
		file := workCopy(t)
		rewrite(t, file, "    who: operator\n", "    who: null\n")
		wantLoadProblems(t, mustLoadFile(t, file), `/stages/publish/who: must equal "operator"`)
	})
}

func TestLoadIdentifiers(t *testing.T) {
	const pattern = "^[a-z][a-z0-9_-]{0,63}$"
	cases := []struct{ old, new, where string }{
		{"id: review-loop", "id: Review-Loop", "/id"},
		{"agent: drafter", "agent: Drafter", "/stages/draft/agent"},
		{"  drafted:", "  Drafted:", "/stages/draft/outcomes/Drafted"},
		{"stages:\n", "stages:\n  9lives: { type: end, status: completed }\n", "/stages/9lives"},
		{"id: review-loop", "id: " + strings.Repeat("a", 65), "/id"},
	}
	for _, c := range cases {
		file := workCopy(t)
		rewrite(t, file, c.old, c.new)
		l := mustLoadFile(t, file)
		re := regexp.MustCompile("^" + regexp.QuoteMeta(c.where) + `: (property name )?must match pattern \^`)
		if !slices.ContainsFunc(l.Problems, re.MatchString) || !strings.Contains(strings.Join(l.Problems, "\n"), pattern) {
			t.Errorf("%s: problems %q", c.where, l.Problems)
		}
	}
	file := workCopy(t)
	rewrite(t, file, "id: review-loop", "id: r_2-"+strings.Repeat("x", 60))
	wantLoadProblems(t, mustLoadFile(t, file))
}

func TestLoadSchemasInTheFile(t *testing.T) {
	file := workCopy(t)
	rewrite(t, file, "    topic: { type: string }", "    topic: { type: blob }")
	l := mustLoadFile(t, file)
	if !slices.ContainsFunc(l.Problems, func(p string) bool { return strings.HasPrefix(p, "/inputs: ") }) {
		t.Errorf("problems %q", l.Problems)
	}

	file = workCopy(t)
	rewrite(t, file, "fields: { reason: string }", "fields: { reason: widget }")
	l = mustLoadFile(t, file)
	if !slices.ContainsFunc(l.Problems, func(p string) bool { return strings.HasPrefix(p, "/stages/draft/outcomes/blocked") }) {
		t.Errorf("problems %q", l.Problems)
	}
}

func TestLoadYAMLProblem(t *testing.T) {
	file := workCopy(t)
	write(t, file, "a: [1, 2\n")
	l := mustLoadFile(t, file)
	if len(l.Problems) != 1 || !strings.HasPrefix(l.Problems[0], "yaml: ") || strings.HasPrefix(l.Problems[0], "yaml: yaml: ") {
		t.Errorf("problems %q", l.Problems)
	}
	if l.Def == nil || l.Def.Stages.Len() != 0 || l.Def.Extensions == nil {
		t.Errorf("definition %+v", l.Def)
	}
	if len(l.Briefs) != 0 {
		t.Error("no brief is read")
	}
}

// A document that is empty, a comment, null or not a mapping is not a
// pipeline.
func TestLoadNotAnObject(t *testing.T) {
	for _, text := range []string{"", "# a comment\n", "null\n", "- 1\n", "hello\n"} {
		l, err := LoadBytes("/demo/pipeline.yaml", []byte(text), nil)
		if err != nil {
			t.Fatal(err)
		}
		wantLoadProblems(t, l, ": must be object")
		if b, err := l.Def.JSON(); err != nil || !strings.Contains(string(b), `"id": ""`) {
			t.Errorf("%q: definition %s %v", text, b, err)
		}
	}
}

func TestLoadExtensions(t *testing.T) {
	file := workCopy(t)
	b, err := os.ReadFile(file) //nolint:gosec // a file of the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	write(t, file, string(b)+"x-owner: demo\nx-meta: { a: 1 }\n")
	l := mustLoadFile(t, file)
	wantLoadProblems(t, l)
	if got := valueJSON(t, l.Def.Extensions); got != `{"x-owner":"demo","x-meta":{"a":1}}` {
		t.Errorf("extensions %s", got)
	}

	file = workCopy(t)
	rewrite(t, file, "    agent: drafter\n", "    agent: drafter\n    x-note: hi\n")
	l = mustLoadFile(t, file)
	if !slices.ContainsFunc(l.Problems, func(p string) bool { return strings.HasPrefix(p, "/stages/draft") }) {
		t.Errorf("a stage-level x- key loads: %q", l.Problems)
	}
}

func TestLoadBriefs(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		file := workCopy(t)
		if err := os.Remove(filepath.Join(filepath.Dir(file), "briefs", "check.md")); err != nil {
			t.Fatal(err)
		}
		l := mustLoadFile(t, file)
		wantLoadProblems(t, l, "brief briefs/check.md: cannot be read")
		if got := briefKeys(l); !slices.Equal(got, []string{"briefs/draft.md"}) {
			t.Errorf("briefs %q", got)
		}
	})
	t.Run("outside the folder", func(t *testing.T) {
		file := workCopy(t)
		rewrite(t, file, "briefs/draft.md", "../outside.md")
		write(t, filepath.Join(filepath.Dir(file), "..", "outside.md"), "not a brief\n")
		wantLoadProblems(t, mustLoadFile(t, file), "brief ../outside.md: must be inside the pipeline's folder")
	})
	t.Run("absolute", func(t *testing.T) {
		file := workCopy(t)
		abs := filepath.Join(filepath.Dir(file), "briefs", "draft.md")
		rewrite(t, file, "briefs/draft.md", abs)
		wantLoadProblems(t, mustLoadFile(t, file), "brief "+abs+": must be inside the pipeline's folder")
	})
	t.Run("a name that starts with two dots", func(t *testing.T) {
		file := workCopy(t)
		write(t, filepath.Join(filepath.Dir(file), "..briefs.md"), "x\n")
		rewrite(t, file, "briefs/draft.md", "..briefs.md")
		wantLoadProblems(t, mustLoadFile(t, file))
	})
	t.Run("a folder", func(t *testing.T) {
		file := workCopy(t)
		rewrite(t, file, "briefs/draft.md", "briefs")
		wantLoadProblems(t, mustLoadFile(t, file), "brief briefs: cannot be read")
	})
	t.Run("climbing back in", func(t *testing.T) {
		file := workCopy(t)
		rewrite(t, file, "briefs/draft.md", "briefs/../briefs/draft.md")
		l := mustLoadFile(t, file)
		wantLoadProblems(t, l)
		if _, ok := l.Briefs["briefs/../briefs/draft.md"]; !ok {
			t.Errorf("briefs are keyed as written: %q", briefKeys(l))
		}
	})
}

func TestLoadBriefLinks(t *testing.T) {
	canSymlink(t)
	t.Run("a file out of the folder", func(t *testing.T) {
		file := workCopy(t)
		work := filepath.Dir(file)
		outside := t.TempDir()
		write(t, filepath.Join(outside, "secret.md"), "not a brief\n")
		draft := filepath.Join(work, "briefs", "draft.md")
		if err := os.Remove(draft); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "secret.md"), draft); err != nil {
			t.Fatal(err)
		}
		l := mustLoadFile(t, file)
		wantLoadProblems(t, l, "brief briefs/draft.md: resolves outside the pipeline's folder")
		if got := briefKeys(l); !slices.Equal(got, []string{"briefs/check.md"}) {
			t.Errorf("briefs %q", got)
		}

		// A linked folder on the way out is caught the same way.
		if err := os.RemoveAll(filepath.Join(work, "briefs")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(outside, "briefs"), 0o700); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(outside, "briefs", "draft.md"), "x\n")
		write(t, filepath.Join(outside, "briefs", "check.md"), "x\n")
		if err := os.Symlink(filepath.Join(outside, "briefs"), filepath.Join(work, "briefs")); err != nil {
			t.Fatal(err)
		}
		wantLoadProblems(t, mustLoadFile(t, file),
			"brief briefs/check.md: resolves outside the pipeline's folder",
			"brief briefs/draft.md: resolves outside the pipeline's folder")
	})
	t.Run("a link that stays inside, and a folder reached through one", func(t *testing.T) {
		file := workCopy(t)
		work := filepath.Dir(file)
		if err := os.Mkdir(filepath.Join(work, "shared"), 0o700); err != nil {
			t.Fatal(err)
		}
		draft := filepath.Join(work, "briefs", "draft.md")
		if err := os.Rename(draft, filepath.Join(work, "shared", "draft.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../shared/draft.md", draft); err != nil {
			t.Fatal(err)
		}
		l := mustLoadFile(t, file)
		wantLoadProblems(t, l)
		if got := briefKeys(l); !slices.Equal(got, []string{"briefs/check.md", "briefs/draft.md"}) {
			t.Errorf("briefs %q", got)
		}
		link := work + "-link"
		if err := os.Symlink(work, link); err != nil {
			t.Fatal(err)
		}
		via := mustLoadFile(t, filepath.Join(link, "pipeline.yaml"))
		wantLoadProblems(t, via)
		if via.Hash != l.Hash || len(via.Briefs) != 2 || via.Briefs["briefs/draft.md"] != l.Briefs["briefs/draft.md"] {
			t.Errorf("through the link: %+v", via)
		}
	})
	t.Run("a dangling link", func(t *testing.T) {
		file := workCopy(t)
		draft := filepath.Join(filepath.Dir(file), "briefs", "draft.md")
		if err := os.Remove(draft); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("nowhere.md", draft); err != nil {
			t.Fatal(err)
		}
		wantLoadProblems(t, mustLoadFile(t, file), "brief briefs/draft.md: cannot be read")
	})
}

func TestLoadUnreadable(t *testing.T) {
	if _, err := Load(filepath.Join(reviewLoopDir, "no-such-pipeline.yaml")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing file: %v", err)
	}
	if _, err := Load(reviewLoopDir); err == nil {
		t.Error("a folder loads")
	}
}

// LoadBytes reads briefs through the caller's reader, which is asked only
// for paths that stay inside the folder as written.
func TestLoadBytesReader(t *testing.T) {
	data, err := os.ReadFile("../testdata/ts-golden-src/briefs-escape/pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	read := func(rel string) ([]byte, error) {
		asked = append(asked, rel)
		switch rel {
		case "briefs/ok.md":
			return []byte("ok\n"), nil
		case "briefs/link.md":
			return nil, fmt.Errorf("following %s: %w", rel, ErrBriefOutside)
		}
		return nil, fs.ErrNotExist
	}
	l, err := LoadBytes("/demo/pipeline.yaml", data, read)
	if err != nil {
		t.Fatal(err)
	}
	golden := readJSONStrings(t, "../testdata/ts-golden/negative/briefs-escape/problems.json")
	wantLoadProblems(t, l, golden...)
	if want := []string{"briefs/folder", "briefs/link.md", "briefs/missing.md", "briefs/ok.md"}; !slices.Equal(asked, want) {
		t.Errorf("asked for %q, want %q", asked, want)
	}
	if l.File != "/demo/pipeline.yaml" || l.Dir != "/demo" || l.Briefs["briefs/ok.md"] != "ok\n" {
		t.Errorf("loaded %+v", l)
	}

	// Without a reader every brief is a problem.
	l, err = LoadBytes("/demo/pipeline.yaml", data, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(l.Problems, "brief briefs/ok.md: cannot be read") || len(l.Briefs) != 0 {
		t.Errorf("problems %q", l.Problems)
	}
}

// Briefs are sorted by UTF-16 code unit, as the reference sorts them, which
// puts a character outside the BMP before U+E000.
func TestLoadBriefOrder(t *testing.T) {
	text := `format: 1
id: order
version: 1
start: a
stages:
  a: { type: agent, agent: drafter, brief: "` + "\ufffd" + `.md", outcomes: { done: { next: b } } }
  b: { type: agent, agent: drafter, brief: "` + "\ue000" + `.md", outcomes: { done: { next: c } } }
  c: { type: agent, agent: drafter, brief: "` + "\U0001F600" + `.md", outcomes: { done: { next: d } } }
  d: { type: agent, agent: drafter, brief: a.md, outcomes: { done: { next: e } } }
  e: { type: agent, agent: drafter, brief: a.md, outcomes: { done: { next: end } } }
  end: { type: end, status: completed }
`
	var asked []string
	l, err := LoadBytes("/demo/pipeline.yaml", []byte(text), func(rel string) ([]byte, error) {
		asked = append(asked, rel)
		return []byte(rel), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantLoadProblems(t, l)
	want := []string{"a.md", "\U0001F600.md", "\ue000.md", "\ufffd.md"}
	if !slices.Equal(asked, want) {
		t.Errorf("order %q, want %q", asked, want)
	}
}

// Brief text is decoded as the reference decodes it: each maximal invalid
// subsequence becomes one U+FFFD. Each expectation was recorded with Node's
// Buffer.toString("utf8"). The hash keeps the raw bytes.
func TestDecodeUTF8(t *testing.T) {
	cases := []struct {
		in   []byte
		want string
	}{
		{[]byte{0x61, 0xe2, 0x82}, "a\ufffd"},
		{[]byte{0xe2, 0x82, 0x41}, "\ufffdA"},
		{[]byte{0xe0, 0x80, 0x41}, "\ufffd\ufffdA"},
		{[]byte{0xed, 0xa0, 0x80}, "\ufffd\ufffd\ufffd"},
		{[]byte{0xf0, 0x90, 0x80}, "\ufffd"},
		{[]byte{0xf4, 0x90, 0x80, 0x80}, "\ufffd\ufffd\ufffd\ufffd"},
		{[]byte{0xff, 0xfe}, "\ufffd\ufffd"},
		{[]byte{0xc0, 0xaf}, "\ufffd\ufffd"},
		{[]byte{0xf0, 0x9f, 0x98, 0x80, 0xf0, 0x9f}, "\U0001F600\ufffd"},
		{[]byte{0xef, 0xbb, 0xbf, 0x41}, "\ufeffA"},
		{[]byte{0x80}, "\ufffd"},
		{[]byte("plain"), "plain"},
	}
	for _, c := range cases {
		if got := decodeUTF8(c.in); got != c.want {
			t.Errorf("% x: %q, want %q", c.in, got, c.want)
		}
	}

	raw := []byte{0x61, 0xe2, 0x82}
	text := "format: 1\nid: a\nversion: 1\nstart: a\nstages:\n  a: { type: agent, agent: drafter, brief: b.md, outcomes: { done: { next: end } } }\n  end: { type: end, status: completed }\n"
	l, err := LoadBytes("/demo/pipeline.yaml", []byte(text), func(string) ([]byte, error) { return raw, nil })
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	h.Write([]byte(text))
	h.Write([]byte("\x00b.md\x00"))
	h.Write(raw)
	if l.Briefs["b.md"] != "a\ufffd" || l.Hash != hex.EncodeToString(h.Sum(nil)) {
		t.Errorf("brief %q, hash %s", l.Briefs["b.md"], l.Hash)
	}
	// The bytes are kept as read, a copy, and load again to the same hash;
	// the decoded text would not.
	if !bytes.Equal(l.BriefBytes["b.md"], raw) || len(l.BriefBytes) != 1 {
		t.Fatalf("brief bytes %q", l.BriefBytes)
	}
	raw[0] = 'X'
	if l.BriefBytes["b.md"][0] != 'a' {
		t.Fatal("BriefBytes follows the reader's buffer")
	}
	again, err := LoadBytes(l.File, l.Source, func(string) ([]byte, error) { return l.BriefBytes["b.md"], nil })
	if err != nil || again.Hash != l.Hash {
		t.Fatalf("reloaded from the bytes: %v, hash %s", err, again.Hash)
	}
	decoded, err := LoadBytes(l.File, l.Source, func(string) ([]byte, error) { return []byte(l.Briefs["b.md"]), nil })
	if err != nil || decoded.Hash == l.Hash {
		t.Fatalf("reloaded from the text: %v, hash %s", err, decoded.Hash)
	}
}

// Go differs from the reference on stage types that name a JavaScript
// prototype member: there the type lookup finds the member and the load
// fails with "schema: /$ref: unresolved $ref: #/$defs/function Object() …";
// here the type is unknown like any other.
func TestLoadPrototypeStageTypes(t *testing.T) {
	text := "format: 1\nid: a\nversion: 1\nstart: s\nstages:\n" +
		"  s: { type: constructor }\n  t: { type: __proto__ }\n  u: { type: toString }\n" +
		"  v: { type: 5 }\n  w: { type: null }\n  x: { type: [agent] }\n  y: { type: {a: 1} }\n  z: {}\n"
	l, err := LoadBytes("/demo/pipeline.yaml", []byte(text), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantLoadProblems(t, l,
		`stage s: unknown type "constructor"`,
		`stage t: unknown type "__proto__"`,
		`stage u: unknown type "toString"`,
		"stage v: unknown type 5",
		"stage w: unknown type null",
		`stage x: unknown type ["agent"]`,
		`stage y: unknown type {"a":1}`,
		"stage z: unknown type undefined")
}

// Go differs from the reference on a top-level __proto__ key: there the
// copy into the document sets its prototype and the key disappears; here it
// is a key like any other, which the schema refuses.
func TestLoadTopLevelProto(t *testing.T) {
	text := "format: 1\nid: a\nversion: 1\nstart: s\n__proto__: { x: 1 }\nstages:\n  s: { type: end, status: completed }\n"
	l, err := LoadBytes("/demo/pipeline.yaml", []byte(text), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantLoadProblems(t, l, "/__proto__: unexpected property")
}

// A shorthand field named __proto__ loads and stays in the schema; the
// reference drops it (see TestProtoFieldValidates for its validation).
func TestLoadProtoField(t *testing.T) {
	file := workCopy(t)
	rewrite(t, file, "fields: { reason: string }", "fields: { __proto__: string }")
	l := mustLoadFile(t, file)
	wantLoadProblems(t, l)
	draft, _ := l.Def.Stages.Get("draft")
	blocked, _ := draft.(*AgentStage).Outcomes.Get("blocked")
	if got := valueJSON(t, blocked.Fields); got != `{"type":"object","properties":{"__proto__":{"type":"string"}},"required":["__proto__"],"additionalProperties":false}` {
		t.Errorf("fields %s", got)
	}
}

// A validation that cannot finish replaces every problem with one.
func TestLoadSchemaError(t *testing.T) {
	l := mustLoadFile(t, "../testdata/ts-golden-src/schema-steps/pipeline.yaml")
	if len(l.Problems) != 1 || !strings.HasPrefix(l.Problems[0], "schema: ") {
		t.Errorf("problems %q", l.Problems)
	}
	if l.Def.ID != "schema-steps" || l.Def.Stages.Len() != 0 {
		t.Errorf("definition %+v", l.Def)
	}
}

func TestLoadConcurrent(t *testing.T) {
	file := filepath.Join(reviewLoopDir, "pipeline.yaml")
	want := mustLoadFile(t, file).Hash
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			l, err := Load(file)
			switch {
			case err != nil:
				errs <- err
			case l.Hash != want || len(l.Problems) != 0:
				errs <- fmt.Errorf("hash %s, problems %q", l.Hash, l.Problems)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// A hostile pattern in the file is refused, and loading it allocates
// little: the pattern is bounded before anything grows with it.
func TestLoadHostilePattern(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(reviewLoopDir, "pipeline.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for hostile, problem := range map[string]string{
		strings.Repeat("(?<", 1<<20/3): "pattern too long",
		"(?:" + strings.Repeat("(?<a>x)|", 2999) + "(?<a>x))" + strings.Repeat(`\k<a>`, 3000): "pattern too long",
		"(?:" + strings.Repeat("(?<a>x)|", 999) + "(?<a>x))" + strings.Repeat(`\k<a>`, 1000):  "too many backreferences",
	} {
		file := strings.Replace(string(data), "    topic: { type: string }", "    topic: { type: string, pattern: '"+hostile+"' }", 1)
		var l *Loaded
		n := allocated(func() {
			l, err = LoadBytes("/demo/pipeline.yaml", []byte(file), nil)
		})
		if err != nil {
			t.Fatal(err)
		}
		if n > 256<<20 {
			t.Errorf("loading allocated %d bytes", n)
		}
		want := "/inputs: /properties/topic/pattern: invalid pattern: " + problem
		if !slices.ContainsFunc(l.Problems, func(p string) bool { return strings.HasPrefix(p, want) }) {
			t.Errorf("problems %.200q, want one starting %q", l.Problems, want)
		}
	}
}

// FolderReader gives LoadBytes the folder rules Load has: a link out of the
// folder is refused, one that stays inside is followed.
func TestFolderReader(t *testing.T) {
	canSymlink(t)
	file := workCopy(t)
	work := filepath.Dir(file)
	outside := t.TempDir()
	write(t, filepath.Join(outside, "secret.md"), "not a brief\n")
	draft := filepath.Join(work, "briefs", "draft.md")
	if err := os.Remove(draft); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.md"), draft); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file) //nolint:gosec // a file of the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	read, done := FolderReader(work)
	defer done()
	l, err := LoadBytes(file, data, read)
	if err != nil {
		t.Fatal(err)
	}
	wantLoadProblems(t, l, "brief briefs/draft.md: resolves outside the pipeline's folder")
	if got := briefKeys(l); !slices.Equal(got, []string{"briefs/check.md"}) {
		t.Errorf("briefs %q", got)
	}
	write(t, filepath.Join(work, "..", "beside.md"), "not a brief\n")
	if _, err := read("../beside.md"); !errors.Is(err, ErrBriefOutside) {
		t.Errorf("a path out of the folder: %v", err)
	}
}

// Source keeps the pipeline file's bytes, a copy, whether or not the file
// loads, and loading Source again over the same briefs gives the same hash:
// that is how a run pinned to a definition finds it again.
func TestLoadSource(t *testing.T) {
	l, err := Load(reviewLoopDir + "/pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(reviewLoopDir + "/pipeline.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(l.Source) != string(data) || len(l.Briefs) == 0 || len(l.BriefBytes) != len(l.Briefs) {
		t.Fatalf("Source %d bytes, briefs %d, brief bytes %d", len(l.Source), len(l.Briefs), len(l.BriefBytes))
	}
	again, err := LoadBytes(l.File, l.Source, func(rel string) ([]byte, error) {
		b, ok := l.BriefBytes[rel]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return b, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.Hash != l.Hash || len(again.Problems) != 0 {
		t.Errorf("reloaded hash %s, want %s; problems %q", again.Hash, l.Hash, again.Problems)
	}

	for _, text := range []string{"a: [", "- 1", "format: 2", ""} {
		data := []byte(text)
		l, err := LoadBytes("/demo/pipeline.yaml", data, nil)
		if err != nil {
			t.Fatal(err)
		}
		if string(l.Source) != text || len(l.Problems) == 0 {
			t.Errorf("%q: Source %q, problems %q", text, l.Source, l.Problems)
		}
		if len(data) > 0 {
			data[0] = '#'
			if string(l.Source) != text {
				t.Errorf("%q: Source follows the caller's buffer", text)
			}
		}
	}
}

// withSupervisor is the review-loop fixture, copied, with a supervisor
// line written before start.
func withSupervisor(t *testing.T, line string) string {
	t.Helper()
	file := workCopy(t)
	rewrite(t, file, "start: draft", line+"\nstart: draft")
	return file
}

func TestLoadSupervisorString(t *testing.T) {
	l := mustLoadFile(t, withSupervisor(t, "supervisor: check"))
	wantLoadProblems(t, l)
	if got := l.Def.Supervisor; got == nil || *got != (Supervisor{Stage: "check", Max: 5}) {
		t.Fatalf("supervisor %+v", got)
	}
	b, err := l.Def.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if want := "\"start\": \"draft\",\n  \"supervisor\": {\n    \"stage\": \"check\",\n    \"max\": 5\n  },\n  \"stages\""; !strings.Contains(string(b), want) {
		t.Errorf("definition has no %q after start:\n%s", want, b)
	}
}

func TestLoadSupervisorObject(t *testing.T) {
	l := mustLoadFile(t, withSupervisor(t, "supervisor: { stage: check, max: 2 }"))
	wantLoadProblems(t, l)
	if got := l.Def.Supervisor; got == nil || *got != (Supervisor{Stage: "check", Max: 2}) {
		t.Fatalf("supervisor %+v", got)
	}
	l = mustLoadFile(t, withSupervisor(t, "supervisor: { stage: check }"))
	wantLoadProblems(t, l)
	if got := l.Def.Supervisor; got == nil || *got != (Supervisor{Stage: "check", Max: 5}) {
		t.Fatalf("supervisor without max %+v", got)
	}
}

func TestLoadSupervisorMaxZeroRefused(t *testing.T) {
	const oneOf = "/supervisor: must match exactly one of oneOf (matched 0)"
	for _, line := range []string{
		"supervisor: { stage: check, max: 0 }",
		"supervisor: { stage: check, max: -1 }",
		"supervisor: { stage: check, max: 1.5 }",
		"supervisor: { max: 2 }",
		"supervisor: { stage: check, max: 2, every: 1h }",
		"supervisor: { stage: Check }",
		"supervisor: Check",
		"supervisor: $supervisor",
		"supervisor: 3",
	} {
		t.Run(line, func(t *testing.T) {
			l := mustLoadFile(t, withSupervisor(t, line))
			wantLoadProblems(t, l, oneOf)
			if l.Def.Supervisor != nil || l.Def.Stages.Len() != 0 {
				t.Error("a definition that fails the schema must be empty")
			}
		})
	}
}

// A max the schema accepts as an integer but a Go int cannot hold is a
// problem, never a wrapped number.
func TestLoadSupervisorMaxOutOfRange(t *testing.T) {
	l := mustLoadFile(t, withSupervisor(t, "supervisor: { stage: check, max: 100000000000000000000 }"))
	wantLoadProblems(t, l, "/supervisor/max: number 100000000000000000000 is out of range")
}

// handoff is reserved only beside a supervisor, whose hand-off its
// placeholders read; a malformed supervisor still reserves it.
func TestLoadHandoffStageReserved(t *testing.T) {
	for _, line := range []string{"supervisor: check", "supervisor: { stage: check, max: 0 }"} {
		t.Run(line, func(t *testing.T) {
			file := withSupervisor(t, line)
			rewrite(t, file, "  done: { type: end, status: completed }", "  handoff: { type: end, status: failed }\n  done: { type: end, status: completed }")
			l := mustLoadFile(t, file)
			wantProblem(t, l, "stage id handoff is reserved")
			if l.Def.Stages.Len() != 0 {
				t.Error("a definition that fails the schema must be empty")
			}
		})
	}
}

// Without a supervisor, a stage may be named handoff, as before the
// supervisor existed.
func TestLoadHandoffStageWithoutSupervisor(t *testing.T) {
	file := workCopy(t)
	rewrite(t, file, "  done: { type: end, status: completed }", "  handoff: { type: end, status: failed }\n  done: { type: end, status: completed }")
	l := mustLoadFile(t, file)
	wantLoadProblems(t, l)
	if _, ok := l.Def.Stages.Get("handoff"); !ok || l.Def.Supervisor != nil {
		t.Fatalf("stages %v, supervisor %+v", l.Def.Stages.Keys(), l.Def.Supervisor)
	}
}

// dollarTargets is the review-loop fixture with a supervisor and the target
// target written at every place a target can stand: an outcome's next, a
// branch's to, on_exhausted, a gate's on_timeout.next, an action's and a
// wait's next, and a check's outcome.
func dollarTargets(t *testing.T, target string) string {
	t.Helper()
	file := withSupervisor(t, "supervisor: check")
	rewrite(t, file,
		"        fields: { reason: string }\n        next: failed", "        fields: { reason: string }\n        next: "+target,
		"    brief: briefs/draft.md\n", "    brief: briefs/draft.md\n    on_exhausted: "+target+"\n",
		"          - { to: failed }", "          - { to: "+target+" }",
		"    on_timeout: { remind: 24h }", "    on_timeout: { next: "+target+" }",
		"  done: { type: end, status: completed }", "  notify: { type: action, action: demo.notify, next: "+target+", on_exhausted: "+target+" }\n"+
			"  pause: { type: wait, for: 1h, next: "+target+" }\n"+
			"  probe: { type: check, check: demo.ready, outcomes: { ready: "+target+", waiting: done } }\n"+
			"  done: { type: end, status: completed }",
	)
	return file
}

func TestLoadDollarTargetsPassSchema(t *testing.T) {
	for _, target := range []string{TargetSupervisor, TargetResume} {
		t.Run(target, func(t *testing.T) {
			l := mustLoadFile(t, dollarTargets(t, target))
			wantLoadProblems(t, l)
			d := l.Def
			draft := mustStage[*AgentStage](t, d, "draft")
			blocked, _ := draft.Outcomes.Get("blocked")
			check := mustStage[*AgentStage](t, d, "check")
			fail, _ := check.Outcomes.Get("fail")
			probe := mustStage[*CheckStage](t, d, "probe")
			ready, _ := probe.Outcomes.Get("ready")
			action := mustStage[*ActionStage](t, d, "notify")
			got := []string{
				blocked.Next.Stage,
				*draft.OnExhausted,
				fail.Next.Branches[1].To,
				mustStage[*GateStage](t, d, "publish").OnTimeout.Next,
				action.Next,
				*action.OnExhausted,
				mustStage[*WaitStage](t, d, "pause").Next,
				ready,
			}
			for i, g := range got {
				if g != target {
					t.Errorf("target %d is %q, want %q", i, g, target)
				}
			}
		})
	}
}

func mustStage[S Stage](t *testing.T, d *Definition, id string) S {
	t.Helper()
	st, ok := d.Stages.Get(id)
	if !ok {
		t.Fatalf("no stage %s", id)
	}
	s, ok := st.(S)
	if !ok {
		t.Fatalf("stage %s is %T", id, st)
	}
	return s
}

// A $ name other than the two is refused at every target the schema
// patterns; nothing else that loaded before is. A check stage's outcomes
// keep their own rule, any non-empty string, so the problem of an empty one
// stays as it was; a $ name there is left to the references check.
func TestLoadOtherDollarRefused(t *testing.T) {
	const pattern = `^(\$supervisor|\$resume|[^$][\s\S]*)?$`
	const oneOf = "must match exactly one of oneOf (matched 0)"
	for _, target := range []string{"$foo", "$Supervisor", "$supervisors", "$", "$$resume"} {
		t.Run(target, func(t *testing.T) {
			l := mustLoadFile(t, dollarTargets(t, `"`+target+`"`))
			wantLoadProblems(t, l,
				"/stages/draft/on_exhausted: must match pattern "+pattern,
				"/stages/draft/outcomes/blocked/next: "+oneOf,
				"/stages/check/outcomes/fail/next: "+oneOf,
				"/stages/publish/on_timeout: "+oneOf,
				"/stages/notify/next: must match pattern "+pattern,
				"/stages/notify/on_exhausted: must match pattern "+pattern,
				"/stages/pause/next: must match pattern "+pattern,
			)
			if l.Def.Stages.Len() != 0 {
				t.Error("a definition that fails the schema must be empty")
			}
		})
	}
}

func TestTargetNames(t *testing.T) {
	cases := []struct {
		s                  string
		supervisor, resume bool
	}{
		{"$supervisor", true, false},
		{"$resume", false, true},
		{"supervisor", false, false},
		{"resume", false, false},
		{"$foo", false, false},
		{"", false, false},
	}
	for _, c := range cases {
		if got := IsSupervisorTarget(c.s); got != c.supervisor {
			t.Errorf("IsSupervisorTarget(%q) = %v", c.s, got)
		}
		if got := IsResumeTarget(c.s); got != c.resume {
			t.Errorf("IsResumeTarget(%q) = %v", c.s, got)
		}
	}
}

// The target pattern refuses only the other $ names: a target that loaded
// before still loads, and an empty one gets the problems it got before.
func TestLoadTargetsValidBeforeStillLoad(t *testing.T) {
	file := dollarTargets(t, `"Gone.Stage"`)
	wantLoadProblems(t, mustLoadFile(t, file))

	file = workCopy(t)
	rewrite(t, file, "    brief: briefs/draft.md\n", "    brief: briefs/draft.md\n    on_exhausted: \"\"\n")
	l := mustLoadFile(t, file)
	wantLoadProblems(t, l)
	if got := mustStage[*AgentStage](t, l.Def, "draft").OnExhausted; got == nil || *got != "" {
		t.Errorf("on_exhausted %v", got)
	}

	const empty = `""`
	l = mustLoadFile(t, dollarTargets(t, empty))
	const oneOf = "must match exactly one of oneOf (matched 0)"
	wantLoadProblems(t, l,
		"/stages/draft/outcomes/blocked/next: "+oneOf,
		"/stages/check/outcomes/fail/next: "+oneOf,
		"/stages/publish/on_timeout: "+oneOf,
		"/stages/notify/next: must have at least 1 characters",
		"/stages/pause/next: must have at least 1 characters",
		"/stages/probe/outcomes/ready: must have at least 1 characters",
	)
}
