// Package pgdsn reads facts about a PostgreSQL connection string that the
// commands holding one need before they connect.
package pgdsn

import (
	"errors"
	"regexp"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"
)

// HasPassword reports whether a connection string names a password or the
// passphrase of a client key (sslpassword), however empty, as pgx reads it: in a URL's user information or query, or
// as a key=value pair. A passfile or service file the string points to may
// hold one; that is the host's, not the string's, and is allowed.
//
// pgx is asked to parse the string with every key it names allowed but
// password: each key it refuses is allowed in turn, until it refuses
// password or sslpassword, parses the string, or fails for another reason (a string pgx
// cannot read is an error, whose text is never the string's).
func HasPassword(dsn string) (bool, error) {
	allowed := []string{}
	for range len(dsn) + 2 {
		_, err := pgconn.ParseConfigWithOptions(dsn, pgconn.ParseConfigOptions{ConnStringAllowedKeys: allowed})
		if err == nil {
			return false, nil
		}
		key, refused := refusedKey(err)
		if !refused {
			return false, ErrUnreadable
		}
		if key == "password" || key == "sslpassword" || slices.Contains(allowed, key) {
			return true, nil
		}
		allowed = append(allowed, key)
	}
	return true, nil // more keys than the string can name: not a string pgx reads as we do
}

// ErrUnreadable is a connection string pgx cannot parse.
var ErrUnreadable = errors.New("the connection string cannot be read")

// refusedKeyText is how pgx names a key outside ConnStringAllowedKeys, at
// the end of its error.
var refusedKeyText = regexp.MustCompile(`connection string key ("(?:[^"\\]|\\.)*") is not in ConnStringAllowedKeys$`)

// refusedKey is the key pgx refused as not allowed, if that is what err is.
func refusedKey(err error) (string, bool) {
	var pe *pgconn.ParseConfigError
	if !errors.As(err, &pe) {
		return "", false
	}
	m := refusedKeyText.FindStringSubmatch(pe.Error())
	if m == nil {
		return "", false
	}
	key, err := strconv.Unquote(m[1])
	return key, err == nil
}
