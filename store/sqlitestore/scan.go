package sqlitestore

import (
	"database/sql"
	"fmt"
	"time"
)

// A row's absent values (a zero time, an empty string, nil JSON, a
// ProgressSeq of 0) are NULL in the tables. The argument helpers map a value
// to what SQLite writes, and the scan targets map a column back.
//
// Caller-supplied text and JSON are kept in BLOB columns so NUL bytes, WTF-8
// lone surrogates, whitespace, key order and duplicate keys round-trip byte
// for byte and compare by bytes. Times are INTEGER UTC Unix milliseconds; a
// zero time.Time maps to NULL while time.UnixMilli(0) maps to 0.

// timeArg is a time column's value: NULL for the zero time, else UTC Unix ms.
func timeArg(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().UnixMilli()
}

// intArg is a nullable integer column's value: NULL for 0.
func intArg(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

// textArg is a nullable TEXT column's value: NULL for the empty string.
func textArg(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// bytesArg is a nullable BLOB column's value: NULL for the empty string.
func bytesArg(s string) any {
	if s == "" {
		return nil
	}
	return []byte(s)
}

// bytesReq is a BLOB value that is never NULL, even for the empty string.
func bytesReq(s string) []byte {
	return append([]byte{}, s...)
}

// jsonArg is a JSON BLOB column's value: NULL for absent JSON, else a copy of
// its bytes as they are.
func jsonArg(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return append([]byte(nil), b...)
}

// utc scans an INTEGER UTC Unix-millisecond column into a UTC time.Time;
// NULL is the zero time.
type utc struct{ p *time.Time }

func (u utc) Scan(src any) error {
	var n sql.NullInt64
	if err := n.Scan(src); err != nil {
		return err
	}
	if !n.Valid {
		*u.p = time.Time{}
		return nil
	}
	*u.p = time.UnixMilli(n.Int64).UTC()
	return nil
}

// optInt scans a nullable INTEGER column; NULL is 0.
type optInt struct{ p *int }

func (o optInt) Scan(src any) error {
	var n sql.NullInt64
	if err := n.Scan(src); err != nil {
		return err
	}
	if !n.Valid {
		*o.p = 0
		return nil
	}
	*o.p = int(n.Int64)
	return nil
}

// optText scans a nullable TEXT column; NULL is the empty string.
type optText struct{ p *string }

func (o optText) Scan(src any) error {
	var s sql.NullString
	if err := s.Scan(src); err != nil {
		return err
	}
	if !s.Valid {
		*o.p = ""
		return nil
	}
	*o.p = s.String
	return nil
}

// bytesText scans a BLOB column into a string, byte for byte; NULL is "".
type bytesText struct{ p *string }

func (b bytesText) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*b.p = ""
		return nil
	case []byte:
		*b.p = string(v)
		return nil
	case string:
		*b.p = v
		return nil
	default:
		return fmt.Errorf("sqlitestore: cannot scan %T into string", src)
	}
}

// optBytesText scans a nullable BLOB column into a string pointer: nil for
// NULL, so an empty value stays distinct from an absent one.
type optBytesText struct{ p **string }

func (o optBytesText) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*o.p = nil
		return nil
	case []byte:
		s := string(v)
		*o.p = &s
		return nil
	case string:
		s := v
		*o.p = &s
		return nil
	default:
		return fmt.Errorf("sqlitestore: cannot scan %T into *string", src)
	}
}

// rawBytes scans a nullable BLOB column into a freshly copied []byte; NULL is nil.
type rawBytes struct{ p *[]byte }

func (rb rawBytes) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*rb.p = nil
		return nil
	case []byte:
		if len(v) == 0 {
			*rb.p = []byte{}
			return nil
		}
		*rb.p = append([]byte(nil), v...)
		return nil
	case string:
		*rb.p = []byte(v)
		return nil
	default:
		return fmt.Errorf("sqlitestore: cannot scan %T into []byte", src)
	}
}
