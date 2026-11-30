package engine

import (
	"bytes"
	"errors"
	"io"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

func TestNew(t *testing.T) {
	st := memstore.New()
	h := fakeharness.New()
	defs := sourceOf{}
	secret := bytes.Repeat([]byte{7}, 32)
	for _, tc := range []struct {
		name string
		o    Options
		want string
	}{
		{"no store", Options{CompletionOnly: true}, "engine: Options.Store is required"},
		{"no harness", Options{Store: st, Definitions: defs}, "engine: Options.Harness is required unless CompletionOnly"},
		{"no definitions", Options{Store: st, Harness: h}, "engine: Options.Definitions is required unless CompletionOnly"},
		{"a negative tick", Options{Store: st, CompletionOnly: true, TickInterval: -1}, "engine: Options.TickInterval must not be negative (-1ns)"},
		{"a negative timeout", Options{Store: st, CompletionOnly: true, CallTimeout: -1}, "engine: Options.CallTimeout must not be negative (-1ns)"},
		{"a negative concurrency", Options{Store: st, CompletionOnly: true, Concurrency: -1}, "engine: Options.Concurrency must be a positive integer (-1)"},
		{"a short secret", Options{Store: st, Harness: h, Definitions: defs, TokenSecret: secret[:31]}, "engine: Options.TokenSecret must be at least 32 bytes (31)"},
		{"a short secret, completion only", Options{Store: st, CompletionOnly: true, TokenSecret: []byte{}}, "engine: Options.TokenSecret must be at least 32 bytes (0)"},
	} {
		if _, err := New(tc.o); err == nil || err.Error() != tc.want {
			t.Errorf("%s: New = %v, want %q", tc.name, err, tc.want)
		}
	}

	e, err := New(Options{Store: st, Harness: h, Definitions: defs})
	if err != nil {
		t.Fatal(err)
	}
	if e.tickInterval != 5*time.Second || e.callTimeout != 30*time.Second || e.concurrency != 4 ||
		e.registry == nil || e.clock != SystemClock() || len(e.secret) != 32 || bytes.Equal(e.secret, make([]byte, 32)) {
		t.Fatalf("defaults: %+v", e)
	}
	if id := e.newID("r"); !regexp.MustCompile(`^r_[0-9A-HJKMNP-TV-Z]{12}$`).MatchString(id) {
		t.Fatalf("a default id %q", id)
	}

	e, err = New(Options{Store: st, Harness: h, Definitions: defs, TokenSecret: secret, Concurrency: 1,
		NewID: func(p string) string { return p + "_x" }, TickInterval: time.Second, CallTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	secret[0] = 9
	if e.secret[0] != 7 || e.concurrency != 1 || e.newID("s") != "s_x" || e.tickInterval != time.Second || e.callTimeout != time.Minute {
		t.Fatalf("options: %+v", e)
	}
	if e := testEngine(t, st, func(o *Options) { o.TokenSecret = secret }); e.secret != nil || !e.completionOnly {
		t.Fatalf("a completion-only engine keeps a secret: %+v", e)
	}
}

type sourceOf map[string]*format.Loaded

func (s sourceOf) Current(id string) (*format.Loaded, bool) { l, ok := s[id]; return l, ok }

func TestRandomIDs(t *testing.T) {
	pattern := regexp.MustCompile(`^[rs]_[0-9A-HJKMNP-TV-Z]{12}$`)
	seen := map[string]bool{}
	for i := range 500 {
		id := randomID([]string{"r", "s"}[i%2])
		if !pattern.MatchString(id) || seen[id] {
			t.Fatalf("id %q (seen before: %v)", id, seen[id])
		}
		seen[id] = true
	}
}

func TestCallErrors(t *testing.T) {
	err := refuse(ErrUnknownRun, "unknown run %s", "r_1")
	if err.Error() != "unknown run r_1" || !errors.Is(err, ErrUnknownRun) || errors.Is(err, ErrInvalid) {
		t.Fatalf("refuse = %v", err)
	}
}

func TestReportToStderr(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	toStderr("a harness call failed", errors.New("boom"))
	toStderr("boom", errors.New("boom"))
	toStderr("a stage run was skipped", nil)
	os.Stderr = old
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	want := "sekaisen: a harness call failed: boom\nsekaisen: boom\nsekaisen: a stage run was skipped\n"
	if string(out) != want {
		t.Fatalf("stderr %q, want %q", out, want)
	}
}
