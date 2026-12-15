//go:build !unix

package sqlitestore

// Without Unix owners and modes there is nothing to check: the file's access
// control is the host's.
const noFollow = 0

func checkPrivate(string) error { return nil }
