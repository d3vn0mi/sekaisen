package serve

import (
	"context"
	"path/filepath"
	"testing"
)

func TestOpenStoreSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runs.db")
	cfg := &Config{Store: StoreConfig{DSN: "sqlite:" + path, Harness: "openclaw@demo"}}

	st, closeStore, err := openPostgres(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if st == nil {
		t.Fatal("no store")
	}
	closeStore()

	// the file is bound to its harness: another name is refused
	cfg.Store.Harness = "openclaw@other"
	if _, _, err := openPostgres(context.Background(), cfg); err == nil {
		t.Error("a file bound to another harness opened")
	}
}
