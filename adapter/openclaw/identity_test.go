package openclaw

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestSignPayloadVector checks the payload and signature against a vector
// produced by OpenClaw 2026.9.2's own buildDeviceAuthPayloadV3 and signing
// code (testdata/device-auth-v3.json).
func TestSignPayloadVector(t *testing.T) {
	data, err := os.ReadFile("testdata/device-auth-v3.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Seed, DeviceID, PublicKey, ClientID, ClientMode, Role string
		Scopes                                                []string
		SignedAtMs                                            int64
		Token, Nonce, Platform, DeviceFamily                  string
		Payload, Signature                                    string
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	seed, err := b64.DecodeString(v.Seed)
	if err != nil {
		t.Fatal(err)
	}
	id := newIdentity(ed25519.NewKeyFromSeed(seed))
	if id.deviceID != v.DeviceID || id.publicKey() != v.PublicKey {
		t.Fatalf("device id %s / public key %s, want %s / %s", id.deviceID, id.publicKey(), v.DeviceID, v.PublicKey)
	}
	payload := signPayload(id.deviceID, v.ClientID, v.ClientMode, v.Role, v.Scopes, v.SignedAtMs, v.Token, v.Nonce, v.Platform, v.DeviceFamily)
	if payload != v.Payload {
		t.Fatalf("payload\n got  %s\n want %s", payload, v.Payload)
	}
	if got := id.sign(payload); got != v.Signature {
		t.Fatalf("signature %s, want %s", got, v.Signature)
	}
	// The vector's client fields are the ones the client sends.
	if v.ClientID != clientID || v.ClientMode != clientMode || v.Role != role || strings.Join(v.Scopes, ",") != strings.Join(scopes, ",") {
		t.Fatalf("the vector's client fields differ from the client's constants")
	}
}

func TestIdentityCreatedPrivateAndReloaded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "identity.json")
	a, err := loadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	assertMode(t, path, 0o600)
	b, err := loadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	if a.deviceID != b.deviceID || !a.private.Equal(b.private) {
		t.Fatal("a reloaded identity differs from the one created")
	}
	assertOnlyFiles(t, dir, "identity.json")
}

func TestIdentityConcurrentCreateKeepsOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity.json")
	ids := make([]string, 8)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			id, err := loadOrCreateIdentity(path)
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = id.deviceID
		})
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("concurrent creators ended with different identities: %v", ids)
		}
	}
}

func TestCredentialFilesRefused(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "identity.json")
	if _, err := loadOrCreateIdentity(good); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0o640, 0o604, 0o620, 0o602, 0o644} {
		chmodOpen(t, good, mode)
		_, err := loadIdentity(good)
		if err == nil || !strings.Contains(err.Error(), "0600") || !strings.Contains(err.Error(), good) {
			t.Errorf("mode %04o: error %v, want a refusal naming the file and 0600", mode, err)
		}
	}
	if err := os.Chmod(good, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadIdentity(link); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("symlink: error %v", err)
	}
	if _, err := loadIdentity(dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("folder: error %v", err)
	}
	big := filepath.Join(dir, "big")
	writeFile(t, big, strings.Repeat("x", maxCredentialFile+1))
	if _, err := readCredential(big); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("large file: error %v", err)
	}
}

func TestIdentityContentChecked(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "identity.json")
	id, err := loadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	other, err := loadOrCreateIdentity(filepath.Join(dir, "other.json"))
	if err != nil {
		t.Fatal(err)
	}
	seed := b64.EncodeToString(id.private.Seed())
	cases := map[string]string{
		"garbage":            "SECRET-LOOKING-CONTENT-0123",
		"another version":    `{"version":2,"deviceId":"` + id.deviceID + `","publicKey":"` + id.publicKey() + `","privateKey":"` + seed + `"}`,
		"a short key":        `{"version":1,"deviceId":"` + id.deviceID + `","publicKey":"` + id.publicKey() + `","privateKey":"AAAA"}`,
		"another device id":  `{"version":1,"deviceId":"` + other.deviceID + `","publicKey":"` + id.publicKey() + `","privateKey":"` + seed + `"}`,
		"another public key": `{"version":1,"deviceId":"` + id.deviceID + `","publicKey":"` + other.publicKey() + `","privateKey":"` + seed + `"}`,
	}
	for name, content := range cases {
		writeFile(t, path, content)
		_, err := loadIdentity(path)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), seed) {
			t.Errorf("%s: the error quotes the file: %v", name, err)
		}
	}
}

func TestDeviceTokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "device-token.json")
	if tok, err := readDeviceToken(path, "dev"); err != nil || tok != "" {
		t.Fatalf("absent file: %q, %v", tok, err)
	}
	if err := writeDeviceToken(path, "dev", "operator", nil, "tok-1"); err != nil {
		t.Fatal(err)
	}
	assertMode(t, path, 0o600)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDeviceToken(path, "dev", "operator", scopes, "tok-2"); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Error("the token was rewritten in place, not replaced whole")
	}
	assertMode(t, path, 0o600)
	assertOnlyFiles(t, dir, "device-token.json")
	if tok, err := readDeviceToken(path, "dev"); err != nil || tok != "tok-2" {
		t.Fatalf("read back: %q, %v", tok, err)
	}
	if _, err := readDeviceToken(path, "another"); err == nil || strings.Contains(err.Error(), "tok-2") {
		t.Fatalf("a token of another device: %v", err)
	}
	writeFile(t, path, `{"version":1,"deviceId":"dev","token":""}`)
	if _, err := readDeviceToken(path, "dev"); err == nil {
		t.Fatal("an empty token was accepted")
	}
	chmodOpen(t, path, 0o640)
	if _, err := readDeviceToken(path, "dev"); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("a group-readable token file: %v", err)
	}
}

func TestGatewayTokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway-token")
	for content, want := range map[string]string{ //nolint:gosec // test strings, not credentials
		"gw-secret-1\n":                     "gw-secret-1",
		"gw-secret-1":                       "gw-secret-1",
		"gw-secret-1\r\n":                   "gw-secret-1",
		"GATEWAY_TOKEN=gw-secret-1\n":       "gw-secret-1",
		"_t0=gw-secret-1":                   "gw-secret-1",
		"OPENCLAW_GATEWAY_TOKEN=gw-sec=r=t": "gw-sec=r=t",
		"TOKEN=gw-secret-1==\n":             "gw-secret-1==",
		// Base64 padding after a name-like prefix is a bare token.
		"gw-secret==\n": "gw-secret==",
		// A prefix that is no variable name is part of a bare token.
		"1A=gw-secret-1": "1A=gw-secret-1",
		"a-b=gw-secret":  "a-b=gw-secret",
	} {
		writeFile(t, path, content)
		if tok, err := readGatewayToken(path); err != nil || tok != want {
			t.Errorf("%q: %q, %v; want %q", content, tok, err, want)
		}
	}
	for _, bad := range []string{
		"", "\n", "\r\n", "gw-secret-1\ngw-secret-2\n", " gw-secret-1\n", "gw-secret-1 \n", "gw-secret-1\n\n",
		"gw secret\n", "TOKEN=gw-secret-1\nOTHER=gw-secret-2\n", "export TOKEN=gw-secret-1\n",
		"TOKEN=\n", `TOKEN="gw-secret-1"`, "TOKEN='gw-secret-1'\n", "TOKEN=gw-secret-1 # note\n",
		"TOKEN=gw\tsecret\n", "gw-secret-1\r\r\n",
	} {
		writeFile(t, path, bad)
		_, err := readGatewayToken(path)
		if err == nil {
			t.Errorf("%q accepted", bad)
		} else if strings.Contains(err.Error(), "gw-secret") {
			t.Errorf("the error quotes the token: %v", err)
		}
	}
	writeFile(t, path, "gw-secret-1\n")
	chmodOpen(t, path, 0o644)
	if _, err := readGatewayToken(path); err == nil {
		t.Fatal("a world-readable gateway token was accepted")
	}
	if _, err := readGatewayToken(filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
}

func TestWriteCredentialFailures(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := writeCredential(path, []byte("a"), false); err != nil {
		t.Fatal(err)
	}
	if err := writeCredential(path, []byte("b"), false); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("no-clobber over an existing file: %v", err)
	}
	assertOnlyFiles(t, dir, "f")
	if err := writeCredential(filepath.Join(dir, "missing", "f"), []byte("a"), true); err == nil {
		t.Fatal("a write into a missing folder succeeded")
	}
	if err := writeDeviceToken(filepath.Join(dir, "missing", "f"), "d", "", nil, "t"); err == nil {
		t.Fatal("a token write into a missing folder succeeded")
	}
	if _, err := loadOrCreateIdentity(filepath.Join(dir, "missing", "id")); err == nil {
		t.Fatal("an identity created in a missing folder")
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

// chmodOpen opens a file to others, for a test that sees it refused.
func chmodOpen(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s: mode %04o, want %04o", path, got, want)
	}
}

func assertOnlyFiles(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s holds %v, want %v (a temporary file left behind?)", dir, got, want)
	}
}
