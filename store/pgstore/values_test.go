package pgstore_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

// A JSON value comes back as the bytes that went in, and sits in a json
// column as them: whitespace, duplicate keys, key order, non-ASCII text, the
// characters encoding/json escapes. A brief need not be UTF-8. A time keeps
// its milliseconds and comes back in UTC. All of it holds in every query
// mode of the pool.
func TestValuesExact(t *testing.T) {
	for _, m := range execModes {
		t.Run(m.name, func(t *testing.T) { testValuesExact(t, poolInMode(t, m.mode)) })
	}
}

func testValuesExact(t *testing.T, pool *pgxpool.Pool) {
	jsonValues := []string{
		" \t\r\n{\"b\":1,\n  \"a\" : 2 ,\"b\":3}\n\n ",
		`{"z":1,"a":{"y":[1, 2 ,3],"x":null},"10":1,"2":2}`,
		"{\"k\":\"<>&   \\u2028 é 日本語 \U0001F600\"}",
		`[1.0,1e+21,-0,0.10,"\/"]`,
		`"just a string"`,
		`null`,
	}
	badBrief := []byte{0xff, 0xfe, 0x00, 'a', 0xc3, 0x28, 0xed, 0xa0, 0x80}
	times := []int64{0, -1, 1, 1_700_000_000_123, 253_402_300_799_999}

	schema := newSchema(t)
	s := openOn(t, pool, schema, harnessA)
	ctx := testCtx(t)

	for i, v := range jsonValues {
		raw := json.RawMessage(v)
		runID, stageID := "r"+string(rune('a'+i)), "s"+string(rune('a'+i))
		at := ms(times[i%len(times)])
		err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			if err := tx.PutDefinition(ctx, store.Definition{PipelineID: "demo", Hash: "h1", Version: 1, Source: []byte("format: 1\r\n"), LoadedAt: at}); err != nil {
				return err
			}
			if _, err := tx.InsertRun(ctx, store.Run{ID: runID, PipelineID: "demo", DefHash: "h1", Inputs: raw, Status: store.RunWorking,
				CreatedAt: at, UpdatedAt: at, EndedAt: at}); err != nil {
				return err
			}
			if _, err := tx.InsertStageRun(ctx, store.StageRun{ID: stageID, RunID: runID, Stage: "st", Attempt: 1, Visit: 1,
				State: store.StateCompleted, Fields: raw, CreatedAt: at, WakeAt: at}, store.InsertOptions{}); err != nil {
				return err
			}
			_, err := tx.AppendTransition(ctx, store.Transition{RunID: runID, StageRunID: stageID, To: "completed", Event: "x", Actor: "a", At: at, Detail: raw})
			return err
		})
		if err != nil {
			t.Fatalf("value %d: write: %v", i, err)
		}
		err = s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			r, _, err := tx.Run(ctx, runID)
			if err != nil {
				return err
			}
			sr, _, err := tx.StageRun(ctx, stageID)
			if err != nil {
				return err
			}
			trs, err := tx.Transitions(ctx, runID, 0)
			if err != nil {
				return err
			}
			if !bytes.Equal(r.Inputs, raw) || !bytes.Equal(sr.Fields, raw) || len(trs) != 1 || !bytes.Equal(trs[0].Detail, raw) {
				t.Errorf("value %d: read back %q, %q, %d transitions; want %q", i, r.Inputs, sr.Fields, len(trs), raw)
			}
			for _, got := range []time.Time{r.CreatedAt, r.UpdatedAt, r.EndedAt, sr.CreatedAt, sr.WakeAt, trs[0].At} {
				if !got.Equal(at) || got.Location() != time.UTC {
					t.Errorf("value %d: time %v (%v), want %v in UTC", i, got, got.Location(), at)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("value %d: read: %v", i, err)
		}
		// In the table it is a json column holding those very bytes.
		var kind, inputs, fields, detail string
		err = pool.QueryRow(ctx, `SELECT pg_typeof(r.inputs)::text, r.inputs::text, s.fields::text, t.detail::text
			FROM `+schema+`.runs r, `+schema+`.stage_runs s, `+schema+`.transitions t
			WHERE r.id = $1 AND s.id = $2 AND t.run_id = $1`, runID, stageID).Scan(&kind, &inputs, &fields, &detail)
		if err != nil {
			t.Fatalf("value %d: raw read: %v", i, err)
		}
		if kind != "json" || inputs != v || fields != v || detail != v {
			t.Errorf("value %d: stored as %s %q, %q, %q; want json %q", i, kind, inputs, fields, detail, v)
		}
	}

	// Briefs, their names and the source are bytes, whatever they hold: a
	// name may carry a NUL, bytes that are not UTF-8, the WTF-8 form of a
	// lone surrogate, or what bytea's text form would read as an escape.
	badName := "briefs/\\x41\x00\xff\xed\xa0\x80.md"
	d := store.Definition{PipelineID: "bytes", Hash: "h2", Version: 1, Source: badBrief,
		Briefs: map[string][]byte{"briefs/bad.md": badBrief, "briefs/empty.md": {}, badName: []byte("named")}, LoadedAt: ms(7)}
	err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error { return tx.PutDefinition(ctx, d) })
	if err != nil {
		t.Fatal(err)
	}
	err = s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		got, ok, err := tx.Definition(ctx, "bytes", "h2")
		if err != nil || !ok {
			t.Fatalf("definition: found %v, err %v", ok, err)
		}
		if !bytes.Equal(got.Source, badBrief) || !bytes.Equal(got.Briefs["briefs/bad.md"], badBrief) ||
			string(got.Briefs[badName]) != "named" || len(got.Briefs) != 3 {
			t.Errorf("definition read back as %+v", got)
		}
		if b, ok := got.Briefs["briefs/empty.md"]; !ok || len(b) != 0 {
			t.Errorf("empty brief read back as %q (present %v)", b, ok)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// settings is what a host might have set on every connection of its pool.
const settings = `SET TimeZone = 'Asia/Tokyo'; SET search_path = nowhere; SET default_transaction_isolation = 'serializable'`

func settingsPool(ctx context.Context, t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg := pgPool(t).Config()
	cfg.MaxConns = 4
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, settings)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Whatever the host changed on its pool's connections, the store finds its
// tables, reads times in UTC, runs READ COMMITTED, and leaves the settings
// as it found them.
func TestSessionSettingsIgnored(t *testing.T) {
	ctx := testCtx(t)
	pool := settingsPool(ctx, t)
	schema := newSchema(t)
	s, err := pgstore.Open(ctx, pool, pgstore.Options{Schema: schema, Harness: harnessA})
	if err != nil {
		t.Fatalf("Open on a pool with changed settings: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// The settings are really in force, so the rest is not vacuous.
	show := func(name string) string {
		t.Helper()
		var v string
		if err := pool.QueryRow(ctx, "SHOW "+name).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if show("TimeZone") != "Asia/Tokyo" || show("search_path") != "nowhere" || show("default_transaction_isolation") != "serializable" {
		t.Fatalf("pool settings not applied: %s, %s, %s", show("TimeZone"), show("search_path"), show("default_transaction_isolation"))
	}

	seedStageRuns(t, s, "s1")
	at := ms(1_700_000_000_123)
	err = s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		r, _, err := tx.Run(ctx, "r1")
		if err != nil {
			return err
		}
		r.UpdatedAt, r.EndedAt = at, at
		_, err = tx.UpdateRun(ctx, &r)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	err = s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		r, _, err := tx.Run(ctx, "r1")
		if err != nil {
			return err
		}
		for _, got := range []time.Time{r.CreatedAt, r.UpdatedAt, r.EndedAt} {
			if got.Location() != time.UTC {
				t.Errorf("time %v is in %v, want UTC", got, got.Location())
			}
		}
		if !r.UpdatedAt.Equal(at) {
			t.Errorf("UpdatedAt = %v, want %v", r.UpdatedAt, at)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// READ COMMITTED: a second statement sees what another transaction
	// committed after the first. Under the session's serializable default it
	// would still read version 1.
	read, changed := make(chan struct{}), make(chan struct{})
	other := make(chan error, 1)
	go func() {
		<-read
		other <- s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			sr, _, err := tx.StageRun(ctx, "s1")
			if err != nil {
				return err
			}
			sr.ProgressNote = "changed"
			_, err = tx.UpdateStageRun(ctx, &sr)
			return err
		})
		close(changed)
	}()
	err = s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		first, _, err := tx.StageRun(ctx, "s1")
		if err != nil {
			return err
		}
		close(read)
		<-changed
		second, _, err := tx.StageRun(ctx, "s1")
		if err != nil {
			return err
		}
		if first.Version != 1 || second.Version != 2 {
			t.Errorf("versions %d then %d, want 1 then 2 under READ COMMITTED", first.Version, second.Version)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-other; err != nil {
		t.Fatal(err)
	}

	if show("TimeZone") != "Asia/Tokyo" || show("search_path") != "nowhere" || show("default_transaction_isolation") != "serializable" {
		t.Errorf("the store changed the pool's settings: %s, %s, %s", show("TimeZone"), show("search_path"), show("default_transaction_isolation"))
	}
}

// A ProgressSeq of 0 is absent, so its column is NULL, as every other absent
// value is; a set one is stored and read back.
func TestProgressSeqAbsentIsNull(t *testing.T) {
	schema := newSchema(t)
	s := open(t, schema, harnessA)
	ctx := testCtx(t)
	seedStageRuns(t, s, "s1", "s2")
	err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		sr, _, err := tx.StageRun(ctx, "s2")
		if err != nil {
			return err
		}
		sr.ProgressSeq = 3
		_, err = tx.UpdateStageRun(ctx, &sr)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int{"s1": 0, "s2": 3} {
		var null bool
		if err := pgPool(t).QueryRow(ctx, `SELECT progress_seq IS NULL FROM `+pgx.Identifier{schema, "stage_runs"}.Sanitize()+` WHERE id = $1`, id).Scan(&null); err != nil {
			t.Fatal(err)
		}
		if null != (want == 0) {
			t.Errorf("%s: progress_seq IS NULL = %v, want %v", id, null, want == 0)
		}
		err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			sr, _, err := tx.StageRun(ctx, id)
			if err == nil && sr.ProgressSeq != want {
				t.Errorf("%s: ProgressSeq = %d, want %d", id, sr.ProgressSeq, want)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
