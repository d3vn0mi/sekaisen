package pgstore_test

import (
	"testing"

	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/storetest"
)

// TestContract runs the contract suite every store passes, each subtest on a
// fresh schema.
func TestContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store {
		return open(t, newSchema(t), harnessA)
	})
}
