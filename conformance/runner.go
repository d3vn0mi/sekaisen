package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/simulate"
)

// settle ends every failure: the cases are the contract, so a difference is
// resolved in the format reference, not by editing the expected log.
const settle = "settle the difference in docs/format.md; never edit expected.jsonl to match the engine"

// runCase loads dir/pipeline.yaml, parses dir/script.yaml, simulates, and
// returns the log lines and the final status line, each as the JSON the
// contract describes. A pipeline with problems, a script with problems and a
// simulation that reports problems are errors.
func runCase(ctx context.Context, dir string) ([][]byte, error) {
	loaded, err := format.Load(filepath.Join(dir, "pipeline.yaml"))
	if err != nil {
		return nil, err
	}
	if len(loaded.Problems) > 0 {
		return nil, fmt.Errorf("pipeline.yaml has problems:\n%s", strings.Join(loaded.Problems, "\n"))
	}
	data, err := fs.ReadFile(os.DirFS(dir), "script.yaml")
	if err != nil {
		return nil, err
	}
	script, err := simulate.ParseScript(data, loaded.Def)
	if err != nil {
		return nil, fmt.Errorf("script.yaml: %w", err)
	}
	res, err := simulate.Simulate(ctx, loaded, script, simulate.Options{})
	if err != nil {
		return nil, err
	}
	if len(res.Problems) > 0 {
		return nil, fmt.Errorf("the simulation has problems:\n%s", strings.Join(res.Problems, "\n"))
	}
	out := make([][]byte, 0, len(res.Log)+1)
	for _, l := range res.Log {
		line, err := l.JSON()
		if err != nil {
			return nil, err
		}
		out = append(out, line)
	}
	// The simulation stops when the run has ended, so its virtual time is
	// the run's.
	last := format.NewObject()
	last.Set("status", string(res.Status))
	last.Set("elapsed_ms", res.Elapsed.Milliseconds())
	line, err := format.EncodeJSON(last)
	if err != nil {
		return nil, err
	}
	return append(out, line), nil
}

// expectedLines are the lines of an expected.jsonl that are not blank
// after trimming, as the reference's test reads them.
func expectedLines(data []byte) [][]byte {
	var out [][]byte
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) > 0 {
			out = append(out, line)
		}
	}
	return out
}

// firstDifference compares a case's whole log, line by line, and describes
// the first line that differs: the case, the line number, both lines and
// how they differ, ending with settle. Empty when every line agrees and the
// counts match.
func firstDifference(name string, got, want [][]byte) string {
	for i := range max(len(got), len(want)) {
		g, gok := lineAt(got, i)
		w, wok := lineAt(want, i)
		diff := fmt.Sprintf("the log has %d lines, expected.jsonl %d", len(got), len(want))
		if gok && wok {
			diff = sameLine(g, w)
		}
		if diff != "" {
			return fmt.Sprintf("case %s, line %d: %s\n  got:  %s\n  want: %s\n%s",
				name, i+1, diff, shown(g, gok), shown(w, wok), settle)
		}
	}
	return ""
}

// lineAt is lines[i], and whether there is one.
func lineAt(lines [][]byte, i int) ([]byte, bool) {
	if i < len(lines) {
		return lines[i], true
	}
	return nil, false
}

// shown is a line as a failure shows it.
func shown(line []byte, ok bool) string {
	if !ok {
		return "(no line)"
	}
	return string(line)
}

// sameLine reports how got differs from want: key names, key order, values
// (numbers by value, strings exactly), and nothing about whitespace between
// tokens. Empty when they agree.
func sameLine(got, want []byte) string {
	g, w := newWalker(got), newWalker(want)
	for {
		gt, gerr := g.next()
		wt, werr := w.next()
		if gerr != nil || werr != nil {
			switch {
			case !errors.Is(werr, io.EOF) && werr != nil:
				return "the expected line is not one JSON value: " + werr.Error()
			case !errors.Is(gerr, io.EOF) && gerr != nil:
				return "the line is not one JSON value: " + gerr.Error()
			}
			// Both read the same tokens up to here, so one value ending
			// means the other ended with it.
			return ""
		}
		if gt.key != wt.key || !reflect.DeepEqual(gt.tok, wt.tok) {
			return fmt.Sprintf("at %s: got %s, want %s", wt.where, describe(gt), describe(wt))
		}
	}
}

// token is one JSON token of a line, with where it sits in the line and
// whether it is an object key.
type token struct {
	tok   json.Token
	key   bool
	where string
}

func describe(t token) string {
	switch v := t.tok.(type) {
	case json.Delim:
		return strconv.Quote(v.String())
	case nil:
		return "null"
	case string:
		if t.key {
			return "key " + strconv.Quote(v)
		}
		return strconv.Quote(v)
	default:
		return fmt.Sprint(v)
	}
}

// frame is an object or array being walked.
type frame struct {
	object bool
	path   string
	key    string // the key whose value comes next, in an object
	wants  bool   // an object's next token is a key
	index  int    // keys seen, in an object; values seen, in an array
}

// walker reads a line's tokens one at a time, tracking where each sits.
type walker struct {
	dec   *json.Decoder
	stack []*frame
	done  bool
}

func newWalker(line []byte) *walker {
	return &walker{dec: json.NewDecoder(bytes.NewReader(line))}
}

// next returns the line's next token, io.EOF once its one value has been
// read and nothing follows, or the decoder's error for anything else,
// including a second value.
func (w *walker) next() (token, error) {
	t, err := w.dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) && !w.done {
			return token{}, io.ErrUnexpectedEOF
		}
		return token{}, err
	}
	if w.done {
		return token{}, errors.New("more than one value")
	}
	where := "line"
	if n := len(w.stack); n > 0 {
		top := w.stack[n-1]
		switch {
		case top.object && top.wants && t != json.Delim('}'):
			top.index++
			top.key, _ = t.(string)
			top.wants = false
			return token{tok: t, key: true, where: fmt.Sprintf("%s key %d", top.path, top.index)}, nil
		case top.object:
			where = top.path + "." + top.key
			top.wants = true
		default:
			where = fmt.Sprintf("%s[%d]", top.path, top.index)
			top.index++
		}
		if t == json.Delim('}') || t == json.Delim(']') {
			where = top.path + " end"
		}
	}
	switch t {
	case json.Delim('{'), json.Delim('['):
		w.stack = append(w.stack, &frame{object: t == json.Delim('{'), path: where, wants: true})
	case json.Delim('}'), json.Delim(']'):
		w.stack = w.stack[:len(w.stack)-1]
	}
	if len(w.stack) == 0 {
		w.done = true
	}
	return token{tok: t, where: where}, nil
}
