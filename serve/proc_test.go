package serve

import (
	"bytes"
	"context"
	"testing"
)

func TestRunProcStdoutCap(t *testing.T) {
	cmd := script(t, t.TempDir(), "head -c 71680 /dev/zero\n")
	res := runProc(context.Background(), cmd, nil, 64<<10)
	if res.err != nil {
		t.Fatalf("err %v, stderr %q", res.err, res.stderr)
	}
	if !res.overflow || len(res.stdout) != 64<<10 {
		t.Fatalf("overflow %v, %d bytes kept", res.overflow, len(res.stdout))
	}
}

func TestRunProcStdoutKept(t *testing.T) {
	cmd := script(t, t.TempDir(), "cat\n")
	res := runProc(context.Background(), cmd, []byte(`{"a":1}`), 64<<10)
	if res.err != nil || res.overflow || string(res.stdout) != `{"a":1}` {
		t.Fatalf("err %v, overflow %v, stdout %q", res.err, res.overflow, res.stdout)
	}
}

func TestRunProcStdoutDiscarded(t *testing.T) {
	cmd := script(t, t.TempDir(), "echo hello\n")
	res := runProc(context.Background(), cmd, nil, 0)
	if res.err != nil || res.overflow || len(res.stdout) != 0 {
		t.Fatalf("err %v, overflow %v, stdout %q", res.err, res.overflow, res.stdout)
	}
}

func TestRunProcIgnoresStdin(t *testing.T) {
	cmd := script(t, t.TempDir(), "exit 0\n")
	res := runProc(context.Background(), cmd, bytes.Repeat([]byte{'x'}, 1<<20), 64<<10)
	if res.err != nil {
		t.Fatalf("err %v", res.err)
	}
}
