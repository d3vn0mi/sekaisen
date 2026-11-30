package storetest_test

import (
	"testing"

	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
	"github.com/d3vn0mi/sekaisen/store/storetest"
)

// TestRunOnMemstore runs the suite against the in-memory store from the
// suite's own package, so that coverage counts the suite's lines too.
func TestRunOnMemstore(t *testing.T) {
	storetest.Run(t, func(*testing.T) store.Store { return memstore.New() })
}
