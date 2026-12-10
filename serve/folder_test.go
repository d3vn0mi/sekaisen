package serve

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// copyTree copies the folder src into dst.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o700)
		}
		data, err := os.ReadFile(p) //nolint:gosec // the test copies its own fixture folder
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o600) //nolint:gosec // the destination is the test's own scratch folder
	})
	if err != nil {
		t.Fatal(err)
	}
}

// pipelinesCopy is a scratch copy of the two sample pipelines.
func pipelinesCopy(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	copyTree(t, "testdata/pipelines", dir)
	return dir
}

var testCaps = adapter.Capabilities{TurnCap: 90 * time.Minute, MaxConcurrent: 4}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func state(t *testing.T, f *Folder, id string) PipelineState {
	t.Helper()
	s, ok := f.State(id)
	if !ok {
		t.Fatalf("no state for %q", id)
	}
	return s
}

func hasFinding(fs []diag.Finding, sub string) bool {
	for _, f := range fs {
		if strings.Contains(f.Message, sub) {
			return true
		}
	}
	return false
}

func TestFolderLoadsTwoPipelines(t *testing.T) {
	f, err := OpenFolder(pipelinesCopy(t), nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	states := f.States()
	if len(states) != 2 || states[0].ID != "demo" || states[1].ID != "review" {
		t.Fatalf("states = %+v", states)
	}
	for _, s := range states {
		if !s.Ready || s.Version != 1 || s.Hash == "" {
			t.Errorf("%s: %+v", s.ID, s)
		}
		if l, ok := f.Current(s.ID); !ok || l.Hash != s.Hash || l.Def.ID != s.ID {
			t.Errorf("%s: Current = %v, %v", s.ID, l, ok)
		}
	}
	if _, ok := f.Current("nothing"); ok {
		t.Error("Current found an unknown pipeline")
	}
	if _, ok := f.State("nothing"); ok {
		t.Error("State found an unknown pipeline")
	}
}

func TestFolderRefusesOneWithAnErrorFinding(t *testing.T) {
	dir := pipelinesCopy(t)
	// the gate's outcome goes to a stage that does not exist
	write(t, filepath.Join(dir, "review", "pipeline.yaml"), strings.Replace(mustRead(t, filepath.Join(dir, "review", "pipeline.yaml")), "next: done", "next: nowhere", 1))
	f, err := OpenFolder(dir, nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	bad := state(t, f, "review")
	if bad.Ready || bad.Version != 0 || bad.Hash != "" || !diag.HasErrors(bad.Findings) {
		t.Errorf("review: %+v", bad)
	}
	if _, ok := f.Current("review"); ok {
		t.Error("a refused pipeline is current")
	}
	if !state(t, f, "demo").Ready {
		t.Error("the other pipeline did not load")
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p) //nolint:gosec // the test names its own scratch file
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFolderRefusesIDThatIsNotTheFolderName(t *testing.T) {
	dir := pipelinesCopy(t)
	if err := os.Rename(filepath.Join(dir, "demo"), filepath.Join(dir, "other")); err != nil {
		t.Fatal(err)
	}
	f, _ := OpenFolder(dir, nil, testCaps)
	s := state(t, f, "other")
	if s.Ready || !hasFinding(s.Findings, `must equal its folder name`) {
		t.Errorf("other: %+v", s)
	}
	if _, ok := f.Current("other"); ok {
		t.Error("current under the folder's name")
	}
	if _, ok := f.Current("demo"); ok {
		t.Error("current under the definition's id")
	}
}

func TestFolderRefusesUnloadableEntries(t *testing.T) {
	dir := pipelinesCopy(t)
	if err := os.MkdirAll(filepath.Join(dir, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "broken", "pipeline.yaml"), "format: 1\nid: [\n")
	write(t, filepath.Join(dir, ".hidden", "pipeline.yaml"), "x")
	write(t, filepath.Join(dir, "stray.txt"), "not a pipeline")
	f, _ := OpenFolder(dir, nil, testCaps)
	if s := state(t, f, "empty"); s.Ready || !hasFinding(s.Findings, "no pipeline.yaml") {
		t.Errorf("empty: %+v", s)
	}
	if s := state(t, f, "broken"); s.Ready || !diag.HasErrors(s.Findings) {
		t.Errorf("broken: %+v", s)
	}
	for _, s := range f.States() {
		if s.ID == ".hidden" || s.ID == "stray.txt" {
			t.Errorf("listed %q", s.ID)
		}
	}
}

func TestFolderRefusesLinkLeadingOutside(t *testing.T) {
	outside := t.TempDir()
	copyTree(t, "testdata/pipelines/demo", filepath.Join(outside, "demo"))
	dir := pipelinesCopy(t)
	if err := os.Symlink(filepath.Join(outside, "demo"), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	// a pipeline.yaml that is a link out of its own folder
	if err := os.MkdirAll(filepath.Join(dir, "filelink"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "demo", "pipeline.yaml"), filepath.Join(dir, "filelink", "pipeline.yaml")); err != nil {
		t.Fatal(err)
	}
	// a link to a folder inside the pipelines folder is fine
	if err := os.Symlink(filepath.Join(dir, "review"), filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	// and so is a link to the pipelines folder itself, but not as a pipeline
	if err := os.Symlink(dir, filepath.Join(dir, "self")); err != nil {
		t.Fatal(err)
	}
	f, _ := OpenFolder(dir, nil, testCaps)
	if s := state(t, f, "linked"); s.Ready || !hasFinding(s.Findings, "leads outside") {
		t.Errorf("linked: %+v", s)
	}
	if s := state(t, f, "filelink"); s.Ready || !hasFinding(s.Findings, "leads outside") {
		t.Errorf("filelink: %+v", s)
	}
	if s := state(t, f, "self"); s.Ready {
		t.Errorf("self: %+v", s)
	}
	// the alias holds the id "review", not "alias"
	if s := state(t, f, "alias"); s.Ready || !hasFinding(s.Findings, "must equal its folder name") {
		t.Errorf("alias: %+v", s)
	}
}

func TestOpenFolderRefusesMissingAndNonFolder(t *testing.T) {
	if _, err := OpenFolder(filepath.Join(t.TempDir(), "absent"), nil, testCaps); err == nil {
		t.Error("a missing folder was opened")
	}
	file := filepath.Join(t.TempDir(), "file")
	write(t, file, "x")
	if _, err := OpenFolder(file, nil, testCaps); err == nil {
		t.Error("a file was opened as a folder")
	}
}

func TestFolderReloadVersions(t *testing.T) {
	dir := pipelinesCopy(t)
	f, _ := OpenFolder(dir, nil, testCaps)
	before := state(t, f, "demo")
	if s := f.Reload(); s[0].Version != 1 || s[0].Hash != before.Hash {
		t.Errorf("an unchanged reload moved the version: %+v", s[0])
	}
	write(t, filepath.Join(dir, "demo", "briefs", "build.md"), "Build it differently.\n")
	f.Reload()
	after := state(t, f, "demo")
	if after.Version != 2 || after.Hash == before.Hash || !after.Ready {
		t.Errorf("after a changed brief: %+v", after)
	}
	// a new folder appears, an old one goes
	copyTree(t, filepath.Join(dir, "review"), filepath.Join(dir, "extra"))
	write(t, filepath.Join(dir, "extra", "pipeline.yaml"), strings.Replace(mustRead(t, filepath.Join(dir, "extra", "pipeline.yaml")), "id: review", "id: extra", 1))
	if err := os.RemoveAll(filepath.Join(dir, "review")); err != nil {
		t.Fatal(err)
	}
	f.Reload()
	if _, ok := f.Current("review"); ok {
		t.Error("a removed folder is still current")
	}
	if !state(t, f, "extra").Ready {
		t.Error("a new folder was not loaded")
	}
}

// A reload never changes what an earlier Current returned, and a run
// started before it keeps the version it started on while a run started
// after it gets the new one.
func TestFolderReloadKeepsPin(t *testing.T) {
	dir := pipelinesCopy(t)
	f, err := OpenFolder(dir, nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	st := memstore.New()
	e, err := engine.New(engine.Options{Store: st, Harness: fakeharness.New(), Definitions: f})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	oldLoaded, _ := f.Current("demo")
	oldHash, oldSource := oldLoaded.Hash, string(oldLoaded.Source)

	first, err := e.StartRun(ctx, "demo", nil, engine.StartOptions{Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(dir, "demo", "briefs", "build.md"), "A new brief.\n")
	write(t, filepath.Join(dir, "demo", "pipeline.yaml"), strings.Replace(mustRead(t, filepath.Join(dir, "demo", "pipeline.yaml")), "deadline: 30m", "deadline: 45m", 1))
	f.Reload()

	if oldLoaded.Hash != oldHash || string(oldLoaded.Source) != oldSource {
		t.Error("a reload changed a definition already handed out")
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := e.StartRun(ctx, "demo", nil, engine.StartOptions{Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.Status(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.Status(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	newLoaded, _ := f.Current("demo")
	if a.Run.DefHash != oldHash {
		t.Errorf("the running run moved to %s", a.Run.DefHash)
	}
	if b.Run.DefHash != newLoaded.Hash || newLoaded.Hash == oldHash {
		t.Errorf("the new run is on %s, the folder holds %s, the old was %s", b.Run.DefHash, newLoaded.Hash, oldHash)
	}
}

// A new version that fails its checks leaves the last good one in place, and
// the state says why; a later good version replaces it.
func TestFolderReloadKeepsLastGood(t *testing.T) {
	dir := pipelinesCopy(t)
	f, _ := OpenFolder(dir, nil, testCaps)
	good, _ := f.Current("review")
	file := filepath.Join(dir, "review", "pipeline.yaml")
	orig := mustRead(t, file)

	write(t, file, strings.Replace(orig, "next: approve", "next: nowhere", 1))
	states := f.Reload()
	cur, ok := f.Current("review")
	if !ok || cur != good {
		t.Fatal("the last good version is not current")
	}
	s := states[1]
	if s.ID != "review" || !s.Ready || s.Version != 1 || s.Hash != good.Hash {
		t.Errorf("state = %+v", s)
	}
	if !hasFinding(s.Findings, "a newer version was refused; version 1 stays in place") || !diag.HasErrors(s.Findings) || len(s.Findings) < 2 {
		t.Errorf("findings = %+v", s.Findings)
	}

	// an unparsable file too
	write(t, file, "format: 1\nid: [\n")
	f.Reload()
	if cur, _ := f.Current("review"); cur != good {
		t.Error("a broken file replaced the last good version")
	}

	// a good one again
	write(t, file, strings.Replace(orig, "Ship it?", "Ship it now?", 1))
	f.Reload()
	cur, _ = f.Current("review")
	if cur == good || cur.Hash == good.Hash {
		t.Error("a good version did not replace the last good one")
	}
	if s := state(t, f, "review"); s.Version != 2 || s.Hash != cur.Hash || hasFinding(s.Findings, "refused") {
		t.Errorf("state = %+v", s)
	}
}

func TestFolderReloadWhenTheFolderVanishes(t *testing.T) {
	dir := pipelinesCopy(t)
	f, _ := OpenFolder(dir, nil, testCaps)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	states := f.Reload()
	if len(states) != 2 {
		t.Fatalf("states = %+v", states)
	}
	for _, s := range states {
		if !s.Ready || !hasFinding(s.Findings, "cannot be read") {
			t.Errorf("%+v", s)
		}
		if _, ok := f.Current(s.ID); !ok {
			t.Errorf("%s lost its last good version", s.ID)
		}
	}
}
