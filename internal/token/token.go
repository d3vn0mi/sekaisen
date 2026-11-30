// Package token derives, hashes and compares the completion token of an
// attempt, and names the key each turn of it is sent under.
package token

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"strconv"
)

// MinSecretBytes is the shortest secret an engine accepts to derive tokens
// from.
const MinSecretBytes = 32

// derivation separates the token's HMAC input from any other use of the
// secret.
const derivation = "sekaisen-token-v1\x00"

// Derive is the completion token of one attempt: 43 characters of base64url
// without padding, the HMAC-SHA256 under secret of the derivation label and
// the attempt's idempotency key. The same secret and key always give the
// same token, so a turn resent after a restart carries the token the first
// one did.
func Derive(secret []byte, idempotencyKey string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(derivation + idempotencyKey))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Hash is the SHA-256 of a token as lower-case hex, the only form of it the
// store keeps.
func Hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Equal compares two hashes in time that depends only on their lengths;
// hashes of different lengths are unequal.
func Equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// TurnKey is the key handed to the harness for the dispatchSeq-th turn on a
// stage run: base for the first, base + ":" + dispatchSeq after that, so a
// resent dispatch reuses its key and the harness drops the duplicate.
func TurnKey(base string, dispatchSeq int) string {
	if dispatchSeq <= 1 {
		return base
	}
	return base + ":" + strconv.Itoa(dispatchSeq)
}
