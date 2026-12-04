package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"strconv"
	"strings"

	"github.com/d3vn0mi/sekaisen/checks"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
)

const checkUsage = "sekaisen check <file...> [--json]"

// checkRow is one line of check's report: a finding and the file it is
// about.
type checkRow struct {
	file string
	diag.Finding
}

// Check loads each file and runs the checks over it, with no host: a check,
// action or fact the definition names is unknown to it, so it only warns. A
// file that cannot be read is a row of its own and the other files are still
// checked. It prints one line per finding and a count, or with --json the
// rows as a JSON array, and exits 1 when any row is an error.
func Check(ctx context.Context, args []string, std IO) int {
	c := command{usage: checkUsage, std: std}
	p, code, done := c.parse(args, optionSet{"json": boolOption, "help": boolOption})
	if done {
		return code
	}
	if len(p.positionals) == 0 {
		return c.usageError("")
	}
	var rows []checkRow
	for _, file := range p.positionals {
		l, err := format.Load(file)
		if err != nil {
			rows = append(rows, checkRow{file, diag.Finding{Check: "load", Severity: diag.Error, Message: readError(file, err)}})
			continue
		}
		findings, err := checks.Run(ctx, l, checks.Options{UnregisteredAs: diag.Warning})
		if err != nil {
			return emit(std.Err, file+": error check "+err.Error()+"\n", 1)
		}
		for _, f := range findings {
			rows = append(rows, checkRow{file, f})
		}
	}
	errs, warnings := 0, 0
	for _, r := range rows {
		switch r.Severity {
		case diag.Error:
			errs++
		case diag.Warning:
			warnings++
		}
	}
	code = 0
	if errs > 0 {
		code = 1
	}
	if p.flag("json") {
		out, err := checkJSON(rows)
		if err != nil {
			return emit(std.Err, "check: "+err.Error()+"\n", 1)
		}
		return emit(std.Out, out, code)
	}
	var b strings.Builder
	for _, r := range rows {
		where := ""
		if r.Stage != "" {
			where = " [" + r.Stage + "]"
		}
		b.WriteString(r.file + ": " + string(r.Severity) + " " + r.Check + where + " " + r.Message + "\n")
	}
	b.WriteString("check: " + strconv.Itoa(errs) + " errors, " + strconv.Itoa(warnings) + " warnings\n")
	return emit(std.Out, b.String(), code)
}

// checkJSON writes the rows as JSON.stringify(rows, null, 2) does, each as
// {file, check, severity, stage?, message}, and a newline.
func checkJSON(rows []checkRow) (string, error) {
	list := make([]any, 0, len(rows))
	for _, r := range rows {
		o := format.NewObject()
		o.Set("file", r.file)
		o.Set("check", r.Check)
		o.Set("severity", string(r.Severity))
		if r.Stage != "" {
			o.Set("stage", r.Stage)
		}
		o.Set("message", r.Message)
		list = append(list, o)
	}
	return indentJSON(list)
}

// indentJSON writes v as JSON.stringify(v, null, 2) does, and a newline.
func indentJSON(v any) (string, error) {
	raw, err := format.EncodeJSON(v)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	if err := json.Indent(&b, raw, "", "  "); err != nil {
		return "", err
	}
	b.WriteByte('\n')
	return b.String(), nil
}

// readError is the text of an error from reading file, naming the file as
// the caller gave it: the loader opens the absolute path.
func readError(file string, err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Op + " " + file + ": " + pe.Err.Error()
	}
	return err.Error()
}
