package engine

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
	"github.com/d3vn0mi/sekaisen/store"
)

// pinned is a definition version a run is pinned to, loaded again from the
// bytes the store keeps, with its guards parsed as they are first needed.
type pinned struct {
	def    *format.Definition
	briefs map[string]string

	mu     sync.Mutex
	guards map[string]parsedGuard
}

type parsedGuard struct {
	node guard.Node
	err  error
}

// guard is the parsed guard src, or why it does not parse.
func (p *pinned) guard(src string) (guard.Node, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	g, ok := p.guards[src]
	if !ok {
		g.node, g.err = guard.Parse(src)
		p.guards[src] = g
	}
	return g.node, g.err
}

type pinKey struct{ pipelineID, hash string }

// pins holds the definition versions runs are pinned to, each read from the
// store once. A new engine on the same store builds them again.
type pins struct {
	mu sync.Mutex
	m  map[pinKey]*pinned
}

func newPins() *pins { return &pins{m: map[pinKey]*pinned{}} }

// pinnedPath is where a pinned definition says it was loaded from. Only the
// bytes count: the hash is taken over the file and its briefs, not the path.
var pinnedPath = filepath.Join(string(filepath.Separator), "pinned", "pipeline.yaml")

// of is the definition version run is pinned to, as LoadPinned loads it. A
// version the store lacks, or that fails, is not kept, so a later call reads
// the store again.
func (p *pins) of(ctx context.Context, tx store.Tx, run store.Run) (*pinned, error) {
	key := pinKey{run.PipelineID, run.DefHash}
	p.mu.Lock()
	got := p.m[key]
	p.mu.Unlock()
	if got != nil {
		return got, nil
	}

	name := fmt.Sprintf("definition %s@%s of run %s", run.PipelineID, run.DefHash, run.ID)
	d, ok, err := tx.Definition(ctx, run.PipelineID, run.DefHash)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s is missing from the store", name)
	}
	l, err := LoadPinned(d)
	if err != nil {
		return nil, fmt.Errorf("%s %w", name, err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if got := p.m[key]; got != nil {
		return got, nil
	}
	pin := &pinned{def: l.Def, briefs: l.Briefs, guards: map[string]parsedGuard{}}
	p.m[key] = pin
	return pin, nil
}

// LoadPinned loads a stored definition version the way the engine loads the
// one a run is pinned to: d.Source again with format.LoadBytes over d.Briefs,
// under a fixed path, since only the bytes count. It must load to d.Hash and
// without a problem. The error says what is wrong in words that follow the
// definition's name: "cannot be loaded: …", "does not match its hash: it
// loads as …" or "has problems: …", the problems joined by "; ".
func LoadPinned(d store.Definition) (*format.Loaded, error) {
	l, err := format.LoadBytes(pinnedPath, d.Source, briefsOf(d.Briefs))
	if err != nil {
		return nil, fmt.Errorf("cannot be loaded: %w", err)
	}
	if l.Hash != d.Hash {
		return nil, fmt.Errorf("does not match its hash: it loads as %s", l.Hash)
	}
	if len(l.Problems) > 0 {
		return nil, fmt.Errorf("has problems: %s", strings.Join(l.Problems, "; "))
	}
	return l, nil
}

// briefsOf reads briefs from a stored definition's bytes. A brief is there
// when its path is, even with no bytes.
func briefsOf(briefs map[string][]byte) func(rel string) ([]byte, error) {
	return func(rel string) ([]byte, error) {
		b, ok := briefs[rel]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return b, nil
	}
}
