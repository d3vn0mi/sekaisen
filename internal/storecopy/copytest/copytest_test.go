package copytest

import (
	"testing"

	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// Fill writes what Read reads back: every kind of row, the stage runs in
// CreatedAt order, the definition no run pins left out.
func TestFillReadsBack(t *testing.T) {
	st := memstore.New()
	Fill(t, st)
	c := Read(t, st)
	if len(c.Defs) != 2 || len(c.Runs) != 3 || len(c.StageRuns) != 6 || len(c.Order) != 8 || len(c.BySeq) != 6 ||
		len(c.Gates) != 2 || len(c.Limits) != 1 || c.StageRuns[0].ID != "s_r1a" || c.BySeq[0] != "s_r2a" {
		t.Errorf("read %+v", c)
	}
	Same(t, c, Read(t, st))
}
