package serve

import (
	"context"
	"io"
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
	if len(states) != 2 || states[0].ID != "approval" || states[1].ID != "demo" {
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
	write(t, filepath.Join(dir, "approval", "pipeline.yaml"), strings.Replace(mustRead(t, filepath.Join(dir, "approval", "pipeline.yaml")), "next: done", "next: nowhere", 1))
	f, err := OpenFolder(dir, nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	bad := state(t, f, "approval")
	if bad.Ready || bad.Version != 0 || bad.Hash != "" || !diag.HasErrors(bad.Findings) {
		t.Errorf("approval: %+v", bad)
	}
	if _, ok := f.Current("approval"); ok {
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
	if err := os.Symlink(filepath.Join(dir, "approval"), filepath.Join(dir, "alias")); err != nil {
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
	// the alias holds the id "approval", not "alias"
	if s := state(t, f, "alias"); s.Ready || !hasFinding(s.Findings, "must equal its folder name") {
		t.Errorf("alias: %+v", s)
	}
}

func TestOpenFolderRefusesUnreadable(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o300); err != nil { //nolint:gosec // a folder that can be entered but not listed
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // so the scratch folder can be removed
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	if _, err := OpenFolder(dir, nil, testCaps); err == nil {
		t.Error("an unreadable folder was opened")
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
	if f.Reload(); state(t, f, "demo").Version != 1 || state(t, f, "demo").Hash != before.Hash {
		t.Errorf("an unchanged reload moved the version: %+v", state(t, f, "demo"))
	}
	write(t, filepath.Join(dir, "demo", "briefs", "build.md"), "Build it differently.\n")
	f.Reload()
	after := state(t, f, "demo")
	if after.Version != 2 || after.Hash == before.Hash || !after.Ready {
		t.Errorf("after a changed brief: %+v", after)
	}
	// a new folder appears, an old one goes
	copyTree(t, filepath.Join(dir, "approval"), filepath.Join(dir, "extra"))
	write(t, filepath.Join(dir, "extra", "pipeline.yaml"), strings.Replace(mustRead(t, filepath.Join(dir, "extra", "pipeline.yaml")), "id: approval", "id: extra", 1))
	if err := os.RemoveAll(filepath.Join(dir, "approval")); err != nil {
		t.Fatal(err)
	}
	f.Reload()
	if _, ok := f.Current("approval"); ok {
		t.Error("a removed folder is still current")
	}
	if !state(t, f, "extra").Ready {
		t.Error("a new folder was not loaded")
	}
}

// A pipeline removed and added back keeps counting its versions, so one
// version number never names two hashes. Added back broken, it has no
// version and is not ready; the old definition does not come back.
func TestFolderReloadVersionsAfterRemoval(t *testing.T) {
	dir := pipelinesCopy(t)
	f, _ := OpenFolder(dir, nil, testCaps)
	demo := filepath.Join(dir, "demo")
	write(t, filepath.Join(demo, "briefs", "build.md"), "Build it differently.\n")
	f.Reload()
	v2 := state(t, f, "demo")
	if v2.Version != 2 {
		t.Fatalf("before removal: %+v", v2)
	}
	moved := filepath.Join(t.TempDir(), "demo")
	if err := os.Rename(demo, moved); err != nil {
		t.Fatal(err)
	}
	f.Reload()
	if _, ok := f.State("demo"); ok {
		t.Fatal("a removed folder is still listed")
	}

	// back, broken
	copyTree(t, moved, demo)
	pipeline := filepath.Join(demo, "pipeline.yaml")
	good := mustRead(t, pipeline)
	write(t, pipeline, "format: 1\nid: [\n")
	f.Reload()
	if s := state(t, f, "demo"); s.Ready || s.Version != 0 || s.Hash != "" {
		t.Errorf("added back broken: %+v", s)
	}
	if _, ok := f.Current("demo"); ok {
		t.Error("the removed version came back")
	}

	// fixed, with a new brief: the next number
	write(t, pipeline, good)
	write(t, filepath.Join(demo, "briefs", "build.md"), "Build it a third way.\n")
	f.Reload()
	if s := state(t, f, "demo"); !s.Ready || s.Version != 3 || s.Hash == v2.Hash {
		t.Errorf("added back fixed: %+v", s)
	}

	// removed and added back unchanged: still a new number
	if err := os.Rename(demo, moved+"2"); err != nil {
		t.Fatal(err)
	}
	f.Reload()
	if err := os.Rename(moved+"2", demo); err != nil {
		t.Fatal(err)
	}
	f.Reload()
	if s := state(t, f, "demo"); !s.Ready || s.Version != 4 {
		t.Errorf("added back unchanged: %+v", s)
	}
}

// pinPipeline waits an hour, then opens a gate with the given prompt.
func pinPipeline(prompt string) string {
	return `format: 1
id: pin
version: 1
start: pause
stages:
  pause:
    type: wait
    for: 1h
    next: ask
  ask:
    type: gate
    who: operator
    prompt: "` + prompt + `"
    timeout: 24h
    outcomes:
      approve: { next: done }
      reject: { next: failed }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`
}

// A reload never changes what an earlier Current returned. A run started
// before it reaches its gate with the prompt it started on, while a run
// started after it gets the new one.
func TestFolderReloadKeepsPin(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "pin", "pipeline.yaml")
	write(t, file, pinPipeline("Ship v1?"))
	f, err := OpenFolder(dir, nil, testCaps)
	if err != nil {
		t.Fatal(err)
	}
	clock := engine.NewManualClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	e, err := engine.New(engine.Options{Store: memstore.New(), Harness: fakeharness.New(), Definitions: f, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	oldLoaded, _ := f.Current("pin")
	oldHash, oldSource := oldLoaded.Hash, string(oldLoaded.Source)

	first, err := e.StartRun(ctx, "pin", nil, engine.StartOptions{Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Tick(ctx); err != nil { // the first run is waiting
		t.Fatal(err)
	}

	write(t, file, pinPipeline("Ship v2?"))
	f.Reload()
	newLoaded, _ := f.Current("pin")
	if newLoaded.Hash == oldHash {
		t.Fatal("the reload did not change the version")
	}
	if oldLoaded.Hash != oldHash || string(oldLoaded.Source) != oldSource {
		t.Error("a reload changed a definition already handed out")
	}
	second, err := e.StartRun(ctx, "pin", nil, engine.StartOptions{Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	if err := clock.Advance(2 * time.Hour); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := e.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for run, want := range map[string]string{first: "Ship v1?", second: "Ship v2?"} {
		v, err := e.Status(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		if v.Gate == nil || v.Gate.Prompt == nil || *v.Gate.Prompt != want {
			t.Errorf("run %s: gate = %+v, want prompt %q", run, v.Gate, want)
		}
	}
}

// A new version that fails its checks leaves the last good one in place, and
// the state says why; a later good version replaces it.
func TestFolderReloadKeepsLastGood(t *testing.T) {
	dir := pipelinesCopy(t)
	f, _ := OpenFolder(dir, nil, testCaps)
	good, _ := f.Current("approval")
	file := filepath.Join(dir, "approval", "pipeline.yaml")
	orig := mustRead(t, file)

	write(t, file, strings.Replace(orig, "next: approve", "next: nowhere", 1))
	states := f.Reload()
	cur, ok := f.Current("approval")
	if !ok || cur != good {
		t.Fatal("the last good version is not current")
	}
	s := states[0]
	if s.ID != "approval" || !s.Ready || s.Version != 1 || s.Hash != good.Hash {
		t.Errorf("state = %+v", s)
	}
	if !hasFinding(s.Findings, "a newer version was refused; version 1 stays in place") || !diag.HasErrors(s.Findings) || len(s.Findings) < 2 {
		t.Errorf("findings = %+v", s.Findings)
	}

	// an unparsable file too
	write(t, file, "format: 1\nid: [\n")
	f.Reload()
	if cur, _ := f.Current("approval"); cur != good {
		t.Error("a broken file replaced the last good version")
	}

	// a good one again
	write(t, file, strings.Replace(orig, "Ship it?", "Ship it now?", 1))
	f.Reload()
	cur, _ = f.Current("approval")
	if cur == good || cur.Hash == good.Hash {
		t.Error("a good version did not replace the last good one")
	}
	if s := state(t, f, "approval"); s.Version != 2 || s.Hash != cur.Hash || hasFinding(s.Findings, "refused") {
		t.Errorf("state = %+v", s)
	}
}

// A folder that stays unreadable over several reloads keeps one finding
// that says so, the latest, in front of the others.
func TestFolderReloadUnreadableTwiceKeepsOneFinding(t *testing.T) {
	dir := pipelinesCopy(t)
	f, _ := OpenFolder(dir, nil, testCaps)
	before, _ := f.State("demo")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.Reload()
	}
	s, _ := f.State("demo")
	n := 0
	for _, fd := range s.Findings {
		if strings.Contains(fd.Message, "cannot be read") {
			n++
		}
	}
	if n != 1 || !strings.Contains(s.Findings[0].Message, "cannot be read") || len(s.Findings) != len(before.Findings)+1 {
		t.Errorf("findings = %+v", s.Findings)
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
		if !s.Ready || len(s.Findings) == 0 || !strings.Contains(s.Findings[0].Message, "cannot be read") {
			t.Errorf("%+v", s)
		}
		if _, ok := f.Current(s.ID); !ok {
			t.Errorf("%s lost its last good version", s.ID)
		}
	}
}

// TestFolderHooks: a pipeline whose check, action and fact are hooks loads
// when every one is registered, and is refused while one is missing.
func TestFolderHooks(t *testing.T) {
	cmd := HookConfig{Command: []string{"/bin/true"}}
	cases := []struct {
		name  string
		hooks HooksConfig
		ready bool
	}{
		{"all three", HooksConfig{
			Checks: map[string]HookConfig{"ci.green": cmd}, Actions: map[string]HookConfig{"demo.publish": cmd}, Facts: map[string]HookConfig{"pr.merged": cmd},
		}, true},
		{"no fact", HooksConfig{
			Checks: map[string]HookConfig{"ci.green": cmd}, Actions: map[string]HookConfig{"demo.publish": cmd},
		}, false},
		// A name registered as another kind does not cover it.
		{"the fact as a check", HooksConfig{
			Checks: map[string]HookConfig{"ci.green": cmd, "pr.merged": cmd}, Actions: map[string]HookConfig{"demo.publish": cmd},
		}, false},
	}
	for _, c := range cases {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "hooked", "pipeline.yaml"), hookedPipeline)
		reg, err := NewHookRegistry(&c.hooks, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		f, err := OpenFolder(dir, reg, testCaps)
		if err != nil {
			t.Fatal(err)
		}
		s := state(t, f, "hooked")
		if s.Ready != c.ready {
			t.Errorf("%s: ready %v, findings %v", c.name, s.Ready, s.Findings)
		}
		if !c.ready && !hasFinding(s.Findings, "fact pr.merged is not registered by the host") {
			t.Errorf("%s: findings %v", c.name, s.Findings)
		}
	}
}
