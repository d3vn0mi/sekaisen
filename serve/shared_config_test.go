package serve

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// sharedEnv is a cfgEnv with a shared socket folder of the test user's own
// primary group, mode 0750, and that group's name.
type sharedEnv struct {
	cfgEnv
	sharedDir, shared, group string
}

func newSharedEnv(t *testing.T) sharedEnv {
	t.Helper()
	e := sharedEnv{cfgEnv: newCfgEnv(t)}
	e.sharedDir = filepath.Join(e.dir, "shared")
	e.shared = filepath.Join(e.sharedDir, "shared.sock")
	if err := os.Mkdir(e.sharedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	// Mkdir applies the umask; set the mode the folder must have.
	if err := os.Chmod(e.sharedDir, 0o750); err != nil { //nolint:gosec // the shared socket's folder must be 0750
		t.Fatal(err)
	}
	g, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Fatal(err)
	}
	e.group = g.Name
	return e
}

// withShared is the minimal file with a control.shared section.
func (e sharedEnv) withShared(section string) string {
	return strings.Replace(e.minimal(), "  socket: "+e.socket+"\n", "  socket: "+e.socket+"\n"+section, 1)
}

func (e sharedEnv) section(calls string) string {
	return "  shared:\n    socket: " + e.shared + "\n    group: " + e.group + "\n    calls: " + calls + "\n"
}

func TestConfigShared(t *testing.T) {
	e := newSharedEnv(t)
	c, err := load(t, e.withShared(e.section("[read, complete, progress, gate, answer, cancel]")), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := c.Control.Shared
	if s == nil || s.Socket != e.shared || s.Group != e.group ||
		strings.Join(s.Calls, ",") != "read,complete,progress,gate,answer,cancel" {
		t.Fatalf("shared = %+v", s)
	}
	if s.GID != os.Getgid() {
		t.Errorf("gid = %d, want %d", s.GID, os.Getgid())
	}
	// Without the section nothing changes.
	c, err = load(t, e.minimal(), nil)
	if err != nil || c.Control.Shared != nil {
		t.Errorf("no section: %+v, %v", c.Control.Shared, err)
	}
	// Every call name is accepted.
	if _, err := load(t, e.withShared(e.section("[read, complete, progress, gate, answer, cancel, start, reload]")), nil); err != nil {
		t.Errorf("every call: %v", err)
	}
}

func TestConfigSharedRefused(t *testing.T) {
	e := newSharedEnv(t)
	sec := func(socket, group, calls string) string {
		return "  shared:\n    socket: " + socket + "\n    group: " + group + "\n    calls: " + calls + "\n"
	}
	all := "[read, gate]"
	cases := []struct{ name, section, want string }{
		{"relative socket", sec("shared/shared.sock", e.group, all), "control.shared.socket must be an absolute path"},
		{"same folder as control", sec(filepath.Join(e.socketDir, "shared.sock"), e.group, all), "control.shared.socket must be in another folder than control.socket"},
		{"no group", sec(e.shared, `""`, all), "control.shared.group is required"},
		{"unknown group", sec(e.shared, "no-such-group-for-sekaisen", all), `control.shared.group "no-such-group-for-sekaisen" does not exist`},
		{"no calls", sec(e.shared, e.group, "[]"), "control.shared.calls must name at least one call"},
		{"unknown call", sec(e.shared, e.group, "[read, resolve]"), `control.shared.calls: unknown call "resolve"`},
		{"call twice", sec(e.shared, e.group, "[read, gate, read]"), `control.shared.calls names "read" twice`},
		{"missing folder", sec(filepath.Join(e.dir, "absent", "shared.sock"), e.group, all), "control.shared.socket: the socket's folder does not exist"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(t, e.withShared(tc.section), nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestConfigSharedGroupNotJoined(t *testing.T) {
	e := newSharedEnv(t)
	restore := processGroups
	processGroups = func() ([]int, error) { return nil, nil }
	t.Cleanup(func() { processGroups = restore })
	restoreGid := processGid
	processGid = func() int { return -1 }
	t.Cleanup(func() { processGid = restoreGid })
	_, err := load(t, e.withShared(e.section("[read]")), nil)
	if err == nil || !strings.Contains(err.Error(), "serve's user is not a member of the group "+strconv.Quote(e.group)) {
		t.Errorf("err = %v", err)
	}

	processGroups = func() ([]int, error) { return nil, errors.New("no groups") }
	_, err = load(t, e.withShared(e.section("[read]")), nil)
	if err == nil || !strings.Contains(err.Error(), "the groups of serve's user cannot be read") {
		t.Errorf("unreadable groups: %v", err)
	}
}

func TestConfigSharedFolderRefused(t *testing.T) {
	for _, mode := range []os.FileMode{0o700, 0o755, 0o770, 0o751, 0o710} {
		e := newSharedEnv(t)
		if err := os.Chmod(e.sharedDir, mode); err != nil {
			t.Fatal(err)
		}
		_, err := load(t, e.withShared(e.section("[read]")), nil)
		if err == nil || !strings.Contains(err.Error(), "it must be 0750") {
			t.Errorf("folder at %04o: err = %v", mode, err)
		}
		if info, _ := os.Stat(e.sharedDir); info.Mode().Perm() != mode {
			t.Errorf("the folder was changed from %04o to %04o", mode, info.Mode().Perm())
		}
	}
	// a link is refused
	e := newSharedEnv(t)
	link := filepath.Join(e.dir, "sharedlink")
	if err := os.Symlink(e.sharedDir, link); err != nil {
		t.Fatal(err)
	}
	text := e.withShared(strings.Replace(e.section("[read]"), e.shared, filepath.Join(link, "shared.sock"), 1))
	if _, err := load(t, text, nil); err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Errorf("link: %v", err)
	}
	// a file is refused
	e = newSharedEnv(t)
	if err := os.Remove(e.sharedDir); err != nil {
		t.Fatal(err)
	}
	write(t, e.sharedDir, "x")
	if _, err := load(t, e.withShared(e.section("[read]")), nil); err == nil || !strings.Contains(err.Error(), "not a folder") {
		t.Errorf("file: %v", err)
	}
}

func TestSharedSocketDirChecks(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o750); err != nil { //nolint:gosec // the shared socket's folder must be 0750
		t.Fatal(err)
	}
	if msg := checkSharedSocketDir(dir, os.Geteuid(), os.Getgid()); msg != "" {
		t.Errorf("own folder: %s", msg)
	}
	if msg := checkSharedSocketDir(dir, os.Geteuid()+1, os.Getgid()); msg != "the socket's folder belongs to another user" {
		t.Errorf("other owner: %q", msg)
	}
	if msg := checkSharedSocketDir(dir, os.Geteuid(), os.Getgid()+1); !strings.Contains(msg, "the socket's folder has another group") {
		t.Errorf("other group: %q", msg)
	}
}
