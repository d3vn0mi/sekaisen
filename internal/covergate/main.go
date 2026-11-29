// Command covergate fails when too few of the Go lines a change adds or
// edits are covered by tests. It reads a unified diff with no context
// (git diff -U0) on standard input and a coverage profile (go test
// -coverprofile), and counts only changed lines that lie in a statement
// block, in files that are neither tests nor generated. A profile gives
// blocks of lines, not the statements on each line, so a blank line or a
// line holding only a // comment is left out by reading the source; a line
// inside a /* */ comment still counts.
//
//	git diff -U0 origin/main...HEAD -- '*.go' | go run ./internal/covergate -profile cover.out -min 80
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func main() {
	profile := flag.String("profile", "cover.out", "coverage profile from go test -coverprofile")
	minimum := flag.Float64("min", 80, "lowest percentage of changed statement lines that must be covered")
	flag.Parse()
	if err := run(os.Stdin, os.Stdout, *profile, *minimum); err != nil {
		fmt.Fprintln(os.Stderr, "covergate:", err)
		os.Exit(1)
	}
}

func run(diff io.Reader, out io.Writer, profilePath string, minimum float64) error {
	module, err := modulePath("go.mod")
	if err != nil {
		return err
	}
	changed, err := changedLines(diff)
	if err != nil {
		return err
	}
	for file, lines := range changed {
		source, skip, err := readSource(file)
		if err != nil {
			return err
		}
		if skip {
			delete(changed, file)
			continue
		}
		changed[file] = slices.DeleteFunc(lines, func(n int) bool { return n > len(source) || isBlankOrComment(source[n-1]) })
	}
	f, err := os.Open(profilePath) //nolint:gosec // the profile the caller names
	if err != nil {
		return err
	}
	defer func() {
		// Only read from; closing it cannot lose data.
		_ = f.Close()
	}()
	blocks, err := profileBlocks(f, module)
	if err != nil {
		return err
	}
	r := measure(changed, blocks)
	var report strings.Builder
	for _, line := range r.uncovered {
		fmt.Fprintln(&report, "not covered:", line)
	}
	var verdict error
	if r.measured == 0 {
		report.WriteString("no changed statement lines\n")
	} else {
		pct := 100 * float64(r.covered) / float64(r.measured)
		fmt.Fprintf(&report, "changed statement lines covered: %d of %d (%.1f%%), minimum %.0f%%\n", r.covered, r.measured, pct, minimum)
		if pct < minimum {
			verdict = fmt.Errorf("%.1f%% of changed statement lines covered, below %.0f%%", pct, minimum)
		}
	}
	if _, err := io.WriteString(out, report.String()); err != nil {
		return err
	}
	return verdict
}

// modulePath reads the module path from a go.mod file.
func modulePath(goMod string) (string, error) {
	b, err := os.ReadFile(goMod) //nolint:gosec // the module's own go.mod
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(b)) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`), nil
		}
	}
	return "", errors.New("go.mod names no module")
}

var hunkHeader = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// maxLine bounds the line numbers the gate reads, so a corrupt diff or
// profile cannot ask it to walk billions of lines.
const maxLine = 1 << 24

// lineNumber reads a line number or count of at most maxLine.
func lineNumber(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, err
	}
	if n > maxLine {
		return 0, fmt.Errorf("%d is over %d", n, maxLine)
	}
	return n, nil
}

// changedLines reads a unified diff and returns, for each Go file it
// changes, the lines of the new version that the diff adds.
func changedLines(diff io.Reader) (map[string][]int, error) {
	changed := map[string][]int{}
	file := ""
	sc := bufio.NewScanner(diff)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<24)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "+++ "):
			file = ""
			name := strings.TrimPrefix(line, "+++ ")
			if strings.HasPrefix(name, `"`) {
				// git quotes a path with unusual characters.
				unquoted, err := strconv.Unquote(name)
				if err != nil {
					return nil, fmt.Errorf("unreadable file name in %q: %w", line, err)
				}
				name = unquoted
			}
			if rest, ok := strings.CutPrefix(name, "b/"); ok && strings.HasSuffix(rest, ".go") {
				file = rest
			}
		case file != "" && strings.HasPrefix(line, "@@"):
			m := hunkHeader.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("unreadable hunk header %q", line)
			}
			start, err := lineNumber(m[1])
			count := 1
			if err == nil && m[2] != "" {
				count, err = lineNumber(m[2])
			}
			if err != nil {
				return nil, fmt.Errorf("unreadable hunk header %q: %w", line, err)
			}
			for n := start; n < start+count; n++ {
				changed[file] = append(changed[file], n)
			}
		}
	}
	return changed, sc.Err()
}

var generatedHeader = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

// readSource returns the lines of file, and skip when the file is a test,
// is generated or is gone.
func readSource(file string) (lines []string, skip bool, err error) {
	if strings.HasSuffix(file, "_test.go") {
		return nil, true, nil
	}
	b, err := os.ReadFile(file) //nolint:gosec // a file of the repository the diff names
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	lines = strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	// The marker counts only before the package clause.
	for _, line := range lines {
		if strings.HasPrefix(line, "package ") {
			break
		}
		if generatedHeader.MatchString(line) {
			return nil, true, nil
		}
	}
	return lines, false, nil
}

// isBlankOrComment reports whether a source line holds no code: it is
// blank or only a // comment.
func isBlankOrComment(line string) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed == "" || strings.HasPrefix(trimmed, "//")
}

// block is one statement block of a coverage profile.
type block struct {
	start, end int // lines
	count      int
}

var profileLine = regexp.MustCompile(`^(.+\.go):(\d+)\.\d+,(\d+)\.\d+ \d+ (\d+)$`)

// profileBlocks reads a coverage profile and returns its blocks by file,
// with paths relative to the module root.
func profileBlocks(r io.Reader, module string) (map[string][]block, error) {
	blocks := map[string][]block{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "mode: ") || line == "" {
			continue
		}
		m := profileLine.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("unreadable profile line %q", line)
		}
		file := strings.TrimPrefix(m[1], module+"/")
		start, err := lineNumber(m[2])
		var end, count int
		if err == nil {
			end, err = lineNumber(m[3])
		}
		if err == nil {
			// A count is how often the block ran, not a line, so only
			// its form is checked.
			count, err = strconv.Atoi(m[4])
		}
		if err != nil {
			return nil, fmt.Errorf("unreadable profile line %q: %w", line, err)
		}
		blocks[file] = append(blocks[file], block{start: start, end: end, count: count})
	}
	return blocks, sc.Err()
}

type result struct {
	measured, covered int
	uncovered         []string // file:line
}

// measure counts the changed lines that lie in a statement block, and of
// those the ones that some block holding them ran. A profile written by
// several test binaries can hold a block more than once.
func measure(changed map[string][]int, blocks map[string][]block) result {
	var r result
	files := make([]string, 0, len(changed))
	for f := range changed {
		files = append(files, f)
	}
	slices.Sort(files)
	for _, file := range files {
		for _, line := range changed[file] {
			in, ran := false, false
			for _, b := range blocks[file] {
				if line >= b.start && line <= b.end {
					in = true
					ran = ran || b.count > 0
				}
			}
			if !in {
				continue
			}
			r.measured++
			if ran {
				r.covered++
			} else {
				r.uncovered = append(r.uncovered, fmt.Sprintf("%s:%d", file, line))
			}
		}
	}
	return r
}
