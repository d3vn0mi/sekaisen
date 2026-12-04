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

// A run finishes on the definition version it was pinned to, however the
// source moves on and on whichever engine, and a stored version that no
// longer loads to its hash is an error, never a run on other bytes.
func TestPinnedDefinition(t *testing.T) {
	fs := &faultStore{Store: memstore.New()}
	v1 := loadYAML(t, flowYAML, flowBriefs)
	v2src := strings.Replace(strings.Replace(flowYAML, "version: 1", "version: 2", 1), "next: check\n      blocked", "next: done\n      blocked", 1)
	v2 := loadYAML(t, v2src, map[string][]byte{"briefs/draft.md": []byte("Draft again.\n"), "briefs/check.md": []byte("Check.\n")})
	src := sourceOf{"flow": v1}
	e := startEngine(t, fs, src)
	in := map[string]any{"topic": "t"}
	a := mustStart(t, e, "flow", in, StartOptions{})
	kept := mustStart(t, e, "flow", in, StartOptions{})
	src["flow"] = v2
	b := mustStart(t, e, "flow", in, StartOptions{})

	if ha, hb := mustStatus(t, e, a).Run.DefHash, mustStatus(t, e, b).Run.DefHash; ha != v1.Hash || hb != v2.Hash {
		t.Fatalf("hashes %s %s", ha, hb)
	}
	mustComplete(t, e, a, "drafted", `{"pr_url":"u"}`, "check")
	mustComplete(t, e, b, "drafted", `{"pr_url":"u"}`, "done")

	// A new engine on the same store reads the version from the store.
	fresh := startEngine(t, fs, src)
	mustComplete(t, fresh, kept, "drafted", `{"pr_url":"u"}`, "check")
	if p, err := pinnedOf(fresh, mustStatus(t, fresh, kept).Run); err != nil || p.def.Version != 1 ||
		p.briefs["briefs/draft.md"] != "Draft {{inputs.topic}}.\n" {
		t.Fatalf("pinned %+v %v", p, err)
	}

	// The stored source changed: a new engine refuses to run on it.
	fs.set(func(f *faultStore) {
		f.tamper = func(d *store.Definition) {
			d.Source = []byte(strings.Replace(string(d.Source), "to: failed", "to: done", 1))
		}
	})
	_, _, before := snapshot(t, fs, kept)
	_, err := completeLive(startEngine(t, fs, src), kept, "fail", `{"findings":"f"}`)
	if err == nil || !strings.HasPrefix(err.Error(), "definition flow@"+v1.Hash+" of run "+kept+" does not match its hash: it loads as ") {
		t.Fatalf("on a tampered source: %v", err)
	}
	if _, _, after := snapshot(t, fs, kept); len(after) != len(before) {
		t.Fatal("a run moved on a tampered definition")
	}
	fs.set(func(f *faultStore) { f.tamper = nil })

	// A loaded definition whose bytes do not give its hash starts nothing.
	tampered := *v1
	tampered.Source = []byte(v2src)
	noBytes := *v1
	noBytes.BriefBytes = nil
	for name, l := range map[string]*format.Loaded{"tampered": &tampered, "nobytes": &noBytes} {
		st := memstore.New()
		id, err := startEngine(t, st, sourceOf{name: l}).StartRun(context.Background(), name, in, StartOptions{})
		if err == nil || id != "" || !strings.Contains(err.Error(), "does not match its hash") {
			t.Fatalf("%s: StartRun = %q, %v", name, id, err)
		}
		assertNoRuns(t, st)
		err = st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
			if _, ok, err := tx.Definition(ctx, name, v1.Hash); err != nil || ok {
				t.Errorf("%s: a definition was kept: %v %v", name, ok, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// LoadPinned is the engine's own load of a stored version, for a reader that
// draws it: the error is the words that follow the definition's name.
func TestLoadPinned(t *testing.T) {
	l := loadDemo(t, []byte("Draft.\n"))
	got, err := LoadPinned(store.Definition{PipelineID: "demo", Hash: l.Hash, Source: l.Source, Briefs: l.BriefBytes})
	if err != nil {
		t.Fatal(err)
	}
	if got.Hash != l.Hash || got.Def.ID != "demo" || got.Briefs["briefs/draft.md"] != "Draft.\n" || got.File != pinnedPath {
		t.Fatalf("loaded %+v", got)
	}
	broken := []byte("format: [1\n")
	sum := sha256.Sum256(broken)
	for _, tc := range []struct {
		name string
		d    store.Definition
		want string
	}{
		{"another hash", store.Definition{Hash: "0123", Source: l.Source, Briefs: l.BriefBytes}, "does not match its hash: it loads as " + l.Hash},
		{"problems", store.Definition{Hash: hex.EncodeToString(sum[:]), Source: broken}, "has problems: yaml: "},
	} {
		if _, err := LoadPinned(tc.d); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q…", tc.name, err, tc.want)
		}
	}
}
