package checks

import (
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
)

// schemaFindings reports every problem found while loading the file as an
// error.
func schemaFindings(l *format.Loaded) []diag.Finding {
	out := make([]diag.Finding, 0, len(l.Problems))
	for _, p := range l.Problems {
		out = append(out, diag.Finding{Check: "schema", Severity: diag.Error, Message: p})
	}
	return out
}
