package schema_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/d3vn0mi/sekaisen/schema"
)

// format1SHA256 is the SHA-256 of format-1.json. Until the supervisor key and its targets were
// added, it was the digest the TypeScript reference's copy had when that copy was removed. A change
// to the schema is a format change: it changes this constant in the same commit, and the commit
// message says why.
const format1SHA256 = "761c25b59bf4db8c4287249771aa9be6acef307d9a9c9d09f85cb612489000d2"

// checkDigest reports an error naming both digests when the SHA-256 of b is not want.
func checkDigest(b []byte, want string) error {
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("the schema's SHA-256 is %s, want %s", got, want)
	}
	return nil
}

func TestFormat1MatchesPinnedDigest(t *testing.T) {
	if err := checkDigest(schema.Format1(), format1SHA256); err != nil {
		t.Fatal(err)
	}
}

func TestCheckDigestFailsOnOneChangedByte(t *testing.T) {
	b := schema.Format1()
	b[len(b)/2] ^= 0x01
	sum := sha256.Sum256(b)
	got := hex.EncodeToString(sum[:])

	err := checkDigest(b, format1SHA256)
	if err == nil {
		t.Fatal("a schema with one changed byte matched the pinned digest")
	}
	for _, d := range []string{got, format1SHA256} {
		if !strings.Contains(err.Error(), d) {
			t.Errorf("error %q does not name the digest %s", err, d)
		}
	}
}

func TestFormat1IsValidJSON(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(schema.Format1(), &doc); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
}

func TestFormat1ReturnsACopy(t *testing.T) {
	a := schema.Format1()
	a[0] = 'X'
	if schema.Format1()[0] == 'X' {
		t.Fatal("mutating the result changed the embedded schema")
	}
}
