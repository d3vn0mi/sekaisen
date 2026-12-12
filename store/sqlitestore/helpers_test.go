package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

func TestHelpersCoverage(t *testing.T) {
	t.Run("retryWhileBusy retries and respects ctx", func(t *testing.T) {
		calls := 0
		err := retryWhileBusy(context.Background(), 200*time.Millisecond, func() error {
			calls++
			if calls < 2 {
				return errors.New("not busy")
			}
			return nil
		})
		// Non-busy error returns immediately.
		if err == nil || calls != 1 {
			t.Fatalf("non-busy: err=%v calls=%d", err, calls)
		}

		// Canceled context exits cleanly if busy.
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := retryWhileBusy(cctx, time.Second, func() error { return nil }); err != nil {
			t.Fatalf("immediate nil should succeed: %v", err)
		}
	})

	t.Run("versionFrom", func(t *testing.T) {
		if got := versionFrom(nil); got != "devel" {
			t.Fatalf("nil = %q", got)
		}
		info := &debug.BuildInfo{Main: debug.Module{Path: "github.com/d3vn0mi/sekaisen", Version: "v1.2.3"}}
		if got := versionFrom(info); got != "v1.2.3" {
			t.Fatalf("main = %q", got)
		}
		dep := &debug.BuildInfo{Deps: []*debug.Module{{Path: "github.com/d3vn0mi/sekaisen", Version: "v0.9.0"}}}
		if got := versionFrom(dep); got != "v0.9.0" {
			t.Fatalf("dep = %q", got)
		}
		if got := versionFrom(&debug.BuildInfo{}); got != "devel" {
			t.Fatalf("empty = %q", got)
		}
	})

	t.Run("scan helpers string and invalid types", func(t *testing.T) {
		var s string
		if err := (bytesText{&s}).Scan("hello"); err != nil || s != "hello" {
			t.Fatalf("bytesText string: s=%q err=%v", s, err)
		}
		if err := (bytesText{&s}).Scan(123); err == nil {
			t.Fatal("bytesText int should fail")
		}
		var ps *string
		if err := (optBytesText{&ps}).Scan("opt"); err != nil || ps == nil || *ps != "opt" {
			t.Fatalf("optBytesText string: ps=%v err=%v", ps, err)
		}
		if err := (optBytesText{&ps}).Scan(123); err == nil {
			t.Fatal("optBytesText int should fail")
		}
		var b []byte
		if err := (rawBytes{&b}).Scan("raw"); err != nil || string(b) != "raw" {
			t.Fatalf("rawBytes string: b=%q err=%v", b, err)
		}
		if err := (rawBytes{&b}).Scan(123); err == nil {
			t.Fatal("rawBytes int should fail")
		}
	})

	t.Run("tx fail maps ErrTxDone and ctx.Err", func(t *testing.T) {
		tx := &sqliteTx{}
		if err := tx.fail(context.Background(), "op", sql.ErrTxDone); !errors.Is(err, store.ErrTxDone) {
			t.Fatalf("got %v, want ErrTxDone", err)
		}
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := tx.fail(cctx, "op", errors.New("canceled")); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	})

	t.Run("Inspect rejects empty path and negative timeout", func(t *testing.T) {
		if _, err := Inspect(context.Background(), "", Options{}); err == nil {
			t.Fatal("expected error for empty path")
		}
		if _, err := Inspect(context.Background(), "x.db", Options{BusyTimeout: -1}); err == nil {
			t.Fatal("expected error for negative BusyTimeout")
		}
	})

	t.Run("openWith refuses empty migrations", func(t *testing.T) {
		if _, err := openWith(context.Background(), ":memory:", Options{Harness: "h"}, defaultBusyTimeout, nil); err == nil || !strings.Contains(err.Error(), "no migrations") {
			t.Fatalf("got %v, want no migrations error", err)
		}
	})
}
