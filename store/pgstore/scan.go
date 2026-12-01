package pgstore

import (
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// A row's absent values (a zero time, an empty string, nil JSON, a
// ProgressSeq of 0) are NULL in the tables. The argument helpers map a
// value to what pgx writes, and the scan targets map a column back.
//
// Text that a harness, an agent, a host or a caller supplies is kept in bytea
// columns: PostgreSQL text refuses NUL bytes and the lone surrogates a Go
// string may carry, and bytea orders by bytes. JSON goes to pgx as bytes and
// comes back as bytes, never through encoding/json, which would compact it
// and escape <>&.

// timeArg is a time column's value: NULL for the zero time.
func timeArg(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// intArg is a nullable integer column's value: NULL for 0.
func intArg(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

// textArg is a nullable text column's value: NULL for the empty string.
func textArg(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// bytesArg is a nullable bytea column's value: NULL for the empty string.
func bytesArg(s string) any {
	if s == "" {
		return nil
	}
	return []byte(s)
}

// bytesReq is a bytea value that is never NULL, even for the empty string.
func bytesReq(s string) []byte {
	return append([]byte{}, s...)
}

// jsonArg is a json column's value: NULL for absent JSON, else its bytes as
// they are, as text.
func jsonArg(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

// utc scans a timestamptz into a time in UTC, whatever the session's
// TimeZone; NULL is the zero time.
type utc struct{ p *time.Time }

func (u utc) ScanTimestamptz(v pgtype.Timestamptz) error {
	if !v.Valid {
		*u.p = time.Time{}
		return nil
	}
	*u.p = v.Time.UTC()
	return nil
}

// optInt scans a nullable integer column; NULL is 0.
type optInt struct{ p *int }

func (o optInt) ScanInt64(v pgtype.Int8) error {
	*o.p = int(v.Int64)
	return nil
}

// optText scans a nullable text column; NULL is the empty string.
type optText struct{ p *string }

func (o optText) ScanText(v pgtype.Text) error {
	*o.p = v.String
	return nil
}

// bytesText scans a bytea column into a string, byte for byte; NULL is the
// empty string.
type bytesText struct{ p *string }

func (b bytesText) ScanBytes(v []byte) error {
	*b.p = string(v)
	return nil
}

// optBytesText scans a nullable bytea column into a string pointer: nil for
// NULL, so an empty value stays apart from an absent one.
type optBytesText struct{ p **string }

func (o optBytesText) ScanBytes(v []byte) error {
	if v == nil {
		*o.p = nil
		return nil
	}
	s := string(v)
	*o.p = &s
	return nil
}
