package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServeBadConfig(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("nope: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{bad, filepath.Join(dir, "missing.yaml")} {
		code, out, errOut := runCmd("serve", "--config", path)
		if code != 1 || out != "" || !strings.HasPrefix(errOut, "sekaisen: serve: ") {
			t.Errorf("%s: got %d %q %q", path, code, out, errOut)
		}
	}
}

func TestServeHelp(t *testing.T) {
	code, out, _ := runCmd("serve", "--help")
	if code != 0 || out != "usage: sekaisen serve --config <file>\n" {
		t.Errorf("got %d %q", code, out)
	}
}

func TestMainUsageNamesTheCommands(t *testing.T) {
	_, out, _ := runCmd("--help")
	for _, line := range []string{
		"serve --config <file>",
		"pipelines --control <socket> [--json]",
		"start <pipeline> --control <socket> [--input key=value]... [--inputs-file <json>|-] [--actor <name>]",
		"runs --control <socket> [--status <s>[,<s>…]]… [--limit N] [--json]",
		"status <run_id> --control <socket> [--json] [--follow [--interval <duration>]]",
		"cancel <run_id> --control <socket> [--reason <text>] [--actor <name>]",
		"resolve <run_id> <outcome> --control <socket> [--note <text>] [--actor <name>]",
		"reload --control <socket> [--actor <name>]",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("usage lacks %q", line)
		}
	}
}
