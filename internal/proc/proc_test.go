package proc

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFilterEnv(t *testing.T) {
	env := []string{"A=1", "MY_KEY=2", "keyring=3", "B=4", "NOEQUALS", "API_TOKEN=5", "db_password=6", "SECRET=7"}
	if got := FilterEnv(env, nil); fmt.Sprint(got) != "[A=1 B=4 NOEQUALS]" {
		t.Errorf("FilterEnv(env, nil) = %v", got)
	}
	// keep names a variable exactly: the case counts.
	if got := FilterEnv(env, []string{"API_TOKEN", "secret"}); fmt.Sprint(got) != "[A=1 B=4 NOEQUALS API_TOKEN=5]" {
		t.Errorf("FilterEnv(env, keep) = %v", got)
	}
}

func TestHeadWriter(t *testing.T) {
	w := &HeadWriter{Max: 5}
	for _, p := range []string{"ab", "cd", "efg"} {
		if n, err := w.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write(%q) = %d, %v; want %d, nil", p, n, err, len(p))
		}
	}
	if string(w.Buf) != "abcde" || !w.Over {
		t.Errorf("kept %q, over %v; want abcde, true", w.Buf, w.Over)
	}
	exact := &HeadWriter{Max: 4}
	_, _ = exact.Write([]byte("abcd")) // a HeadWriter never fails
	if string(exact.Buf) != "abcd" || exact.Over {
		t.Errorf("kept %q, over %v; want abcd, false", exact.Buf, exact.Over)
	}
	none := &HeadWriter{}
	_, _ = none.Write([]byte("x")) // a HeadWriter never fails
	if len(none.Buf) != 0 || !none.Over {
		t.Errorf("kept %q, over %v; want nothing, true", none.Buf, none.Over)
	}
}

func TestStderrLine(t *testing.T) {
	long := strings.Repeat("é", StderrLineMax) // two bytes each
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"\n  \n", ""},
		{"\n\nfirst\nsecond\n", "first"},
		{"  a\x1b[31mred\x07  \n", "a[31mred"},
		{long, strings.Repeat("é", StderrLineMax/2)},
	} {
		got := StderrLine([]byte(c.in))
		if got != c.want {
			t.Errorf("StderrLine(%q) = %q, want %q", c.in, got, c.want)
		}
		if len(got) > StderrLineMax || !utf8.ValidString(got) {
			t.Errorf("StderrLine(%q) = %q: over %d bytes or not UTF-8", c.in, got, StderrLineMax)
		}
	}
	odd := "a" + strings.Repeat("é", StderrLineMax) // the cut falls inside a rune
	if got := StderrLine([]byte(odd)); len(got) != StderrLineMax-1 || !utf8.ValidString(got) {
		t.Errorf("StderrLine(odd) is %d bytes, valid %v; want %d, true", len(got), utf8.ValidString(got), StderrLineMax-1)
	}
}
