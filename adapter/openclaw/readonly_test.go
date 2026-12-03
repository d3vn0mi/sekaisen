package openclaw_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter/openclaw"
)

// started runs an adapter against the fake and waits for its handshake.
func started(t *testing.T, l *openclaw.FakeLedger) *openclaw.Adapter {
	t.Helper()
	dir := t.TempDir()
	token := filepath.Join(dir, "gateway-token")
	if err := os.WriteFile(token, []byte(l.SharedToken()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := openclaw.New(openclaw.Options{
		URL: l.URL(), Identity: filepath.Join(dir, "id.json"), DeviceToken: filepath.Join(dir, "dt.json"),
		BootstrapToken: token, Backoff: 20 * time.Millisecond, RequestTimeout: time.Second,
		OnError: func(string, error) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done }) //nolint:errcheck // Run returns nil when its context ends
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := a.Hello(); ok {
			return a
		}
		if time.Now().After(deadline) {
			t.Fatal("no handshake")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReadCallSendsOnlyReadMethods(t *testing.T) {
	l := openclaw.NewFakeLedger(t)
	l.SetSession("agent:drafter:chat", map[string]any{"key": "agent:drafter:chat"})
	a := started(t, l)
	ctx := context.Background()
	for _, m := range []string{"agent", "agent.wait", "sessions.abort", "sessions.send", "chat.send", "tasks.cancel", "tasks.get"} {
		if _, err := a.ReadCall(ctx, m, map[string]any{}); err == nil || !strings.Contains(err.Error(), "not a read-only method") {
			t.Errorf("%s: %v", m, err)
		}
	}
	for m, params := range map[string]any{
		"sessions.list":     map[string]any{"limit": 5},
		"tasks.list":        map[string]any{"sessionKey": "agent:drafter:chat"},
		"sessions.describe": map[string]any{"key": "agent:drafter:chat"},
	} {
		if _, err := a.ReadCall(ctx, m, params); err != nil {
			t.Errorf("%s: %v", m, err)
		}
	}
	got := l.Methods()
	slices.Sort(got)
	if want := []string{"sessions.describe", "sessions.list", "tasks.list"}; !slices.Equal(got, want) {
		t.Errorf("the gateway received %v, want %v", got, want)
	}
	if got, want := openclaw.ReadMethods(), []string{"sessions.list", "tasks.list", "sessions.describe"}; !slices.Equal(got, want) {
		t.Errorf("ReadMethods = %v", got)
	}
}

func TestHelloAndDeviceID(t *testing.T) {
	l := openclaw.NewFakeLedger(t)
	a := started(t, l)
	h, ok := a.Hello()
	if !ok || h.Protocol != 4 || h.ServerVersion != "2026.9.2" || !slices.Equal(h.Scopes, []string{"operator.read", "operator.write"}) {
		t.Errorf("Hello = %+v %v", h, ok)
	}
	id, err := a.DeviceID()
	if err != nil || len(id) != 64 {
		t.Errorf("DeviceID = %q %v", id, err)
	}
	a2, _ := openclaw.New(openclaw.Options{URL: l.URL(), Identity: filepath.Join(t.TempDir(), "i.json"), DeviceToken: "d"})
	if _, ok := a2.Hello(); ok {
		t.Error("Hello before any connection")
	}
	if _, err := a2.DeviceID(); err != nil {
		t.Error(err)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	a3, _ := openclaw.New(openclaw.Options{URL: l.URL(), Identity: bad, DeviceToken: "d"})
	if _, err := a3.DeviceID(); err == nil {
		t.Error("DeviceID read a broken identity")
	}
	if _, err := openclaw.New(openclaw.Options{URL: l.URL(), Identity: "i", DeviceToken: "d", Backoff: -1}); err == nil {
		t.Error("a negative Backoff was accepted")
	}
}
