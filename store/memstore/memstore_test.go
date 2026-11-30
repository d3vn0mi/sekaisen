package memstore_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
	"github.com/d3vn0mi/sekaisen/store/storetest"
)

func TestContract(t *testing.T) {
	storetest.Run(t, func(*testing.T) store.Store { return memstore.New() })
}

func ms(n int64) time.Time { return time.UnixMilli(n).UTC() }

func mustTx(t *testing.T, s store.Store, fn func(ctx context.Context, tx store.Tx) error) {
	t.Helper()
	if err := s.InTx(t.Context(), fn); err != nil {
		t.Fatalf("InTx: %v", err)
	}
}

func TestDoneContext(t *testing.T) {
	s := memstore.New()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ran := false
	err := s.InTx(ctx, func(context.Context, store.Tx) error {
		ran = true
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("InTx with a canceled ctx: got %v, want context.Canceled", err)
	}
	if ran {
		t.Fatal("InTx ran the body with a done ctx")
	}

	// A ctx that ends while the transaction waits for the store is refused
	// too, and the store stays usable.
	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = s.InTx(t.Context(), func(context.Context, store.Tx) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	waiting, stop := context.WithCancel(t.Context())
	got := make(chan error)
	go func() {
		got <- s.InTx(waiting, func(context.Context, store.Tx) error {
			ran = true
			return nil
		})
	}()
	stop()
	close(release)
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Fatalf("InTx whose ctx ended while waiting: got %v, want context.Canceled", err)
	}
	if ran {
		t.Fatal("InTx ran the body of a ctx that ended while waiting")
	}
	mustTx(t, s, func(context.Context, store.Tx) error { return nil })
}

// TestRollbackRestoresCounters checks that a rolled-back body leaves no gap
// in the transition IDs or the insert sequence: a simulation's log records
// the IDs, so a lost race must not move them.
func TestRollbackRestoresCounters(t *testing.T) {
	s := memstore.New()
	var firstID, firstSeq int64
	mustTx(t, s, func(ctx context.Context, tx store.Tx) error {
		if _, err := tx.InsertRun(ctx, store.Run{ID: "r1", Status: store.RunWorking, CreatedAt: ms(1)}); err != nil {
			return err
		}
		sr, err := tx.InsertStageRun(ctx, store.StageRun{ID: "s1", RunID: "r1", Stage: "a", Attempt: 1, Visit: 1}, store.InsertOptions{})
		if err != nil {
			return err
		}
		firstSeq = sr.InsertSeq
		firstID, err = tx.AppendTransition(ctx, store.Transition{RunID: "r1", Event: "run_started", At: ms(1)})
		return err
	})
	errLost := errors.New("lost")
	err := s.InTx(t.Context(), func(ctx context.Context, tx store.Tx) error {
		for i := range 3 {
			if _, err := tx.AppendTransition(ctx, store.Transition{RunID: "r1", Event: "x", At: ms(2)}); err != nil {
				return err
			}
			if _, err := tx.InsertStageRun(ctx, store.StageRun{
				ID: fmt.Sprintf("x%d", i), RunID: "r1", Stage: "b", Attempt: i + 1, Visit: 1,
			}, store.InsertOptions{}); err != nil {
				return err
			}
		}
		return errLost
	})
	if !errors.Is(err, errLost) {
		t.Fatalf("InTx: got %v, want the body's error", err)
	}
	mustTx(t, s, func(ctx context.Context, tx store.Tx) error {
		id, err := tx.AppendTransition(ctx, store.Transition{RunID: "r1", Event: "stage_started", At: ms(3)})
		if err != nil {
			return err
		}
		if id != firstID+1 {
			t.Errorf("transition id after a rollback: %d, want %d", id, firstID+1)
		}
		sr, err := tx.InsertStageRun(ctx, store.StageRun{ID: "s2", RunID: "r1", Stage: "b", Attempt: 1, Visit: 1}, store.InsertOptions{})
		if err != nil {
			return err
		}
		if sr.InsertSeq != firstSeq+1 {
			t.Errorf("InsertSeq after a rollback: %d, want %d", sr.InsertSeq, firstSeq+1)
		}
		return nil
	})
}

// TestRollbackAfterGoexit checks that a body ended by runtime.Goexit, as
// t.Fatal does, rolls back and releases the store.
func TestRollbackAfterGoexit(t *testing.T) {
	s := memstore.New()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.InTx(t.Context(), func(ctx context.Context, tx store.Tx) error {
			if _, err := tx.InsertRun(ctx, store.Run{ID: "r1"}); err != nil {
				return err
			}
			runtime.Goexit()
			return nil
		})
	}()
	<-done
	mustTx(t, s, func(ctx context.Context, tx store.Tx) error {
		if _, ok, err := tx.Run(ctx, "r1"); err != nil || ok {
			t.Errorf("run of a body ended by Goexit: found %v, error %v; want none", ok, err)
		}
		return nil
	})
}

// TestConcurrentWriters runs transactions from 8 goroutines that each insert
// their own rows and read everyone's, while a ninth keeps calling a
// transaction that has ended.
func TestConcurrentWriters(t *testing.T) {
	s := memstore.New()
	mustTx(t, s, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.InsertRun(ctx, store.Run{ID: "r1", Status: store.RunWorking, CreatedAt: ms(1)})
		return err
	})
	var leaked store.Tx
	mustTx(t, s, func(_ context.Context, tx store.Tx) error {
		leaked = tx
		return nil
	})

	const workers, each = 8, 50
	var wg sync.WaitGroup
	stop := make(chan struct{})
	leakErrs := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				close(leakErrs)
				return
			default:
			}
			if _, err := leaked.AppendTransition(t.Context(), store.Transition{RunID: "r1", Event: "late"}); !errors.Is(err, store.ErrTxDone) {
				leakErrs <- fmt.Errorf("ended transaction: got %w, want ErrTxDone", err)
				close(leakErrs)
				return
			}
		}
	}()
	errs := make(chan error, workers)
	for w := range workers {
		wg.Go(func() {
			for i := range each {
				err := s.InTx(t.Context(), func(ctx context.Context, tx store.Tx) error {
					stage := fmt.Sprintf("w%d", w)
					n, err := tx.CountAttempts(ctx, "r1", stage)
					if err != nil {
						return err
					}
					if n != i {
						return fmt.Errorf("worker %d sees %d of its rows, want %d", w, n, i)
					}
					if _, err := tx.InsertStageRun(ctx, store.StageRun{
						ID: fmt.Sprintf("s-%d-%d", w, i), RunID: "r1", Stage: stage, Attempt: i + 1, Visit: 1,
						State: store.StateSubmitted, CreatedAt: ms(int64(i)),
					}, store.InsertOptions{}); err != nil {
						return err
					}
					if _, err := tx.AppendTransition(ctx, store.Transition{RunID: "r1", Event: stage, At: ms(int64(i))}); err != nil {
						return err
					}
					_, err = tx.ListDispatchable(ctx, 5, 0)
					return err
				})
				if err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for err := range leakErrs {
		t.Error(err)
	}
	mustTx(t, s, func(ctx context.Context, tx store.Tx) error {
		log, err := tx.Transitions(ctx, "r1", 0)
		if err != nil {
			return err
		}
		if len(log) != workers*each {
			t.Errorf("%d transitions, want %d", len(log), workers*each)
		}
		for i, tr := range log {
			if tr.ID != int64(i+1) {
				t.Fatalf("transition %d has id %d, want %d", i, tr.ID, i+1)
			}
		}
		rows, err := tx.ListStageRuns(ctx, store.StageRunFilter{Limit: workers * each * 2})
		if err != nil {
			return err
		}
		if len(rows) != workers*each {
			t.Errorf("%d stage runs, want %d", len(rows), workers*each)
		}
		return nil
	})
}

// TestNestedAcrossStores checks that a transaction's ctx refuses a
// transaction on any memstore, not only its own.
func TestNestedAcrossStores(t *testing.T) {
	a, b := memstore.New(), memstore.New()
	mustTx(t, a, func(ctx context.Context, _ store.Tx) error {
		if err := b.InTx(ctx, func(context.Context, store.Tx) error { return nil }); !errors.Is(err, store.ErrNested) {
			t.Errorf("InTx on another store in a transaction's ctx: got %v, want ErrNested", err)
		}
		return nil
	})
}

func TestClose(t *testing.T) {
	if err := memstore.New().Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
