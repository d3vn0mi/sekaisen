package pgstore

import (
	"runtime/debug"
	"strings"
	"testing"
	"testing/fstest"
)

func TestCheckVersionNum(t *testing.T) {
	for _, tc := range []struct {
		num string
		ok  bool
	}{
		{"140020", false},
		{"149999", false},
		{"150000", true},
		{"150020", true},
		{"160004", true},
		{"190000", true},
		{"", false},
		{"15", false},
		{"fifteen", false},
	} {
		err := checkVersionNum(tc.num)
		if (err == nil) != tc.ok {
			t.Errorf("checkVersionNum(%q) = %v, want ok=%v", tc.num, err, tc.ok)
		}
	}
}

func TestLoadMigrations(t *testing.T) {
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) == 0 || ms[0].version != 1 {
		t.Fatalf("migrations = %v", ms)
	}
	if got := ms[0].render(`weird"name`); !strings.Contains(got, `"weird""name".meta`) || strings.Contains(got, "{{schema}}") {
		t.Fatalf("render did not quote the schema:\n%.200s", got)
	}
}

func TestParseMigrationsRefusesBadFiles(t *testing.T) {
	for name, files := range map[string]fstest.MapFS{
		"no number":   {"migrations/init.sql": {Data: []byte("x")}},
		"zero":        {"migrations/0000_a.sql": {Data: []byte("x")}},
		"not sql":     {"migrations/0001_a.txt": {Data: []byte("x")}},
		"gap":         {"migrations/0001_a.sql": {Data: []byte("x")}, "migrations/0003_b.sql": {Data: []byte("x")}},
		"starts at 2": {"migrations/0002_a.sql": {Data: []byte("x")}},
	} {
		if _, err := parseMigrations(files); err == nil {
			t.Errorf("%s: parseMigrations succeeded", name)
		}
	}
	if _, err := parseMigrations(fstest.MapFS{}); err == nil {
		t.Error("a missing migrations folder was accepted")
	}
	ms, err := parseMigrations(fstest.MapFS{
		"migrations/0002_b.sql": {Data: []byte("b")},
		"migrations/0001_a.sql": {Data: []byte("a")},
	})
	if err != nil || len(ms) != 2 || ms[0].sql != "a" || ms[1].sql != "b" {
		t.Fatalf("parseMigrations = %v, %v", ms, err)
	}
}

func TestVersionFrom(t *testing.T) {
	const mod = "github.com/d3vn0mi/sekaisen"
	for name, tc := range map[string]struct {
		info *debug.BuildInfo
		want string
	}{
		"no build info":    {nil, "devel"},
		"main module":      {&debug.BuildInfo{Main: debug.Module{Path: mod, Version: "v1.2.3"}}, "v1.2.3"},
		"main in dev":      {&debug.BuildInfo{Main: debug.Module{Path: mod, Version: "(devel)"}}, "devel"},
		"another main":     {&debug.BuildInfo{Main: debug.Module{Path: "example.com/host", Version: "v9"}}, "devel"},
		"as a dependency":  {&debug.BuildInfo{Main: debug.Module{Path: "example.com/host"}, Deps: []*debug.Module{{Path: "x/y", Version: "v1"}, {Path: mod, Version: "v0.4.0"}}}, "v0.4.0"},
		"dependency empty": {&debug.BuildInfo{Deps: []*debug.Module{{Path: mod}}}, "devel"},
	} {
		if got := versionFrom(tc.info); got != tc.want {
			t.Errorf("%s: versionFrom = %q, want %q", name, got, tc.want)
		}
	}
	if engineVersion() == "" {
		t.Error("engineVersion is empty")
	}
}
