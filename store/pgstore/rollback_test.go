package pgstore

import (
	"context"
	"testing"
	"time"
)

// A rollback outlives the caller's ctx, so a body cancelled mid-transaction
// still rolls back, but is bounded, so a lost connection cannot hold the
// caller until the kernel gives up on it.
func TestRollbackContext(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancel := rollbackContext(parent)
	defer cancel()
	cancelParent()
	if err := ctx.Err(); err != nil {
		t.Fatalf("the rollback ctx ended with its parent: %v", err)
	}
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > rollbackTimeout || time.Until(deadline) <= 0 {
		t.Fatalf("deadline %v (set %v), want within %v", deadline, ok, rollbackTimeout)
	}
	if rollbackTimeout != 10*time.Second {
		t.Fatalf("rollbackTimeout = %v", rollbackTimeout)
	}
}
