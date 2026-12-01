package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/store"
)

func appendTransition(ctx context.Context, tx store.Tx, runID, event string) (int64, error) {
	return tx.AppendTransition(ctx, store.Transition{RunID: runID, To: "working", Event: event, Actor: "engine", At: ms(5)})
}

// A transition sends one notification, "<id>:<run id>", on the schema's
// channel once its transaction commits: two transitions give two, a rolled
// back transaction gives none, and a run id too long for the payload is left
// out.
func TestNotify(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	ctx := testCtx(t)
	conn := listen(ctx, t, s.Channel())

	// commitSentinel commits one transition of its own, on a connection the
	// transaction under test does not hold.
	commitSentinel := func(event string) int64 {
		t.Helper()
		var id int64
		err := s.InTx(testCtx(t), func(ctx context.Context, tx store.Tx) (err error) {
			id, err = appendTransition(ctx, tx, "sentinel", event)
			return err
		})
		if err != nil {
			t.Fatalf("sentinel: %v", err)
		}
		return id
	}

	t.Run("two transitions, two notifications after commit", func(t *testing.T) {
		var first, second int64
		var before int64
		err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) (err error) {
			if first, err = appendTransition(ctx, tx, "r1", "a"); err != nil {
				return err
			}
			if second, err = appendTransition(ctx, tx, "r1", "b"); err != nil {
				return err
			}
			// A transaction that commits now is delivered first: nothing of
			// this one has been sent yet.
			before = commitSentinel("before")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{fmt.Sprintf("%d:sentinel", before), fmt.Sprintf("%d:r1", first), fmt.Sprintf("%d:r1", second)}
		if got := receive(ctx, t, conn, 3); !slices.Equal(got, want) {
			t.Fatalf("notifications = %q, want %q", got, want)
		}
		if second != first+1 {
			t.Errorf("ids %d and %d are not consecutive", first, second)
		}
	})

	t.Run("none after a rollback", func(t *testing.T) {
		boom := errors.New("boom")
		err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
			if _, err := appendTransition(ctx, tx, "r1", "lost"); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("InTx = %v, want boom", err)
		}
		// The next delivery is the sentinel's: the rolled-back one never was.
		id := commitSentinel("after")
		if got, want := receive(ctx, t, conn, 1), []string{fmt.Sprintf("%d:sentinel", id)}; !slices.Equal(got, want) {
			t.Fatalf("notifications = %q, want only %q", got, want)
		}
	})

	t.Run("long run id", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			runID string
			full  bool
		}{
			{"7000 bytes are sent", strings.Repeat("r", 7000), true},
			{"7001 bytes are left out", strings.Repeat("r", 7001), false},
			{"multi-byte past the limit", strings.Repeat("é", 3501), false},
		} {
			var id int64
			err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) (err error) {
				id, err = appendTransition(ctx, tx, tc.runID, "long")
				return err
			})
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			want := strconv.FormatInt(id, 10) + ":"
			if tc.full {
				want += tc.runID
			}
			got := receive(ctx, t, conn, 1)
			if len(got) != 1 || got[0] != want {
				t.Errorf("%s: payload %.40q (%d bytes), want %.40q (%d bytes)", tc.name, got, len(got[0]), want, len(want))
			}
		}
	})
}
