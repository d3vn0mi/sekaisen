package serve

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/checks"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
)

// PipelineState is one pipeline of the folder as the last load left it.
type PipelineState struct {
	ID string
	// Version counts the versions of this pipeline the folder has made
	// current since it started, from 1. It is 0 while no version has passed
	// its checks.
	Version int
	// Hash is the hash of the version new runs start on; empty when there is
	// none.
	Hash string
	// Ready is whether new runs can start: a version passed its checks. It
	// stays true when a newer version was refused and the last good one
	// stands; Findings then say why.
	Ready    bool
	Findings []diag.Finding
}

// entry is what the folder holds of one pipeline.
type entry struct {
	good    *format.Loaded // the version new runs start on, nil when none
	version int
	state   PipelineState
}

// Folder is the engine's definition source: every <dir>/<id>/pipeline.yaml
// that passes its checks. Safe for concurrent use.
type Folder struct {
	dir  string
	reg  *host.Registry
	caps adapter.Capabilities

	reloadMu sync.Mutex // one reload at a time
	// removed holds the last version of each pipeline whose sub-folder is
	// gone, so one added back counts on from it. Under reloadMu.
	removed map[string]int
	mu      sync.RWMutex
	entries map[string]*entry
}

// OpenFolder loads the folder dir: each sub-folder <id> holds a
// pipeline.yaml and its briefs. Each is loaded with format.Load and checked
// with checks.Run against reg and caps; one with an error is kept out and
// reported in States, and the others load. A nil reg is an empty registry.
func OpenFolder(dir string, reg *host.Registry, caps adapter.Capabilities) (*Folder, error) {
	if reg == nil {
		reg = host.NewRegistry()
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("serve: pipelines folder: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("serve: pipelines folder %s is not a folder", dir)
	}
	if _, err := os.ReadDir(dir); err != nil {
		return nil, fmt.Errorf("serve: pipelines folder: %w", err)
	}
	f := &Folder{dir: dir, reg: reg, caps: caps, removed: map[string]int{}, entries: map[string]*entry{}}
	f.Reload()
	return f, nil
}

// Current returns the version a new run of the pipeline starts on. The
// returned definition is never changed afterwards: a reload replaces it.
func (f *Folder) Current(pipelineID string) (*format.Loaded, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	e, ok := f.entries[pipelineID]
	if !ok || e.good == nil {
		return nil, false
	}
	return e.good, true
}

// States lists the pipelines of the folder by id.
func (f *Folder) States() []PipelineState {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make([]PipelineState, 0, len(f.entries))
	for _, id := range sortedKeys(f.entries) {
		out = append(out, f.entries[id].state)
	}
	return out
}

// State is one pipeline's state, if the folder has it.
func (f *Folder) State(pipelineID string) (PipelineState, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	e, ok := f.entries[pipelineID]
	if !ok {
		return PipelineState{}, false
	}
	return e.state, true
}

func sortedKeys(m map[string]*entry) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Reload reads the folder again and returns the states. A pipeline gets a
// new version only when the new files pass their checks; one that fails
// leaves the last good version in place, with the findings in its state. A
// sub-folder that is gone drops its pipeline from later starts: runs already
// started keep their version. Hidden sub-folders and plain files are
// ignored. When the folder cannot be read, every pipeline stays as it was,
// with a finding that says so.
func (f *Folder) Reload() []PipelineState {
	f.reloadMu.Lock()
	defer f.reloadMu.Unlock()

	names, err := f.names()
	if err != nil {
		f.mu.Lock()
		for _, e := range f.entries {
			rest := e.state.Findings
			if len(rest) > 0 && strings.HasPrefix(rest[0].Message, unreadableFolder) {
				rest = rest[1:] // an earlier reload's; this one replaces it
			}
			e.state.Findings = append([]diag.Finding{folderError(unreadableFolder + err.Error())}, rest...)
		}
		f.mu.Unlock()
		return f.States()
	}

	f.mu.RLock()
	prev := make(map[string]*entry, len(f.entries))
	for id, e := range f.entries {
		prev[id] = e
	}
	f.mu.RUnlock()

	next := make(map[string]*entry, len(names))
	for _, name := range names {
		l, findings := f.loadOne(name)
		old := prev[name]
		e := &entry{}
		if old != nil {
			*e = *old
		} else {
			// added back: count on, but never from the removed version
			e.version = f.removed[name]
		}
		if l != nil && !diag.HasErrors(findings) {
			if old == nil || old.good == nil || old.good.Hash != l.Hash {
				e.version++
			}
			e.good = l
			e.state = PipelineState{ID: name, Version: e.version, Hash: l.Hash, Ready: true, Findings: findings}
		} else {
			e.state = PipelineState{ID: name, Ready: e.good != nil, Findings: findings}
			if e.good != nil {
				e.state.Version, e.state.Hash = e.version, e.good.Hash
				kept := folderError(fmt.Sprintf("a newer version was refused; version %d stays in place", e.version))
				e.state.Findings = append([]diag.Finding{kept}, findings...)
			}
		}
		next[name] = e
	}
	for id, e := range prev {
		if _, kept := next[id]; !kept {
			f.removed[id] = e.version
		}
	}
	for id := range next {
		delete(f.removed, id)
	}
	f.mu.Lock()
	f.entries = next
	f.mu.Unlock()
	return f.States()
}

// names lists the sub-folders to load, sorted: every directory, or link,
// not hidden.
func (f *Folder) names() ([]string, error) {
	items, err := os.ReadDir(f.dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, it := range items {
		if strings.HasPrefix(it.Name(), ".") {
			continue
		}
		if it.IsDir() || it.Type()&os.ModeSymlink != 0 {
			names = append(names, it.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}

// unreadableFolder starts the finding a reload leaves when the pipelines
// folder cannot be read.
const unreadableFolder = "the pipelines folder cannot be read: "

func folderError(msg string) diag.Finding {
	return diag.Finding{Check: "folder", Severity: diag.Error, Message: msg}
}

// loadOne loads and checks <dir>/<name>/pipeline.yaml. The definition is
// nil when it did not load at all.
func (f *Folder) loadOne(name string) (*format.Loaded, []diag.Finding) {
	root, err := filepath.EvalSymlinks(f.dir)
	if err != nil {
		return nil, []diag.Finding{folderError("the pipelines folder cannot be read")}
	}
	sub, err := filepath.EvalSymlinks(filepath.Join(f.dir, name))
	if err != nil {
		return nil, []diag.Finding{folderError("the folder cannot be read")}
	}
	if sub == root || !within(root, sub) {
		return nil, []diag.Finding{folderError("the folder is a link that leads outside the pipelines folder")}
	}
	if info, err := os.Stat(sub); err != nil || !info.IsDir() {
		return nil, []diag.Finding{folderError("not a folder")}
	}
	file := filepath.Join(sub, "pipeline.yaml")
	target, err := filepath.EvalSymlinks(file)
	if err != nil {
		return nil, []diag.Finding{folderError("no pipeline.yaml")}
	}
	if !within(sub, target) {
		return nil, []diag.Finding{folderError("pipeline.yaml is a link that leads outside its folder")}
	}
	l, err := format.Load(file)
	if err != nil {
		return nil, []diag.Finding{folderError("pipeline.yaml cannot be read")}
	}
	findings, err := checks.Run(context.Background(), l, checks.Options{Registry: f.reg, Capabilities: &f.caps})
	if err != nil {
		return nil, []diag.Finding{{Check: "checks", Severity: diag.Error, Message: err.Error()}}
	}
	if len(l.Problems) == 0 && l.Def.ID != name {
		findings = append(findings, folderError(fmt.Sprintf("the pipeline's id %q must equal its folder name %q", l.Def.ID, name)))
	}
	return l, findings
}

// within reports whether path is dir or lies below it; both are resolved.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
