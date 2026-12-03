package openclaw

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// The credential files are the device identity, the device token and the
// gateway token. Each is read only when it is a regular file that neither
// the group nor others may read or write, and the two this package writes
// are written whole (a temporary file in the same folder, synced, then
// renamed) with mode 0600, so a crash leaves the old file or the new one.
// Errors name a file by its path and never quote what it holds.

// maxCredentialFile bounds what is read from a credential file.
const maxCredentialFile = 64 << 10

// identity is the device's Ed25519 key pair. The gateway knows the device
// by deviceID, the hex SHA-256 of the raw public key.
type identity struct {
	deviceID string
	public   ed25519.PublicKey
	private  ed25519.PrivateKey
}

// identityFile is the identity on disk. Keys are unpadded base64url: the
// raw 32-byte public key and the 32-byte private seed.
type identityFile struct {
	Version    int    `json:"version"`
	DeviceID   string `json:"deviceId"`
	PublicKey  string `json:"publicKey"`
	PrivateKey string `json:"privateKey"`
}

// tokenFile is the device token on disk, with the device it was issued to
// so a token is never sent for another identity.
type tokenFile struct {
	Version  int      `json:"version"`
	DeviceID string   `json:"deviceId"`
	Role     string   `json:"role"`
	Scopes   []string `json:"scopes"`
	Token    string   `json:"token"`
}

var b64 = base64.RawURLEncoding

func newIdentity(private ed25519.PrivateKey) *identity {
	public, _ := private.Public().(ed25519.PublicKey) // an ed25519.PrivateKey's public key is always an ed25519.PublicKey
	sum := sha256.Sum256(public)
	return &identity{deviceID: hex.EncodeToString(sum[:]), public: public, private: private}
}

// publicKey is the public key as the gateway takes it: raw, unpadded
// base64url.
func (id *identity) publicKey() string { return b64.EncodeToString(id.public) }

// sign signs payload and returns the signature as unpadded base64url.
func (id *identity) sign(payload string) string {
	return b64.EncodeToString(ed25519.Sign(id.private, []byte(payload)))
}

// loadOrCreateIdentity reads the identity at path, or creates one there
// when there is none. When two processes create one at once, both end up
// with the one written first.
func loadOrCreateIdentity(path string) (*identity, error) {
	id, err := loadIdentity(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return id, err
	}
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, fmt.Errorf("openclaw: create device identity: %w", err)
	}
	created := newIdentity(private)
	data, err := json.Marshal(identityFile{
		Version:    1,
		DeviceID:   created.deviceID,
		PublicKey:  created.publicKey(),
		PrivateKey: b64.EncodeToString(private.Seed()),
	})
	if err != nil {
		return nil, fmt.Errorf("openclaw: create device identity: %w", err)
	}
	err = writeCredential(path, data, false)
	if errors.Is(err, fs.ErrExist) {
		return loadIdentity(path)
	}
	if err != nil {
		return nil, fmt.Errorf("openclaw: create device identity %s: %w", path, err)
	}
	return created, nil
}

// loadIdentity reads the identity at path. The error wraps fs.ErrNotExist
// when there is no file.
func loadIdentity(path string) (*identity, error) {
	data, err := readCredential(path)
	if err != nil {
		return nil, err
	}
	var f identityFile
	if json.Unmarshal(data, &f) != nil || f.Version != 1 {
		return nil, fmt.Errorf("openclaw: device identity %s is not an identity this adapter wrote", path)
	}
	seed, err := b64.DecodeString(f.PrivateKey)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("openclaw: device identity %s holds no valid private key", path)
	}
	id := newIdentity(ed25519.NewKeyFromSeed(seed))
	if f.PublicKey != id.publicKey() || f.DeviceID != id.deviceID {
		return nil, fmt.Errorf("openclaw: device identity %s: its public key or device id does not match its private key", path)
	}
	return id, nil
}

// readDeviceToken returns the device token stored at path for deviceID,
// or "" when there is no file. A token issued to another device is an
// error: the identity changed and the device must be paired again.
func readDeviceToken(path, deviceID string) (string, error) {
	data, err := readCredential(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var f tokenFile
	if json.Unmarshal(data, &f) != nil || f.Version != 1 || f.Token == "" {
		return "", fmt.Errorf("openclaw: device token %s is not a token file this adapter wrote", path)
	}
	if f.DeviceID != deviceID {
		return "", fmt.Errorf("openclaw: device token %s was issued to another device identity; remove it to pair this one", path)
	}
	return f.Token, nil
}

// writeDeviceToken stores token for deviceID at path, replacing what is
// there.
func writeDeviceToken(path, deviceID, role string, scopes []string, token string) error {
	if scopes == nil {
		scopes = []string{}
	}
	data, err := json.Marshal(tokenFile{Version: 1, DeviceID: deviceID, Role: role, Scopes: scopes, Token: token})
	if err != nil {
		return fmt.Errorf("openclaw: store device token: %w", err)
	}
	if err := writeCredential(path, data, true); err != nil {
		return fmt.Errorf("openclaw: store device token %s: %w", path, err)
	}
	return nil
}

// readGatewayToken reads the gateway token at path. The file holds one
// line: the bare token, or NAME=value as an environment file has it, whose
// value is the token. NAME is a shell variable name. A line whose text
// after NAME= starts with "=" is a bare token ending in base64 padding,
// such as abc==; NAME= with nothing after it, a quoted value, whitespace
// anywhere and a second line are refused.
func readGatewayToken(path string) (string, error) {
	data, err := readCredential(path)
	if err != nil {
		return "", err
	}
	line := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	refuse := func(why string) (string, error) {
		return "", fmt.Errorf("openclaw: gateway token %s must hold one line, the bare token or NAME=token: %s", path, why)
	}
	switch {
	case line == "":
		return refuse("it is empty")
	case strings.ContainsAny(line, "\r\n"):
		return refuse("it has more than one line")
	case strings.IndexFunc(line, unicode.IsSpace) >= 0:
		return refuse("it holds whitespace")
	}
	name, value, found := strings.Cut(line, "=")
	if !found || !isEnvName(name) || strings.HasPrefix(value, "=") {
		return line, nil
	}
	switch {
	case value == "":
		return refuse("NAME= has no value")
	case strings.ContainsAny(value[:1], `"'`):
		return refuse("the value is quoted")
	}
	return value, nil
}

// isEnvName reports whether s is a shell variable name:
// [A-Za-z_][A-Za-z0-9_]*.
func isEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// readCredential reads a credential file after checking that it is a
// regular file only its owner may read or write. The error wraps
// fs.ErrNotExist when there is no file.
func readCredential(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("openclaw: %s does not exist: %w", path, fs.ErrNotExist)
		}
		return nil, fmt.Errorf("openclaw: read %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("openclaw: %s is not a regular file", path)
	}
	f, err := os.Open(path) //nolint:gosec // the path is the host's own credential file, named in its options
	if err != nil {
		return nil, fmt.Errorf("openclaw: read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }() // a read-only file: closing cannot lose data
	info, err = f.Stat()
	if err != nil {
		return nil, fmt.Errorf("openclaw: read %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("openclaw: %s is not a regular file", path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("openclaw: %s is open to group or others (mode %04o); it must be 0600", path, perm)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxCredentialFile+1))
	if err != nil {
		return nil, fmt.Errorf("openclaw: read %s: %w", path, err)
	}
	if len(data) > maxCredentialFile {
		return nil, fmt.Errorf("openclaw: %s is larger than %d bytes", path, maxCredentialFile)
	}
	return bytes.Clone(data), nil
}

// writeCredential writes data to path with mode 0600: to a temporary file
// in the same folder, synced, then moved into place, and the folder synced.
// With replace false an existing file is kept and the error wraps
// fs.ErrExist.
func writeCredential(path string, data []byte, replace bool) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()        // already failed; the error reported is the first one
			_ = os.Remove(tmpName) // best effort: the temporary file is not the credential
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if replace {
		err = os.Rename(tmpName, path)
	} else {
		// A hard link never replaces an existing file, so a concurrent
		// creator keeps its identity.
		err = os.Link(tmpName, path)
		if err == nil {
			err = os.Remove(tmpName)
		}
	}
	if err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // the folder of the host's own credential file
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		_ = d.Close() // the sync error is the one reported
		return err
	}
	return d.Close()
}
