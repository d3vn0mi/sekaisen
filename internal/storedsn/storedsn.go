// Package storedsn distinguishes explicit SQLite store locators (sqlite:<path>
// or sqlite://<path>) from PostgreSQL DSNs so CLI and MCP flags never treat a
// typo'd PostgreSQL DSN as a SQLite file path.
package storedsn

import (
	"errors"
	"strings"
)

const (
	sqlitePrefix    = "sqlite:"
	sqliteURLPrefix = "sqlite://"
	memoryPath      = ":memory:"
)

var (
	// ErrEmptyPath is returned when --store has a sqlite: prefix with no path.
	ErrEmptyPath = errors.New("sqlite store path must not be empty")
	// ErrMemory is returned when --store specifies an in-memory SQLite database.
	ErrMemory = errors.New("sqlite store does not support in-memory databases")
)

// ParseSQLite reports whether raw selects a SQLite store. What follows the
// prefix is a file path, never a URL host: "sqlite://rel.db" is the relative
// path "rel.db" and "sqlite:///abs.db" is "/abs.db". Strings starting with
// "sqlite://" or "sqlite:" return isSQLite == true and the file path, refusing
// empty paths and ":memory:". All other strings return isSQLite == false and
// err == nil so they are routed to PostgreSQL unchanged.
func ParseSQLite(raw string) (path string, isSQLite bool, err error) {
	switch {
	case strings.HasPrefix(raw, sqliteURLPrefix):
		path = strings.TrimPrefix(raw, sqliteURLPrefix)
	case strings.HasPrefix(raw, sqlitePrefix):
		path = strings.TrimPrefix(raw, sqlitePrefix)
	default:
		return "", false, nil
	}
	if path == "" {
		return "", true, ErrEmptyPath
	}
	if path == memoryPath {
		return "", true, ErrMemory
	}
	return path, true, nil
}
