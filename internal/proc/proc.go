// Package proc holds what serve's commands and the command harness share
// about running an operator's program: the environment it gets, the head of
// its output, and the line of its stderr an error quotes.
package proc

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// StderrLineMax is the most of a stderr line StderrLine returns, in bytes.
const StderrLineMax = 200

// FilterEnv is env without the variables whose name holds TOKEN, SECRET,
// PASSWORD or KEY, in any case, except those keep names exactly.
func FilterEnv(env, keep []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		secret := strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") ||
			strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "KEY")
		if secret && !slices.Contains(keep, name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// HeadWriter keeps the first Max bytes written to it and discards the rest,
// so the process writing never blocks on a full pipe. Buf is what it kept;
// Over reports that some bytes were discarded.
type HeadWriter struct {
	Max  int
	Buf  []byte
	Over bool
}

func (w *HeadWriter) Write(p []byte) (int, error) {
	room := w.Max - len(w.Buf)
	if room > 0 {
		w.Buf = append(w.Buf, p[:min(room, len(p))]...)
	}
	if len(p) > max(room, 0) {
		w.Over = true
	}
	return len(p), nil
}

// StderrLine is the first line of stderr that is not blank, without control
// characters, at most StderrLineMax bytes of valid UTF-8.
func StderrLine(stderr []byte) string {
	var line string
	for l := range strings.Lines(string(stderr)) {
		if strings.TrimSpace(l) != "" {
			line = l
			break
		}
	}
	line = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, line)
	if len(line) > StderrLineMax {
		line = line[:StderrLineMax]
		for !utf8.ValidString(line) {
			line = line[:len(line)-1]
		}
	}
	return strings.TrimSpace(line)
}
