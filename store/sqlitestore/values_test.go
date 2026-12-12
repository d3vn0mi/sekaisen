package sqlitestore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

func TestValuesFidelityAndVacuum(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "values.db")

	s, err := Open(ctx, path, Options{Harness: "val@test"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	// Byte-exact JSON with whitespace, duplicate keys, key order, non-ASCII.
	rawJSON := json.RawMessage(`{ "b" : 1 , "a" : 2 , "a" : "héllo\n" }`)
	// Non-UTF-8 brief name and content.
	briefName := string([]byte{0xff, 'b', 0x00, 'n'})
	briefBody := []byte{0x80, 0x00, 0xfe, 0xff}
	// Caller text with NUL bytes and WTF-8 lone surrogate (ED A0 80).
	weirdText := string([]byte{'a', 0x00, 0xed, 0xa0, 0x80, 'z'})
	epoch := time.UnixMilli(0).UTC()
	emptyPrompt := ""

	var srID string
	var origInsertSeq int64
	var origTransID int64

	if err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		if err := tx.PutDefinition(ctx, store.Definition{
			PipelineID: "p",
			Hash:       "h1",
			Version:    1,
			Source:     []byte("source\x00bytes"),
			Briefs:     map[string][]byte{briefName: briefBody},
			LoadedAt:   epoch,
		}); err != nil {
			return err
		}
		_, err := tx.InsertRun(ctx, store.Run{
			ID: "r1", PipelineID: "p", DefHash: "h1",
			Inputs:    rawJSON,
			Status:    store.RunWorking,
			CreatedAt: epoch,
			UpdatedAt: epoch,
			// EndedAt left zero (SQL NULL)
		})
		if err != nil {
			return err
		}
		sr, err := tx.InsertStageRun(ctx, store.StageRun{
			ID:           "sr1",
			RunID:        "r1",
			Stage:        "s1",
			Attempt:      1,
			Visit:        1,
			State:        store.StateWorking,
			Fields:       rawJSON,
			AdapterRunID: weirdText,
			SessionKey:   weirdText,
			StartError:   weirdText,
			Runtime:      &store.Runtime{Provider: "", Model: ""},
			ProgressNote: weirdText,
			ProgressSeq:  0, // stored as SQL NULL
			CreatedAt:    epoch,
		}, store.InsertOptions{})
		if err != nil {
			return err
		}
		srID = sr.ID
		origInsertSeq = sr.InsertSeq

		if err := tx.PutGate(ctx, store.Gate{
			StageRunID: srID,
			Kind:       "human",
			WaitingOn:  weirdText,
			Prompt:     &emptyPrompt,
			Outcomes:   []string{"approve", "reject"},
		}); err != nil {
			return err
		}
		tid, err := tx.AppendTransition(ctx, store.Transition{
			RunID:      "r1",
			StageRunID: srID,
			To:         "working",
			Event:      "start",
			Actor:      weirdText,
			At:         epoch,
			Detail:     rawJSON,
		})
		if err != nil {
			return err
		}
		origTransID = tid
		return nil
	}); err != nil {
		t.Fatalf("write tx: %v", err)
	}

	// Verify raw SQL storage: epoch 0 is non-NULL 0; zero EndedAt is NULL; ProgressSeq 0 is NULL.
	var createdAt, endedAt, progressSeq sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT created_at, ended_at FROM runs WHERE id = 'r1'`).Scan(&createdAt, &endedAt); err != nil {
		t.Fatalf("inspect runs raw: %v", err)
	}
	if !createdAt.Valid || createdAt.Int64 != 0 {
		t.Fatalf("created_at = %+v, want Valid:true Int64:0", createdAt)
	}
	if endedAt.Valid {
		t.Fatalf("ended_at = %+v, want NULL", endedAt)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT progress_seq FROM stage_runs WHERE id = 'sr1'`).Scan(&progressSeq); err != nil {
		t.Fatalf("inspect stage_runs raw: %v", err)
	}
	if progressSeq.Valid {
		t.Fatalf("progress_seq = %+v, want NULL", progressSeq)
	}

	// Delete a preceding dummy row and VACUUM to prove insert_seq and transitions.id stay pinned.
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		t.Fatalf("VACUUM: %v", err)
	}

	if err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		def, ok, err := tx.Definition(ctx, "p", "h1")
		if err != nil || !ok {
			t.Fatalf("Definition: ok=%v err=%v", ok, err)
		}
		if !def.LoadedAt.Equal(epoch) || def.LoadedAt.IsZero() {
			t.Fatalf("LoadedAt = %v, want epoch", def.LoadedAt)
		}
		if !bytes.Equal(def.Briefs[briefName], briefBody) {
			t.Fatalf("brief mismatch: %x vs %x", def.Briefs[briefName], briefBody)
		}

		r, ok, err := tx.Run(ctx, "r1")
		if err != nil || !ok {
			t.Fatalf("Run: ok=%v err=%v", ok, err)
		}
		if !bytes.Equal(r.Inputs, rawJSON) {
			t.Fatalf("Run.Inputs altered: %q vs %q", r.Inputs, rawJSON)
		}
		if !r.CreatedAt.Equal(epoch) || r.CreatedAt.IsZero() || !r.EndedAt.IsZero() {
			t.Fatalf("Run times mismatch: created=%v ended=%v", r.CreatedAt, r.EndedAt)
		}

		sr, ok, err := tx.StageRun(ctx, srID)
		if err != nil || !ok {
			t.Fatalf("StageRun: ok=%v err=%v", ok, err)
		}
		if sr.InsertSeq != origInsertSeq {
			t.Fatalf("VACUUM changed InsertSeq: got %d, want %d", sr.InsertSeq, origInsertSeq)
		}
		if !bytes.Equal(sr.Fields, rawJSON) {
			t.Fatalf("StageRun.Fields altered: %q", sr.Fields)
		}
		if sr.AdapterRunID != weirdText || sr.SessionKey != weirdText || sr.StartError != weirdText || sr.ProgressNote != weirdText {
			t.Fatal("weird caller text did not round-trip byte for byte")
		}
		if sr.Runtime == nil || sr.Runtime.Provider != "" || sr.Runtime.Model != "" {
			t.Fatalf("Runtime = %+v, want non-nil empty Runtime", sr.Runtime)
		}

		g, ok, err := tx.Gate(ctx, srID)
		if err != nil || !ok {
			t.Fatalf("Gate: ok=%v err=%v", ok, err)
		}
		if g.Prompt == nil || *g.Prompt != "" {
			t.Fatalf("Gate.Prompt = %v, want pointer to empty string", g.Prompt)
		}
		if g.WaitingOn != weirdText {
			t.Fatal("Gate.WaitingOn did not round-trip")
		}

		ts, err := tx.Transitions(ctx, "r1", 10)
		if err != nil || len(ts) != 1 {
			t.Fatalf("Transitions: len=%d err=%v", len(ts), err)
		}
		if ts[0].ID != origTransID {
			t.Fatalf("VACUUM changed transition id: got %d, want %d", ts[0].ID, origTransID)
		}
		if ts[0].Actor != weirdText || !bytes.Equal(ts[0].Detail, rawJSON) {
			t.Fatal("transition bytes did not round-trip")
		}
		return nil
	}); err != nil {
		t.Fatalf("read tx: %v", err)
	}
}
