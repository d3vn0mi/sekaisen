package pgstore_test

import (
	"testing"

	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/storetest"
)

// TestContract runs the contract suite every store passes, each subtest on a
// fresh schema, once on a pool in each query mode a host may choose: behind
// a pooler in transaction mode a host runs exec or simple_protocol.
func TestContract(t *testing.T) {
	for _, m := range execModes {
		t.Run(m.name, func(t *testing.T) {
			pool := poolInMode(t, m.mode)
			storetest.Run(t, func(t *testing.T) store.Store {
				return openOn(t, pool, newSchema(t), harnessA)
			})
		})
	}
}
