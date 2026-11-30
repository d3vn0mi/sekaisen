package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"strings"
	"sync"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/guard"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

const pinnedYAML = `format: 1
id: demo
version: 3
start: draft
stages:
  draft:
    type: agent
    agent: drafter
    brief: briefs/draft.md
    outcomes:
      drafted:
        next:
          - { if: "count(draft.drafted) < 2", to: draft }
          - { to: done }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`

// loadDemo loads pinnedYAML with its brief, as a host would.
func loadDemo(t *testing.T, brief []byte) *format.Loaded {
	t.Helper()
	l, err := format.LoadBytes("/demo/pipeline.yaml", []byte(pinnedYAML), func(rel string) ([]byte, error) {
		if rel != "briefs/draft.md" {
			return nil, fs.ErrNotExist
		}
		return brief, nil
	})
	if err != nil || len(l.Problems) > 0 {
		t.Fatalf("load: %v %q", err, l.Problems)
	}
	return l
}

func putDefinition(t *testing.T, st store.Store, d store.Definition) {
	t.Helper()
	err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		return tx.PutDefinition(ctx, d)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// pinnedOf is the definition run is pinned to, read in one transaction.
func pinnedOf(e *Engine, run store.Run) (*pinned, error) {
	var p *pinned
	err := e.commit(context.Background(), func(c *txc) error {
		var err error
		p, err = c.pinned(run)
		return err
	})
	return p, err
}

func TestPinnedLoad(t *testing.T) {
	st := memstore.New()
	e := testEngine(t, st)
	l := loadDemo(t, []byte("Draft {{inputs.topic}}.\n"))
	run := store.Run{ID: "r_1", PipelineID: "demo", DefHash: l.Hash}

	// A version the store lacks is an error, and is looked up again later.
	if _, err := pinnedOf(e, run); err == nil ||
		err.Error() != "definition demo@"+l.Hash+" of run r_1 is missing from the store" {
		t.Fatalf("a missing definition: %v", err)
	}
	putDefinition(t, st, store.Definition{
		PipelineID: "demo", Hash: l.Hash, Version: 3, Source: l.Source, Briefs: l.BriefBytes, LoadedAt: t0,
	})
	p, err := pinnedOf(e, run)
	if err != nil {
		t.Fatal(err)
	}
	if p.def.ID != "demo" || p.def.Version != 3 || p.briefs["briefs/draft.md"] != "Draft {{inputs.topic}}.\n" {
		t.Fatalf("pinned %+v %q", p.def, p.briefs)
	}
	if again, err := pinnedOf(e, run); err != nil || again != p {
		t.Fatalf("the pinned version was not kept: %v", err)
	}

	// Guards parse once each, errors included, from goroutines at once.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			n, err := p.guard("count(draft.drafted) < 2")
			if err != nil || n.Kind != guard.KindCmp {
				t.Errorf("guard: %+v %v", n, err)
			}
			if _, err := p.guard("count("); err == nil {
				t.Error("a broken guard parsed")
			}
		})
	}
	wg.Wait()
	if len(p.guards) != 2 {
		t.Fatalf("guards cached: %d", len(p.guards))
	}
}

func TestPinnedRefusesAChangedDefinition(t *testing.T) {
	l := loadDemo(t, []byte("Draft.\n"))
	broken := []byte("format: [1\n")
	sum := sha256.Sum256(broken)
	brokenHash := hex.EncodeToString(sum[:])
	for _, tc := range []struct {
		name string
		d    store.Definition
		want string
	}{
		{
			"a tampered source",
			store.Definition{PipelineID: "demo", Hash: l.Hash, Source: []byte(strings.Replace(pinnedYAML, "version: 3", "version: 4", 1)), Briefs: l.BriefBytes},
			"definition demo@" + l.Hash + " of run r_1 does not match its hash: it loads as ",
		},
		{
			"a tampered brief",
			store.Definition{PipelineID: "demo", Hash: l.Hash, Source: l.Source, Briefs: map[string][]byte{"briefs/draft.md": []byte("Other.\n")}},
			"definition demo@" + l.Hash + " of run r_1 does not match its hash: it loads as ",
		},
		{
			"a missing brief",
			store.Definition{PipelineID: "demo", Hash: l.Hash, Source: l.Source},
			"definition demo@" + l.Hash + " of run r_1 does not match its hash: it loads as ",
		},
		{
			"a source with problems",
			store.Definition{PipelineID: "demo", Hash: brokenHash, Source: broken},
			"definition demo@" + brokenHash + " of run r_1 has problems: yaml: ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := memstore.New()
			putDefinition(t, st, tc.d)
			e := testEngine(t, st)
			run := store.Run{ID: "r_1", PipelineID: "demo", DefHash: tc.d.Hash}
			_, err := pinnedOf(e, run)
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("pinned = %v, want %q…", err, tc.want)
			}
			if len(e.pins.m) != 0 {
				t.Fatal("a definition that failed was kept")
			}
		})
	}
}

// A brief that is not UTF-8 is hashed as read; the store keeps those bytes,
// so the stored copy loads again under the same hash, and the brief the run
// renders is the decoded text.
func TestPinnedBriefNotUTF8(t *testing.T) {
	l := loadDemo(t, []byte{'D', 0xff, '\n'})
	if l.Briefs["briefs/draft.md"] != "D\ufffd\n" {
		t.Fatalf("brief %q", l.Briefs["briefs/draft.md"])
	}
	st := memstore.New()
	putDefinition(t, st, store.Definition{PipelineID: "demo", Hash: l.Hash, Source: l.Source, Briefs: l.BriefBytes})
	p, err := pinnedOf(testEngine(t, st), store.Run{ID: "r_1", PipelineID: "demo", DefHash: l.Hash})
	if err != nil {
		t.Fatalf("pinned = %v", err)
	}
	if p.briefs["briefs/draft.md"] != "D\ufffd\n" {
		t.Fatalf("pinned brief %q", p.briefs["briefs/draft.md"])
	}
}
