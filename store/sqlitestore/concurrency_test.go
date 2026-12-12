package sqlitestore

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

func TestConcurrencyCASRace(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cas.db")

	s1, err := Open(ctx, path, Options{Harness: "h", BusyTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Open s1: %v", err)
	}
	defer func() { _ = s1.Close() }()

	s2, err := Open(ctx, path, Options{Harness: "h", BusyTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Open s2: %v", err)
	}
	defer func() { _ = s2.Close() }()

	now := time.UnixMilli(1000).UTC()
	var base store.Run
	if err := s1.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		base, err = tx.InsertRun(ctx, store.Run{
			ID: "r1", PipelineID: "p", DefHash: "h",
			Status: store.RunWorking, CreatedAt: now, UpdatedAt: now,
		})
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var won atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, st := range []*Store{s1, s2} {
		wg.Add(1)
		go func(st *Store) {
			defer wg.Done()
			<-start
			r := base
			r.Status = store.RunCompleted
			r.UpdatedAt = now.Add(time.Second)
			r.EndedAt = now.Add(time.Second)
			err := st.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
				ok, err := tx.UpdateRun(ctx, &r)
				if err == nil && ok {
					won.Add(1)
				}
				return err
			})
			if err != nil {
				t.Errorf("UpdateRun tx: %v", err)
			}
		}(st)
	}
	close(start)
	wg.Wait()

	if won.Load() != 1 {
		t.Fatalf("CAS winners = %d, want exactly 1", won.Load())
	}
}

func TestConcurrencyContextCancelDuringBusyWait(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cancel.db")

	s1, err := Open(ctx, path, Options{Harness: "h", BusyTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Open s1: %v", err)
	}
	defer func() { _ = s1.Close() }()

	s2, err := Open(ctx, path, Options{Harness: "h", BusyTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Open s2: %v", err)
	}
	defer func() { _ = s2.Close() }()

	err = s1.InTx(ctx, func(_ context.Context, _ store.Tx) error {
		cctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		wErr := s2.InTx(cctx, func(context.Context, store.Tx) error {
			t.Fatal("s2 must not acquire lock")
			return nil
		})
		if !errors.Is(wErr, context.DeadlineExceeded) && !errors.Is(wErr, store.ErrConflict) {
			t.Fatalf("got %v, want DeadlineExceeded or ErrConflict", wErr)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("s1 tx: %v", err)
	}
}
