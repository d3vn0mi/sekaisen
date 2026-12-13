//go:build !race

package sqlitestore_test

const (
	sharedRuns   = 20
	isolatedRuns = 4
)
