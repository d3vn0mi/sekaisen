package openclaw_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter/openclaw"
	"github.com/d3vn0mi/sekaisen/adapter/openclaw/internal/liveprobe/probe"
)

// syncBuf is a buffer the probe writes while the test reads.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestLiveProbeAgainstTheFake: the probe pairs a new device, which waits for
// approval; once approved it reads the session list, the ledger and the
// description, and sends nothing else.
func TestLiveProbeAgainstTheFake(t *testing.T) {
	l := openclaw.NewFakeLedger(t)
	l.SetAutoApprove(false)
	const key = "agent:drafter:pipe-r_secret"
	l.Add("r_1", key, "drafter", "succeeded")
	l.SetSession(key, map[string]any{"key": key, "modelProvider": "claude-cli", "model": "opus"})
	dir := t.TempDir()
	token := filepath.Join(dir, "gateway-token")
	if err := os.WriteFile(token, []byte(l.SharedToken()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := &syncBuf{}
	result := make(chan bool, 1)
	go func() {
		result <- probe.Run(context.Background(), probe.Config{
			URL: l.URL(), TokenFile: token, StateDir: filepath.Join(dir, "state"),
			Timeout: 20 * time.Second, Retry: 30 * time.Millisecond,
		}, out)
	}()
	pending := regexp.MustCompile(`PENDING pairing: device ([0-9a-f]{64}) waits for approval; on the gateway host run: openclaw devices approve (req-\d+)\n`)
	var m []string
	for deadline := time.Now().Add(10 * time.Second); m == nil; {
		if m = pending.FindStringSubmatch(out.String()); m == nil {
			if time.Now().After(deadline) {
				t.Fatalf("no pairing request announced:\n%s", out.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	l.Approve(m[1]) // what the owner's `openclaw devices approve` does
	select {
	case ok := <-result:
		if !ok {
			t.Fatalf("the probe failed:\n%s", out.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("the probe did not finish:\n%s", out.String())
	}
	text := out.String()
	for _, want := range []string{
		"PASS connect: protocol 4 accepted; scopes operator.read operator.write; server version 2026.9.2",
		"PASS sessions.list: 1 sessions; chose agent:drafter:…",
		"PASS tasks.list: 1 rows; fields ",
		"PASS sessions.describe: fields key,model,modelProvider; modelProvider set: true; activeModelProvider set: false; model set: true; activeModel set: false",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	// The run says what it left behind, once, and names the device it paired.
	closing := regexp.MustCompile("(?m)^DONE: this probe left device " + m[1] + " on the gateway .* in " + regexp.QuoteMeta(filepath.Join(dir, "state")) + "\\. When finished, run `openclaw devices remove " + m[1] + "` on the gateway host and delete that folder\\.$")
	if n := len(closing.FindAllString(text, -1)); n != 1 || !strings.HasSuffix(strings.TrimSpace(text), "folder.") {
		t.Errorf("the closing line (%d of it):\n%s", n, text)
	}
	for _, leak := range []string{l.SharedToken(), "pipe-r_secret", "claude-cli", "opus"} {
		if strings.Contains(text, leak) {
			t.Errorf("the output leaks %q:\n%s", leak, text)
		}
	}
	got := l.Methods()
	slices.Sort(got)
	if want := []string{"sessions.describe", "sessions.list", "tasks.list"}; !slices.Equal(got, want) {
		t.Errorf("the gateway received %v, want %v", got, want)
	}
	for _, f := range []string{"identity.json", "device-token.json"} {
		if fi, err := os.Stat(filepath.Join(dir, "state", f)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, fi, err)
		}
	}
}

// A probe that fails while its pairing still waits for approval has left a
// pending device too, and says so.
func TestLiveProbePendingPairingIsCleanedUpToo(t *testing.T) {
	l := openclaw.NewFakeLedger(t)
	l.SetAutoApprove(false)
	dir := t.TempDir()
	token := filepath.Join(dir, "gateway-token")
	if err := os.WriteFile(token, []byte(l.SharedToken()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := &syncBuf{}
	ok := probe.Run(context.Background(), probe.Config{
		URL: l.URL(), TokenFile: token, StateDir: filepath.Join(dir, "state"),
		Timeout: 600 * time.Millisecond, Retry: 30 * time.Millisecond,
	}, out)
	text := out.String()
	if ok || !strings.Contains(text, "PENDING pairing") || !strings.Contains(text, "FAIL connect: no handshake") ||
		!strings.Contains(text, "DONE: this probe left device ") || !strings.Contains(text, "`openclaw devices remove ") {
		t.Fatalf("ok=%v:\n%s", ok, text)
	}
}
