package token

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"testing"
)

func TestDeriveVector(t *testing.T) {
	got := Derive(make([]byte, 32), "r_0000000000AA:draft:1")
	if want := "4I8SGLtYwvrzSyjHX83ChwtLUyVBJxgjgJ2DOQklnJg"; got != want {
		t.Fatalf("Derive = %q, want %q", got, want)
	}
}

func TestDerive(t *testing.T) {
	secret := bytes.Repeat([]byte{7}, 32)
	tok := Derive(secret, "r_1:draft:1")
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`).MatchString(tok) {
		t.Fatalf("token %q is not 43 characters of base64url", tok)
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("sekaisen-token-v1\x00r_1:draft:1"))
	if want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil)); tok != want {
		t.Fatalf("Derive = %q, want %q", tok, want)
	}
	if Derive(secret, "r_1:draft:1") != tok {
		t.Fatal("the same secret and key gave another token")
	}
	if Derive(secret, "r_1:draft:2") == tok {
		t.Fatal("another key gave the same token")
	}
	if Derive(bytes.Repeat([]byte{8}, 32), "r_1:draft:1") == tok {
		t.Fatal("another secret gave the same token")
	}
}

func TestHash(t *testing.T) {
	tok := Derive(bytes.Repeat([]byte{7}, 32), "r_1:draft:1")
	sum := sha256.Sum256([]byte(tok))
	if got, want := Hash(tok), hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("Hash = %q, want %q", got, want)
	}
}

func TestEqual(t *testing.T) {
	h := Hash("a-token")
	cases := []struct {
		a, b string
		want bool
	}{
		{Hash("a-token"), h, true},
		{Hash("other"), h, false},
		{"abc", h, false},
		{h, "abc", false},
		{"", "", true},
	}
	for _, c := range cases {
		if got := Equal(c.a, c.b); got != c.want {
			t.Errorf("Equal(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestTurnKey(t *testing.T) {
	cases := []struct {
		seq  int
		want string
	}{
		{0, "r_1:draft:1"},
		{1, "r_1:draft:1"},
		{2, "r_1:draft:1:2"},
		{10, "r_1:draft:1:10"},
	}
	for _, c := range cases {
		if got := TurnKey("r_1:draft:1", c.seq); got != c.want {
			t.Errorf("TurnKey(seq %d) = %q, want %q", c.seq, got, c.want)
		}
	}
}
