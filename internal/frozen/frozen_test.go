package frozen

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// repoRoot is the repository root seen from this package's folder.
const repoRoot = "../.."

// manifestPath is the manifest of the frozen trees, from the repository root.
const manifestPath = "testdata/ts-golden.sha256"

// manifestSHA256 pins the manifest itself, so that a golden changes only together with its
// manifest line and this constant, in one diff.
const manifestSHA256 = "31aae6a21910b7e400fbff4402e75b565c88262933029724ca31430ce5d09626"

// frozenTrees are the folders the manifest covers, from the repository root.
var frozenTrees = []string{"testdata/ts-golden", "testdata/ts-golden-src"}

func TestManifestMatchesPinnedDigest(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(manifestPath)))
	if err != nil {
		t.Fatal(err)
	}
	if got := digest(b); got != manifestSHA256 {
		t.Fatalf("%s has SHA-256 %s, want %s", manifestPath, got, manifestSHA256)
	}
}

func TestFrozenTreesMatchManifest(t *testing.T) {
	for _, err := range check(repoRoot) {
		t.Error(err)
	}
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// check compares the frozen trees under root with the manifest under root and returns one error
// per path that differs, in path order.
func check(root string) []error {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(manifestPath))) //nolint:gosec // the manifest under the root the test names
	if err != nil {
		return []error{err}
	}
	want, errs := parseManifest(b)
	if len(errs) > 0 {
		return errs
	}
	got, errs := hashTrees(root)
	if len(errs) > 0 {
		return errs
	}
	return compare(want, got)
}

// parseManifest reads `<sha256>  <path>` lines, each ending in a newline, sorted by path as bytes.
func parseManifest(b []byte) (map[string]string, []error) {
	text := string(b)
	if text == "" {
		return nil, []error{fmt.Errorf("%s is empty", manifestPath)}
	}
	if !strings.HasSuffix(text, "\n") {
		return nil, []error{fmt.Errorf("%s does not end in a newline", manifestPath)}
	}
	want := map[string]string{}
	var errs []error
	prev := ""
	for i, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		sum, path, ok := strings.Cut(line, "  ")
		if !ok || !isDigest(sum) || path == "" {
			errs = append(errs, fmt.Errorf("%s:%d: malformed line %q", manifestPath, i+1, line))
			continue
		}
		if prev != "" && path <= prev {
			errs = append(errs, fmt.Errorf("%s:%d: %s is not sorted after %s", manifestPath, i+1, path, prev))
		}
		prev = path
		want[path] = sum
	}
	return want, errs
}

// isDigest reports whether s is a SHA-256 in lowercase hexadecimal, as sha256sum prints it.
func isDigest(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// hashTrees hashes every entry under the frozen trees, keyed by its slash path from root.
func hashTrees(root string) (map[string]string, []error) {
	got := map[string]string{}
	var errs []error
	for _, tree := range frozenTrees {
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(tree)), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			info, err := os.Lstat(p)
			if err != nil {
				return err
			}
			sum, err := hashEntry(p, info)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", rel, err))
				return nil
			}
			got[rel] = sum
			return nil
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	return got, errs
}

// hashEntry hashes a regular file by its bytes and a symbolic link by its target text, never by
// the file it points to.
func hashEntry(p string, info fs.FileInfo) (string, error) {
	mode := info.Mode()
	switch {
	case mode.IsRegular():
		b, err := os.ReadFile(p) //nolint:gosec // p is a path inside the frozen trees
		if err != nil {
			return "", err
		}
		return digest(b), nil
	case mode&fs.ModeSymlink != 0:
		target, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		return digest([]byte(target)), nil
	default:
		return "", fmt.Errorf("neither a regular file nor a symbolic link (mode %s)", mode)
	}
}

// compare returns one error per path whose entry and manifest line differ, in path order.
func compare(want, got map[string]string) []error {
	paths := make([]string, 0, len(want)+len(got))
	for p := range want {
		paths = append(paths, p)
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	var errs []error
	for _, p := range paths {
		w, inManifest := want[p]
		g, onDisk := got[p]
		switch {
		case !onDisk:
			errs = append(errs, fmt.Errorf("%s: in the manifest but not in the tree", p))
		case !inManifest:
			errs = append(errs, fmt.Errorf("%s: not in the manifest", p))
		case w != g:
			errs = append(errs, fmt.Errorf("%s: SHA-256 is %s, the manifest says %s", p, g, w))
		}
	}
	return errs
}

// copyFrozen copies both frozen trees and the manifest from the repository into a scratch root,
// symbolic links as links.
func copyFrozen(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	for _, tree := range frozenTrees {
		src := filepath.Join(repoRoot, filepath.FromSlash(tree))
		err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(repoRoot, p)
			if err != nil {
				return err
			}
			to := filepath.Join(dst, rel)
			switch {
			case d.IsDir():
				return os.MkdirAll(to, 0o750)
			case d.Type()&fs.ModeSymlink != 0:
				target, err := os.Readlink(p)
				if err != nil {
					return err
				}
				return os.Symlink(target, to) //nolint:gosec // a link in the test's own scratch folder, copied as a link
			default:
				b, err := os.ReadFile(p) //nolint:gosec // p is a path inside the frozen trees
				if err != nil {
					return err
				}
				return os.WriteFile(to, b, 0o600) //nolint:gosec // a file in the test's own scratch folder
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(manifestPath)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, filepath.FromSlash(manifestPath)), b, 0o600); err != nil { //nolint:gosec // a file in the test's own scratch folder
		t.Fatal(err)
	}
	return dst
}

// The link the mutations re-point, and the files they change, remove and add.
const (
	linkPath    = "testdata/ts-golden-src/briefs-escape/briefs/link.md"
	changedPath = "testdata/ts-golden/guards.json"
	removedPath = "testdata/ts-golden-src/briefs-escape/briefs/ok.md"
	addedPath   = "testdata/ts-golden/negative/added.json"
)

func TestCheckOnScratchCopy(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		mutate func(t *testing.T, root string)
	}{
		{"untouched", "", func(*testing.T, string) {}},
		{"one byte changed", changedPath, func(t *testing.T, root string) {
			p := filepath.Join(root, filepath.FromSlash(changedPath))
			b, err := os.ReadFile(p) //nolint:gosec // p is inside the test's scratch folder
			if err != nil {
				t.Fatal(err)
			}
			b[len(b)/2] ^= 0x01
			if err := os.WriteFile(p, b, 0o600); err != nil { //nolint:gosec // a file in the test's own scratch folder
				t.Fatal(err)
			}
		}},
		{"one file added", addedPath, func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(addedPath)), []byte("[]\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"one file removed", removedPath, func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, filepath.FromSlash(removedPath))); err != nil {
				t.Fatal(err)
			}
		}},
		{"link re-pointed", linkPath, func(t *testing.T, root string) {
			p := filepath.Join(root, filepath.FromSlash(linkPath))
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("ok.md", p); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := copyFrozen(t)
			tt.mutate(t, root)
			errs := check(root)
			if tt.path == "" {
				for _, err := range errs {
					t.Error(err)
				}
				return
			}
			if len(errs) != 1 {
				t.Fatalf("got %d errors, want 1 naming %s: %v", len(errs), tt.path, errs)
			}
			if !strings.HasPrefix(errs[0].Error(), tt.path+": ") {
				t.Fatalf("error %q does not name %s", errs[0], tt.path)
			}
		})
	}
}

func TestCheckReportsAnUnreadableManifest(t *testing.T) {
	if errs := check(t.TempDir()); len(errs) != 1 {
		t.Fatalf("got %v, want one error for the missing manifest", errs)
	}
}

func TestCheckReportsAMalformedManifest(t *testing.T) {
	root := copyFrozen(t)
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(manifestPath)), []byte("not a line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	errs := check(root)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "malformed line") {
		t.Fatalf("got %v, want one malformed-line error", errs)
	}
}

func TestCheckReportsAMissingTree(t *testing.T) {
	root := copyFrozen(t)
	if err := os.RemoveAll(filepath.Join(root, "testdata", "ts-golden-src")); err != nil {
		t.Fatal(err)
	}
	errs := check(root)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "ts-golden-src") {
		t.Fatalf("got %v, want one error naming the missing tree", errs)
	}
}

func TestParseManifest(t *testing.T) {
	a := strings.Repeat("a", 64)
	tests := []struct {
		name, text, wantErr string
		want                map[string]string
	}{
		{"sorted", a + "  x/a\n" + a + "  x/b\n", "", map[string]string{"x/a": a, "x/b": a}},
		{"bytes, not walk order", a + "  x/a-b\n" + a + "  x/a/b\n", "", map[string]string{"x/a-b": a, "x/a/b": a}},
		{"empty", "", "is empty", nil},
		{"no final newline", a + "  x/a", "does not end in a newline", nil},
		{"one space", a + " x/a\n", ":1: malformed line", nil},
		{"short digest", "abc  x/a\n", ":1: malformed line", nil},
		{"uppercase digest", strings.Repeat("A", 64) + "  x/a\n", ":1: malformed line", nil},
		{"no path", a + "  \n", ":1: malformed line", nil},
		{"unsorted", a + "  x/b\n" + a + "  x/a\n", ":2: x/a is not sorted after x/b", nil},
		{"duplicate", a + "  x/a\n" + a + "  x/a\n", ":2: x/a is not sorted after x/a", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, errs := parseManifest([]byte(tt.text))
			if tt.wantErr == "" {
				if len(errs) > 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				if len(got) != len(tt.want) {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
				for p, s := range tt.want {
					if got[p] != s {
						t.Fatalf("got %v, want %v", got, tt.want)
					}
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), tt.wantErr) {
				t.Fatalf("got %v, want one error containing %q", errs, tt.wantErr)
			}
		})
	}
}

// pipeInfo is a FileInfo for a named pipe, an entry that is neither a regular file nor a link.
type pipeInfo struct{}

func (pipeInfo) Name() string       { return "pipe" }
func (pipeInfo) Size() int64        { return 0 }
func (pipeInfo) Mode() fs.FileMode  { return fs.ModeNamedPipe | 0o600 }
func (pipeInfo) ModTime() time.Time { return time.Time{} }
func (pipeInfo) IsDir() bool        { return false }
func (pipeInfo) Sys() any           { return nil }

func TestHashEntryRefusesOtherFileTypes(t *testing.T) {
	_, err := hashEntry("pipe", pipeInfo{})
	if err == nil || !strings.Contains(err.Error(), "neither a regular file nor a symbolic link") {
		t.Fatalf("got %v, want a refusal", err)
	}
}

func TestHashEntryHashesALinkByItsTarget(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "link")
	if err := os.Symlink("missing-target", p); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := hashEntry(p, info)
	if err != nil {
		t.Fatal(err)
	}
	if want := digest([]byte("missing-target")); got != want {
		t.Fatalf("got %s, want %s, the digest of the target text", got, want)
	}
}
