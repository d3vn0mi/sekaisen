package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

// A claim another transaction holds reads as not found, and is found again
// once that transaction ends, committed or rolled back.
func TestClaimSkipsHeld(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hold   func(ctx context.Context, tx store.Tx) error
		commit bool
	}{
		{"claim then commit", func(ctx context.Context, tx store.Tx) error {
			_, ok, err := tx.ClaimStageRun(ctx, "s1")
			if err == nil && !ok {
				err = errors.New("holder: s1 not found")
			}
			return err
		}, true},
		{"claim then roll back", func(ctx context.Context, tx store.Tx) error {
			_, ok, err := tx.ClaimStageRun(ctx, "s1")
			if err == nil && !ok {
				err = errors.New("holder: s1 not found")
			}
			return err
		}, false},
		{"update then commit", func(ctx context.Context, tx store.Tx) error {
			sr, _, err := tx.StageRun(ctx, "s1")
			if err != nil {
				return err
			}
			sr.ProgressNote = "held"
			ok, err := tx.UpdateStageRun(ctx, &sr)
			if err == nil && !ok {
				err = errors.New("holder: update lost")
			}
			return err
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t, newSchema(t), harnessA)
			seedStageRuns(t, s, "s1", "s2")
			ctx := testCtx(t)

			held, release := make(chan struct{}), make(chan struct{})
			// The holder lets go on every way out of the test, so its row
			// lock never outlives it.
			var once sync.Once
			free := func() { once.Do(func() { close(release) }) }
			defer free()
			done := make(chan error, 1)
			go func() {
				done <- s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
					if err := tc.hold(ctx, tx); err != nil {
						return err
					}
					close(held)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					if !tc.commit {
						return errors.New("roll back")
					}
					return nil
				})
			}()
			select {
			case <-held:
			case err := <-done:
				t.Fatalf("holder ended early: %v", err)
			}

			// A claim that waits for the held row instead of skipping it
			// fails here, within seconds.
			claimCtx, cancelClaim := context.WithTimeout(ctx, 5*time.Second)
			defer cancelClaim()
			err := s.InTx(claimCtx, func(ctx context.Context, tx store.Tx) error {
				sr, ok, err := tx.ClaimStageRun(ctx, "s1")
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err != nil || ok {
					t.Errorf("claim of a held row = %+v, found %v, err %v; want not found", sr, ok, err)
				}
				if _, ok, err := tx.ClaimStageRun(ctx, "s2"); err != nil || !ok {
					t.Errorf("claim of a free row = found %v, err %v; want found", ok, err)
				}
				// A plain read is not blocked by the lock.
				if _, ok, err := tx.StageRun(ctx, "s1"); err != nil || !ok {
					t.Errorf("read of a held row = found %v, err %v; want found", ok, err)
				}
				return nil
			})
			if claimCtx.Err() != nil {
				t.Fatalf("claim of a held row blocked: %v", err)
			}
			if err != nil {
				t.Fatalf("second transaction: %v", err)
			}

			free()
			if err := <-done; tc.commit && err != nil {
				t.Fatalf("holder: %v", err)
			}
			err = s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
				if _, ok, err := tx.ClaimStageRun(ctx, "s1"); err != nil || !ok {
					t.Errorf("claim after the holder ended = found %v, err %v; want found", ok, err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Two compare-and-sets on one version: the second waits for the first to
// commit, then loses as false, never as an error.
func TestCompareAndSetRace(t *testing.T) {
	type target struct {
		name string
		// write is a compare-and-set at version 1; note reads the row back.
		write func(ctx context.Context, tx store.Tx, note string) (bool, error)
		note  func(ctx context.Context, tx store.Tx) (string, int64, error)
	}
	targets := []target{
		{"run", func(ctx context.Context, tx store.Tx, note string) (bool, error) {
			r, _, err := tx.Run(ctx, "r1")
			if err != nil {
				return false, err
			}
			r.CurrentStage = note
			r.Version = 1
			return tx.UpdateRun(ctx, &r)
		}, func(ctx context.Context, tx store.Tx) (string, int64, error) {
			r, _, err := tx.Run(ctx, "r1")
			return r.CurrentStage, r.Version, err
		}},
		{"stage run", func(ctx context.Context, tx store.Tx, note string) (bool, error) {
			sr, _, err := tx.StageRun(ctx, "s1")
			if err != nil {
				return false, err
			}
			sr.ProgressNote = note
			sr.Version = 1
			return tx.UpdateStageRun(ctx, &sr)
		}, func(ctx context.Context, tx store.Tx) (string, int64, error) {
			sr, _, err := tx.StageRun(ctx, "s1")
			return sr.ProgressNote, sr.Version, err
		}},
	}
	for _, tg := range targets {
		t.Run(tg.name, func(t *testing.T) {
			schema := newSchema(t)
			s := open(t, schema, harnessA)
			seedStageRuns(t, s, "s1")
			ctx := testCtx(t)

			firstWrote, commitFirst := make(chan struct{}), make(chan struct{})
			firstDone := make(chan error, 1)
			go func() {
				firstDone <- s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
					ok, err := tg.write(ctx, tx, "first")
					if err != nil || !ok {
						return errors.New("first writer did not win: " + errString(err))
					}
					close(firstWrote)
					<-commitFirst
					return nil
				})
			}()
			select {
			case <-firstWrote:
			case err := <-firstDone:
				t.Fatalf("first writer ended early: %v", err)
			}

			secondResult := make(chan error, 1)
			var secondOK bool
			go func() {
				secondResult <- s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
					var err error
					secondOK, err = tg.write(ctx, tx, "second")
					return err
				})
			}()
			// The second compare-and-set is now waiting on the first's row lock.
			waitBlocked(ctx, t, schema, 1)
			select {
			case err := <-secondResult:
				t.Fatalf("second writer finished while the first held the row: %v", err)
			default:
			}
			close(commitFirst)
			if err := <-firstDone; err != nil {
				t.Fatalf("first writer: %v", err)
			}
			if err := <-secondResult; err != nil {
				t.Fatalf("second writer returned an error, want false: %v", err)
			}
			if secondOK {
				t.Fatal("second writer won on a stale version")
			}
			err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
				note, version, err := tg.note(ctx, tx)
				if note != "first" || version != 2 {
					t.Errorf("stored row = %q at version %d, want \"first\" at 2", note, version)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func errString(err error) string {
	if err == nil {
		return "false"
	}
	return err.Error()
}

// Many writers at one version: exactly one wins and nobody sees an error.
func TestCompareAndSetManyWriters(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	seedStageRuns(t, s, "s1")
	ctx := testCtx(t)
	const writers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	wins := make(chan string, writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			note := "w" + strconv.Itoa(i)
			<-start
			err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
				sr, _, err := tx.StageRun(ctx, "s1")
				if err != nil {
					return err
				}
				// Every writer read version 1 before the others committed.
				sr.Version = 1
				sr.ProgressNote = note
				ok, err := tx.UpdateStageRun(ctx, &sr)
				if ok {
					wins <- note
				}
				return err
			})
			if err != nil {
				t.Errorf("writer %s: %v", note, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(wins)
	var won []string
	for w := range wins {
		won = append(won, w)
	}
	if len(won) != 1 {
		t.Fatalf("%d writers won (%v), want exactly one", len(won), won)
	}
	err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		sr, _, err := tx.StageRun(ctx, "s1")
		if sr.ProgressNote != won[0] || sr.Version != 2 {
			t.Errorf("stored %q at version %d, want %q at 2", sr.ProgressNote, sr.Version, won[0])
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Two transactions that lock two stage runs in opposite order deadlock;
// PostgreSQL ends one of them. That one returns store.ErrConflict after its
// rollback, with nothing of it left; the other commits both its writes.
func TestDeadlockIsConflict(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	seedStageRuns(t, s, "s1", "s2")
	ctx := testCtx(t)

	holdsFirst := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	body := func(who int, first, second, note string) error {
		return s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			write := func(id string) error {
				sr, ok, err := tx.StageRun(ctx, id)
				if err != nil || !ok {
					return errors.New("read " + id + ": " + errString(err))
				}
				sr.ProgressNote = note
				ok, err = tx.UpdateStageRun(ctx, &sr)
				if err == nil && !ok {
					err = errors.New("update " + id + " lost")
				}
				return err
			}
			if err := write(first); err != nil {
				return err
			}
			// Both bodies hold their first row before either asks for its
			// second, so each waits on the other: the deadlock is certain.
			close(holdsFirst[who])
			select {
			case <-holdsFirst[1-who]:
			case <-ctx.Done():
				return ctx.Err()
			}
			return write(second)
		})
	}
	results := make(chan error, 2)
	go func() { results <- body(0, "s1", "s2", "A") }()
	go func() { results <- body(1, "s2", "s1", "B") }()
	errs := []error{<-results, <-results}

	var conflicts, commits int
	for _, err := range errs {
		switch {
		case err == nil:
			commits++
		case errors.Is(err, store.ErrConflict):
			conflicts++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if conflicts != 1 || commits != 1 {
		t.Fatalf("got %d conflicts and %d commits (%v), want one of each", conflicts, commits, errs)
	}

	// The winner's two writes are there; the loser left nothing.
	err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var notes [2]string
		for i, id := range []string{"s1", "s2"} {
			sr, _, err := tx.StageRun(ctx, id)
			if err != nil {
				return err
			}
			notes[i] = sr.ProgressNote
			if sr.Version != 2 {
				t.Errorf("%s at version %d, want 2 (one committed write)", id, sr.Version)
			}
		}
		if notes[0] != notes[1] || (notes[0] != "A" && notes[0] != "B") {
			t.Errorf("rows hold %q and %q, want both written by the same body", notes[0], notes[1])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The store is usable afterwards.
	if err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, _, err := tx.Run(ctx, "r1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// A second transaction's LockDispatch waits until the first ends, and a
// transaction that holds it takes it again without waiting for itself.
func TestLockDispatchWaits(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	ctx := testCtx(t)

	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	defer free()
	done := make(chan error, 1)
	go func() {
		done <- s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			if err := tx.LockDispatch(ctx); err != nil {
				return err
			}
			if err := tx.LockDispatch(ctx); err != nil {
				return err
			}
			// What the holder writes is visible to the waiter only once
			// the holder has committed.
			if err := tx.PutLimit(ctx, store.Limit{Scope: "provider", Key: "held", PausedUntil: time.UnixMilli(1 << 40).UTC(), SetAt: time.UnixMilli(1).UTC()}); err != nil {
				return err
			}
			close(held)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("holder ended early: %v", err)
	}

	// While the first holds the lock, a second with a short deadline gives
	// up with the deadline, not with the lock.
	short, cancelShort := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancelShort()
	err := s.InTx(short, func(ctx context.Context, tx store.Tx) error { return tx.LockDispatch(ctx) })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockDispatch while held = %v, want the deadline", err)
	}

	// A second that can wait returns only after the first has ended.
	long, cancelLong := context.WithTimeout(ctx, 3*time.Second)
	defer cancelLong()
	got := make(chan error, 1)
	waiting := make(chan struct{})
	go func() {
		got <- s.InTx(long, func(ctx context.Context, tx store.Tx) error {
			close(waiting)
			if err := tx.LockDispatch(ctx); err != nil {
				return err
			}
			limits, err := tx.Limits(ctx, time.UnixMilli(2).UTC())
			if err != nil {
				return err
			}
			if len(limits) != 1 || limits[0].Key != "held" {
				return fmt.Errorf("LockDispatch returned before the holder committed: limits %v", limits)
			}
			return nil
		})
	}()
	<-waiting
	select {
	case err := <-got:
		t.Fatalf("second transaction ended while the lock was held: %v", err)
	default:
	}
	free()
	if err := <-done; err != nil {
		t.Fatalf("holder: %v", err)
	}
	if err := <-got; err != nil {
		t.Fatalf("second transaction: %v", err)
	}
}
