//go:build race

package sqlitestore_test

// The race detector slows every transaction many times over, so the engines
// test drives fewer runs under it.
const (
	sharedRuns   = 6
	isolatedRuns = 2
)
