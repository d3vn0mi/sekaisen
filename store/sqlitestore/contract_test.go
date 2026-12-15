package sqlitestore_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
	"github.com/d3vn0mi/sekaisen/store/storetest"
)

func TestContract(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		storetest.Run(t, func(t *testing.T) store.Store {
			t.Helper()
			s, err := sqlitestore.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"), sqlitestore.Options{Harness: "contract@test"})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			return s
		})
	})

	t.Run("memory", func(t *testing.T) {
		storetest.Run(t, func(t *testing.T) store.Store {
			t.Helper()
			s, err := sqlitestore.Open(context.Background(), ":memory:", sqlitestore.Options{Harness: "contract@test"})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			return s
		})
	})
}
