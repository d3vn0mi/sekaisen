package pgstore_test

import (
	"context"
	"slices"
	"testing"

	"github.com/d3vn0mi/sekaisen/store"
)

func limit(key string, until int64, reason string, setAt int64) store.Limit {
	return store.Limit{Scope: "provider", Key: key, PausedUntil: ms(until), Reason: reason, SetAt: ms(setAt)}
}

func readLimits(ctx context.Context, t *testing.T, s store.Store, now int64) []store.Limit {
	t.Helper()
	var got []store.Limit
	err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) (err error) {
		got, err = tx.Limits(ctx, ms(now))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func putLimit(ctx context.Context, t *testing.T, s store.Store, l store.Limit) {
	t.Helper()
	err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error { return tx.PutLimit(ctx, l) })
	if err != nil {
		t.Fatal(err)
	}
}

// A later pause replaces an earlier one, with its reason and set time; an
// earlier or equal one changes nothing, whichever transaction commits first.
func TestPutLimitLaterWins(t *testing.T) {
	t.Run("sequential", func(t *testing.T) {
		s := open(t, newSchema(t), harnessA)
		ctx := testCtx(t)
		putLimit(ctx, t, s, limit("p", 200, "first", 10))
		putLimit(ctx, t, s, limit("p", 100, "earlier", 20))
		if got, want := readLimits(ctx, t, s, 0), []store.Limit{limit("p", 200, "first", 10)}; !limitsEqual(got, want) {
			t.Fatalf("after an earlier put: %+v, want %+v", got, want)
		}
		putLimit(ctx, t, s, limit("p", 200, "tie", 30))
		if got, want := readLimits(ctx, t, s, 0), []store.Limit{limit("p", 200, "first", 10)}; !limitsEqual(got, want) {
			t.Fatalf("after a tie: %+v, want %+v", got, want)
		}
		putLimit(ctx, t, s, limit("p", 300, "later", 40))
		if got, want := readLimits(ctx, t, s, 0), []store.Limit{limit("p", 300, "later", 40)}; !limitsEqual(got, want) {
			t.Fatalf("after a later put: %+v, want %+v", got, want)
		}
	})

	// Two transactions put the same key; the second waits for the first.
	for _, tc := range []struct {
		name          string
		first, second store.Limit
		want          store.Limit
	}{
		{"earlier then later", limit("p", 100, "early", 1), limit("p", 200, "late", 2), limit("p", 200, "late", 2)},
		{"later then earlier", limit("p", 200, "late", 2), limit("p", 100, "early", 1), limit("p", 200, "late", 2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := newSchema(t)
			s := open(t, schema, harnessA)
			ctx := testCtx(t)
			put, commit := make(chan struct{}), make(chan struct{})
			firstDone := make(chan error, 1)
			go func() {
				firstDone <- s.InTx(ctx, func(ctx context.Context, tx store.Tx) error {
					if err := tx.PutLimit(ctx, tc.first); err != nil {
						return err
					}
					close(put)
					<-commit
					return nil
				})
			}()
			select {
			case <-put:
			case err := <-firstDone:
				t.Fatalf("first put ended early: %v", err)
			}
			secondDone := make(chan error, 1)
			go func() {
				secondDone <- s.InTx(ctx, func(ctx context.Context, tx store.Tx) error { return tx.PutLimit(ctx, tc.second) })
			}()
			waitBlocked(ctx, t, schema, 1)
			close(commit)
			if err := <-firstDone; err != nil {
				t.Fatal(err)
			}
			if err := <-secondDone; err != nil {
				t.Fatal(err)
			}
			if got := readLimits(ctx, t, s, 0); !limitsEqual(got, []store.Limit{tc.want}) {
				t.Fatalf("stored %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Limits lists only a pause that ends after now, by scope then key.
func TestLimitsExcludeNow(t *testing.T) {
	s := open(t, newSchema(t), harnessA)
	ctx := testCtx(t)
	for _, l := range []store.Limit{
		limit("ends-before", 999, "r", 1),
		limit("ends-now", 1000, "r", 1),
		limit("ends-after", 1001, "r", 1),
		{Scope: "model", Key: "z", PausedUntil: ms(5000), Reason: "r", SetAt: ms(1)},
		limit("b", 5000, "r", 1),
		limit("a", 5000, "r", 1),
	} {
		putLimit(ctx, t, s, l)
	}
	got := readLimits(ctx, t, s, 1000)
	var keys []string
	for _, l := range got {
		keys = append(keys, l.Scope+"/"+l.Key)
	}
	if want := []string{"model/z", "provider/a", "provider/b", "provider/ends-after"}; !slices.Equal(keys, want) {
		t.Fatalf("Limits(now=1000) = %q, want %q", keys, want)
	}
	if err := s.InTx(ctx, func(ctx context.Context, tx store.Tx) error { return tx.ClearLimit(ctx, "provider", "a") }); err != nil {
		t.Fatal(err)
	}
	if got := readLimits(ctx, t, s, 1000); len(got) != 3 || got[1].Key != "b" {
		t.Fatalf("after ClearLimit: %+v", got)
	}
}

func limitsEqual(a, b []store.Limit) bool {
	return slices.EqualFunc(a, b, func(x, y store.Limit) bool {
		return x.Scope == y.Scope && x.Key == y.Key && x.PausedUntil.Equal(y.PausedUntil) && x.Reason == y.Reason && x.SetAt.Equal(y.SetAt)
	})
}
