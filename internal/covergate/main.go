// Command covergate fails when too few of the Go lines a change adds or
// edits are covered by tests. It reads a unified diff with no context
// (git diff -U0) on standard input and a coverage profile (go test
// -coverprofile), and counts only changed lines that hold a statement, in
// files that are neither tests nor generated.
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
	for file := range changed {
		if skip, err := excluded(file); err != nil {
			return err
		} else if skip {
			delete(changed, file)
		}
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
			if name, ok := strings.CutPrefix(line, "+++ b/"); ok && strings.HasSuffix(name, ".go") {
				file = name
			}
		case file != "" && strings.HasPrefix(line, "@@"):
			m := hunkHeader.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("unreadable hunk header %q", line)
			}
			start, _ := strconv.Atoi(m[1])
			count := 1
			if m[2] != "" {
				count, _ = strconv.Atoi(m[2])
			}
			for n := start; n < start+count; n++ {
				changed[file] = append(changed[file], n)
			}
		}
	}
	return changed, sc.Err()
}

var generatedHeader = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

// excluded reports whether file is a test or generated, or is gone.
func excluded(file string) (bool, error) {
	if strings.HasSuffix(file, "_test.go") {
		return true, nil
	}
	b, err := os.ReadFile(file) //nolint:gosec // a file of the repository the diff names
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// The marker counts only before the package clause.
	for line := range strings.Lines(string(b)) {
		if strings.HasPrefix(line, "package ") {
			break
		}
		if generatedHeader.MatchString(strings.TrimRight(line, "\r\n")) {
			return true, nil
		}
	}
	return false, nil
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
		start, _ := strconv.Atoi(m[2])
		end, _ := strconv.Atoi(m[3])
		count, _ := strconv.Atoi(m[4])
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
