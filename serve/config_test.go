package serve

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// cfgEnv is a scratch layout a configuration can point at.
type cfgEnv struct {
	dir                                  string
	secret, identity, device, bootstrap  string
	pipelines, socketDir, socket, notify string
}

func newCfgEnv(t *testing.T) cfgEnv {
	t.Helper()
	d := t.TempDir()
	e := cfgEnv{
		dir:       d,
		secret:    filepath.Join(d, "token-secret"),
		identity:  filepath.Join(d, "device.key"),
		device:    filepath.Join(d, "device.token"),
		bootstrap: filepath.Join(d, "gateway.token"),
		pipelines: filepath.Join(d, "pipelines"),
		socketDir: filepath.Join(d, "run"),
		notify:    "/usr/local/bin/pipeline-notify",
	}
	e.socket = filepath.Join(e.socketDir, "control.sock")
	write(t, e.secret, strings.Repeat("k", 40))
	write(t, e.bootstrap, "not-a-real-token")
	if err := os.MkdirAll(e.pipelines, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.socketDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return e
}

// full is the whole file, every key set.
func (e cfgEnv) full() string {
	return fmt.Sprintf(`store:
  dsn: "host=/run/postgresql dbname=pipelines user=pipelines_owner"
  schema: pipes
  harness: openclaw@demo-gateway
token_secret_file: %s
pipelines_dir: %s
gateway:
  url: ws://127.0.0.1:18789
  identity: %s
  device_token: %s
  bootstrap_token: %s
  agents: [planner, builder, verifier, operator]
  turn_cap: 90m
  completion_tool: stage_complete
  completion_progress_tool: stage_progress
  resettle_on_reconnect: true
scheduler:
  wip: { builder: 2, verifier: 3 }
control:
  socket: %s
notify:
  command: [%s, --quiet]
  timeout: 10s
hooks:
  checks:
    ci.green: { command: [/usr/local/bin/ci-green, --repo, main] }
  actions:
    demo.publish: { command: [/usr/local/bin/publish], timeout: 10s }
  facts:
    pr.merged: { command: [/usr/local/bin/pr-merged], timeout: 2s }
`, e.secret, e.pipelines, e.identity, e.device, e.bootstrap, e.socket, e.notify)
}

// minimal is the file with only the keys that have no default.
func (e cfgEnv) minimal() string {
	return fmt.Sprintf(`store:
  dsn: "host=/run/postgresql dbname=pipelines"
  harness: openclaw@demo-gateway
token_secret_file: %s
pipelines_dir: %s
gateway:
  url: ws://127.0.0.1:18789
  identity: %s
  device_token: %s
  bootstrap_token: %s
  agents: [planner]
control:
  socket: %s
`, e.secret, e.pipelines, e.identity, e.device, e.bootstrap, e.socket)
}

func load(t *testing.T, text string, env func(string) string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "serve.yaml")
	write(t, p, text)
	return LoadConfig(p, env)
}

func TestConfigEveryKey(t *testing.T) {
	e := newCfgEnv(t)
	c, err := load(t, e.full(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Store.DSN != "host=/run/postgresql dbname=pipelines user=pipelines_owner" || c.Store.Schema != "pipes" || c.Store.Harness != "openclaw@demo-gateway" {
		t.Errorf("store = %+v", c.Store)
	}
	if c.TokenSecretFile != e.secret || c.PipelinesDir != e.pipelines {
		t.Errorf("paths = %q, %q", c.TokenSecretFile, c.PipelinesDir)
	}
	g := c.Gateway
	if g.URL != "ws://127.0.0.1:18789" || g.Identity != e.identity || g.DeviceToken != e.device || g.BootstrapToken != e.bootstrap ||
		strings.Join(g.Agents, ",") != "planner,builder,verifier,operator" || g.TurnCap != 90*time.Minute ||
		g.CompletionTool != "stage_complete" || g.CompletionProgressTool != "stage_progress" || !g.ResettleOnReconnect {
		t.Errorf("gateway = %+v", g)
	}
	if c.Scheduler.WIP["builder"] != 2 || c.Scheduler.WIP["verifier"] != 3 || len(c.Scheduler.WIP) != 2 {
		t.Errorf("scheduler = %+v", c.Scheduler)
	}
	if c.Control.Socket != e.socket {
		t.Errorf("control = %+v", c.Control)
	}
	if c.Notify == nil || strings.Join(c.Notify.Command, " ") != e.notify+" --quiet" || c.Notify.Timeout != 10*time.Second {
		t.Errorf("notify = %+v", c.Notify)
	}
	h := c.Hooks
	if h == nil || len(h.Checks) != 1 || len(h.Actions) != 1 || len(h.Facts) != 1 ||
		strings.Join(h.Checks["ci.green"].Command, " ") != "/usr/local/bin/ci-green --repo main" || h.Checks["ci.green"].Timeout != 0 ||
		strings.Join(h.Actions["demo.publish"].Command, " ") != "/usr/local/bin/publish" || h.Actions["demo.publish"].Timeout != 10*time.Second ||
		strings.Join(h.Facts["pr.merged"].Command, " ") != "/usr/local/bin/pr-merged" || h.Facts["pr.merged"].Timeout != 2*time.Second {
		t.Errorf("hooks = %+v", h)
	}
}

func TestConfigHooksRefused(t *testing.T) {
	e := newCfgEnv(t)
	base := e.minimal()
	cases := []struct{ name, text, want string }{
		{"unknown key in a hook", base + "hooks:\n  checks:\n    a: { command: [/bin/true], retries: 2 }\n", "field retries not found"},
		{"unknown kind", base + "hooks:\n  probes:\n    a: { command: [/bin/true] }\n", "field probes not found"},
		{"no command", base + "hooks:\n  checks:\n    ci.green: { timeout: 5s }\n", "hooks.checks.ci.green.command must name a program"},
		{"empty program", base + "hooks:\n  facts:\n    f: { command: [\"\"] }\n", "hooks.facts.f.command must name a program"},
		{"relative program", base + "hooks:\n  actions:\n    demo.publish: { command: [publish.sh] }\n", "hooks.actions.demo.publish.command[0] must be an absolute path"},
		{"negative timeout", base + "hooks:\n  actions:\n    a: { command: [/bin/true], timeout: -1s }\n", "hooks.actions.a.timeout must not be negative and must be at most 28s"},
		{"timeout at the call timeout", base + "hooks:\n  checks:\n    a: { command: [/bin/true], timeout: 30s }\n", "hooks.checks.a.timeout must not be negative and must be at most 28s"},
		{"timeout past the margin", base + "hooks:\n  checks:\n    a: { command: [/bin/true], timeout: 28001ms }\n", "hooks.checks.a.timeout must not be negative and must be at most 28s"},
		{"timeout without a unit", base + "hooks:\n  facts:\n    a: { command: [/bin/true], timeout: 5 }\n", "into time.Duration"},
		{"empty name", base + "hooks:\n  checks:\n    \"\": { command: [/bin/true] }\n", "hooks.checks has an empty name or one with a control character"},
		{"control character in name", base + "hooks:\n  facts:\n    \"a\\tb\": { command: [/bin/true] }\n", "hooks.facts has an empty name or one with a control character"},
	}
	for _, c := range cases {
		if _, err := load(t, c.text, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	for _, timeout := range []string{"28s", "0s"} {
		c, err := load(t, base+"hooks:\n  checks:\n    a: { command: [/bin/true], timeout: "+timeout+" }\n", nil)
		if err != nil {
			t.Errorf("a timeout of %s: %v", timeout, err)
		} else if got := c.Hooks.Checks["a"].Timeout.String(); got != timeout {
			t.Errorf("a timeout of %s reads %s", timeout, got)
		}
	}
	// The problems come in a fixed order, the names sorted.
	text := base + "hooks:\n  checks:\n    b: { command: [b] }\n    a: { command: [a] }\n"
	for range 20 {
		_, err := load(t, text, nil)
		if err == nil || !strings.Contains(err.Error(), "hooks.checks.a.command[0] must be an absolute path; hooks.checks.b.command[0]") {
			t.Fatalf("err = %v", err)
		}
	}
}

func TestConfigJobs(t *testing.T) {
	e := newCfgEnv(t)
	dir := filepath.Join(t.TempDir(), "jobs")
	c, err := load(t, e.minimal()+`hooks:
  state_dir: `+dir+`
  jobs:
    deploy:
      start: { command: [/usr/local/bin/deploy-start, --env, prod], timeout: 20s }
      poll: { command: [/usr/local/bin/deploy-poll] }
      cancel: { command: [/usr/local/bin/deploy-cancel], timeout: 5s }
    backup:
      start: { command: [/usr/local/bin/backup-start] }
      poll: { command: [/usr/local/bin/backup-poll] }
`, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := c.Hooks
	d, b := h.Jobs["deploy"], h.Jobs["backup"]
	if h.StateDir != dir || len(h.Jobs) != 2 ||
		strings.Join(d.Start.Command, " ") != "/usr/local/bin/deploy-start --env prod" || d.Start.Timeout != 20*time.Second ||
		strings.Join(d.Poll.Command, " ") != "/usr/local/bin/deploy-poll" || d.Poll.Timeout != 0 ||
		d.Cancel == nil || strings.Join(d.Cancel.Command, " ") != "/usr/local/bin/deploy-cancel" || d.Cancel.Timeout != 5*time.Second ||
		strings.Join(b.Start.Command, " ") != "/usr/local/bin/backup-start" || b.Cancel != nil {
		t.Errorf("hooks = %+v", h)
	}
}

func TestConfigJobsRefused(t *testing.T) {
	e := newCfgEnv(t)
	base := e.minimal() + "hooks:\n  state_dir: /var/lib/sekaisen/jobs\n"
	job := func(name, body string) string { return base + "  jobs:\n    " + name + ":\n" + body }
	const ok = "      start: { command: [/bin/true] }\n      poll: { command: [/bin/true] }\n"
	cases := []struct{ name, text, want string }{
		{"no start", job("deploy", "      poll: { command: [/bin/true] }\n"), "hooks.jobs.deploy.start.command must name a program"},
		{"no poll", job("deploy", "      start: { command: [/bin/true] }\n"), "hooks.jobs.deploy.poll.command must name a program"},
		{"relative start", job("deploy", "      start: { command: [start.sh] }\n      poll: { command: [/bin/true] }\n"), "hooks.jobs.deploy.start.command[0] must be an absolute path"},
		{"relative cancel", job("deploy", ok+"      cancel: { command: [cancel.sh] }\n"), "hooks.jobs.deploy.cancel.command[0] must be an absolute path"},
		{"cancel without a command", job("deploy", ok+"      cancel: { timeout: 5s }\n"), "hooks.jobs.deploy.cancel.command must name a program"},
		{"poll timeout too long", job("deploy", "      start: { command: [/bin/true] }\n      poll: { command: [/bin/true], timeout: 29s }\n"), "hooks.jobs.deploy.poll.timeout must not be negative and must be at most 28s"},
		{"unknown step", job("deploy", ok+"      wait: { command: [/bin/true] }\n"), "field wait not found"},
		{"empty name", job(`""`, ok), "hooks.jobs has an empty name or one with a control character"},
		{"control character", job(`"a\tb"`, ok), "hooks.jobs has an empty name or one with a control character"},
		{"no state_dir", e.minimal() + "hooks:\n  jobs:\n    deploy:\n" + ok, "hooks.state_dir must be set when hooks.jobs is"},
		{"relative state_dir", e.minimal() + "hooks:\n  state_dir: jobs\n  jobs:\n    deploy:\n" + ok, "hooks.state_dir must be an absolute path"},
		{"clash with an action", job("deploy", ok) + "  actions:\n    deploy.start: { command: [/bin/true] }\n", "the action deploy.start is both hooks.actions.deploy.start and a name of hooks.jobs.deploy"},
		{"clash with a fact", job("deploy", ok) + "  facts:\n    deploy.done: { command: [/bin/true] }\n", "the fact deploy.done is both hooks.facts.deploy.done and a name of hooks.jobs.deploy"},
		{"clash with a check", job("deploy", ok) + "  checks:\n    deploy.result: { command: [/bin/true] }\n", "the check deploy.result is both hooks.checks.deploy.result and a name of hooks.jobs.deploy"},
		{"clash with jobs.cancel", job("deploy", ok+"      cancel: { command: [/bin/true] }\n") + "  actions:\n    jobs.cancel: { command: [/bin/true] }\n",
			"the action jobs.cancel is both hooks.actions.jobs.cancel and the action that cancels every job of a run"},
		// Two jobs derive the same name only through jobs.cancel.
		{"a job named jobs", job("jobs", ok+"      cancel: { command: [/bin/true] }\n"),
			"the action jobs.cancel is both a name of hooks.jobs.jobs and the action that cancels every job of a run"},
	}
	for _, c := range cases {
		if _, err := load(t, c.text, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	// A job named jobs without a cancel takes no name of the run-wide action.
	if _, err := load(t, job("jobs", ok), nil); err != nil {
		t.Errorf("job jobs without a cancel: %v", err)
	}
	// State without jobs is allowed and unused.
	if _, err := load(t, base, nil); err != nil {
		t.Errorf("state_dir without jobs: %v", err)
	}
}

func TestConfigDefaults(t *testing.T) {
	e := newCfgEnv(t)
	c, err := load(t, e.minimal(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Store.Schema != DefaultSchema {
		t.Errorf("schema = %q", c.Store.Schema)
	}
	g := c.Gateway
	if g.TurnCap != 0 || g.CompletionTool != "" || g.CompletionProgressTool != "" || g.ResettleOnReconnect {
		t.Errorf("gateway defaults = %+v", g)
	}
	if c.Scheduler.WIP != nil || c.Notify != nil {
		t.Errorf("scheduler %+v, notify %+v", c.Scheduler, c.Notify)
	}
	// a notify block without a timeout gets the default
	c, err = load(t, e.minimal()+"notify:\n  command: ["+e.notify+"]\n", nil)
	if err != nil || c.Notify.Timeout != DefaultNotifyTimeout {
		t.Errorf("notify = %+v, %v", c.Notify, err)
	}
}

func TestConfigAcceptsAbsentCredentialFilesAndSocketFolder(t *testing.T) {
	e := newCfgEnv(t)
	if err := os.Remove(e.bootstrap); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.socketDir); err != nil {
		t.Fatal(err)
	}
	if _, err := load(t, e.minimal(), nil); err != nil {
		t.Errorf("identity, device token, bootstrap token and socket folder may not exist yet: %v", err)
	}
}

func TestConfigAcceptsSQLiteStore(t *testing.T) {
	e := newCfgEnv(t)
	text := strings.Replace(e.minimal(), `"host=/run/postgresql dbname=pipelines"`, `"sqlite:/var/lib/sekaisen/s.db"`, 1)
	c, err := load(t, text, func(k string) string {
		if k == "PGPASSWORD" {
			return "unrelated"
		}
		return ""
	})
	if err != nil || c.Store.DSN != "sqlite:/var/lib/sekaisen/s.db" {
		t.Errorf("sqlite store: %+v, %v", c, err)
	}
}

func TestConfigRefusals(t *testing.T) {
	e := newCfgEnv(t)
	base := e.minimal()
	cases := []struct {
		name, text, want string
		env              func(string) string
	}{
		{"unknown key", base + "extra: 1\n", "extra", nil},
		{"unknown nested key", strings.Replace(base, "  agents: [planner]\n", "  agents: [planner]\n  agent: x\n", 1), "field agent not found", nil},
		{"two documents", base + "---\nstore: {}\n", "more than one document", nil},
		{"relative token secret", strings.Replace(base, "token_secret_file: "+e.secret, "token_secret_file: token-secret", 1), "token_secret_file must be an absolute path", nil},
		{"relative pipelines dir", strings.Replace(base, "pipelines_dir: "+e.pipelines, "pipelines_dir: pipelines", 1), "pipelines_dir must be an absolute path", nil},
		{"relative socket", strings.Replace(base, "socket: "+e.socket, "socket: run/control.sock", 1), "control.socket must be an absolute path", nil},
		{"relative identity", strings.Replace(base, "identity: "+e.identity, "identity: device.key", 1), "gateway.identity must be an absolute path", nil},
		{"relative notify command", base + "notify:\n  command: [notify.sh]\n", "notify.command[0] must be an absolute path", nil},
		{"password in dsn", strings.Replace(base, "dbname=pipelines", "dbname=pipelines password=hunter2", 1), "store.dsn carries a password", nil},
		{"url password in dsn", strings.Replace(base, `"host=/run/postgresql dbname=pipelines"`, `"postgres://owner:hunter2@db.example.test/pipelines"`, 1), "store.dsn carries a password", nil},
		{"sslpassword in dsn", strings.Replace(base, "dbname=pipelines", "dbname=pipelines sslpassword=hunter2", 1), "store.dsn carries a password", nil},
		{"unreadable dsn", strings.Replace(base, `"host=/run/postgresql dbname=pipelines"`, `"postgres://[bad"`, 1), "store.dsn cannot be read", nil},
		{"empty sqlite path", strings.Replace(base, `"host=/run/postgresql dbname=pipelines"`, `"sqlite:"`, 1), "store.dsn: sqlite store path must not be empty", nil},
		{"sqlite memory", strings.Replace(base, `"host=/run/postgresql dbname=pipelines"`, `"sqlite::memory:"`, 1), "does not support in-memory", nil},
		{"relative sqlite path", strings.Replace(base, `"host=/run/postgresql dbname=pipelines"`, `"sqlite:runs.db"`, 1), "a sqlite: path must be absolute", nil},
		{"default schema named with sqlite", strings.Replace(strings.Replace(base, `"host=/run/postgresql dbname=pipelines"`, `"sqlite:/var/lib/sekaisen/s.db"`, 1), "  harness:", "  schema: sekaisen\n  harness:", 1), "store.schema is PostgreSQL-only", nil},
		{"schema with sqlite", strings.Replace(strings.Replace(base, `"host=/run/postgresql dbname=pipelines"`, `"sqlite:/var/lib/sekaisen/s.db"`, 1), "  harness:", "  schema: pipes\n  harness:", 1), "store.schema is PostgreSQL-only", nil},
		{"PGPASSWORD", base, "PGPASSWORD is set", func(k string) string {
			if k == "PGPASSWORD" {
				return "hunter2"
			}
			return ""
		}},
		{"missing pipelines_dir key", strings.Replace(base, "pipelines_dir: "+e.pipelines+"\n", "", 1), "pipelines_dir is required", nil},
		{"pipelines_dir absent", strings.Replace(base, "pipelines_dir: "+e.pipelines, "pipelines_dir: "+e.pipelines+"-absent", 1), "pipelines_dir is not a folder", nil},
		{"missing dsn", strings.Replace(base, "  dsn: \"host=/run/postgresql dbname=pipelines\"\n", "", 1), "store.dsn is required", nil},
		{"missing harness", strings.Replace(base, "  harness: openclaw@demo-gateway\n", "", 1), "store.harness is required", nil},
		{"missing agents", strings.Replace(base, "  agents: [planner]\n", "", 1), "gateway.agents", nil},
		{"empty agent name", strings.Replace(base, "[planner]", `["planner", " "]`, 1), "empty name", nil},
		{"missing socket", strings.Replace(base, "control:\n  socket: "+e.socket+"\n", "", 1), "control.socket is required", nil},
		{"negative turn cap", strings.Replace(base, "  agents: [planner]\n", "  agents: [planner]\n  turn_cap: -1m\n", 1), "turn_cap", nil},
		{"turn cap without a unit", strings.Replace(base, "  agents: [planner]\n", "  agents: [planner]\n  turn_cap: 90\n", 1), "into time.Duration", nil},
		{"notify timeout without a unit", base + "notify:\n  command: [" + e.notify + "]\n  timeout: 10\n", "into time.Duration", nil},
		{"harness turn cap without a unit", base + "harnesses:\n  local:\n    command: [/bin/true]\n    agents: [checker]\n    turn_cap: 600\n", "into time.Duration", nil},
		{"wip below 1", base + "scheduler:\n  wip: { builder: 0 }\n", `scheduler.wip for "builder"`, nil},
		{"notify without command", base + "notify:\n  timeout: 5s\n", "notify.command must name a program", nil},
		{"negative notify timeout", base + "notify:\n  command: [" + e.notify + "]\n  timeout: -5s\n", "notify.timeout", nil},
		{"bad completion tool", strings.Replace(base, "  agents: [planner]\n", "  agents: [planner]\n  completion_tool: has space\n", 1), "gateway.completion_tool: Complete must match", nil},
		{"equal completion tools", strings.Replace(base, "  agents: [planner]\n", "  agents: [planner]\n  completion_tool: done\n  completion_progress_tool: done\n", 1), "must differ", nil},
		{"a default as the other's name", strings.Replace(base, "  agents: [planner]\n", "  agents: [planner]\n  completion_tool: stage_progress\n", 1), "must differ", nil},
		{"empty file", "", "empty", nil},
		{"wrong type", strings.Replace(base, "agents: [planner]", "agents: planner", 1), "into []string", nil},
		{"a value of the wrong type is not repeated", base + "scheduler:\n  wip: { builder: hunter2 }\n", "into int", nil},
	}
	for _, c := range cases {
		_, err := load(t, c.text, c.env)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error repeats the secret: %v", c.name, err)
		}
	}
	if _, err := LoadConfig(filepath.Join(e.dir, "absent.yaml"), nil); err == nil {
		t.Error("a missing file was read")
	}
}

func TestConfigRefusesCredentialFilesOpenToOthers(t *testing.T) {
	for _, which := range []string{"secret", "identity", "device", "bootstrap"} {
		for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o660} {
			e := newCfgEnv(t)
			path := map[string]string{"secret": e.secret, "identity": e.identity, "device": e.device, "bootstrap": e.bootstrap}[which]
			write(t, path, strings.Repeat("k", 40))
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			_, err := load(t, e.minimal(), nil)
			if err == nil || !strings.Contains(err.Error(), "open to group or others") {
				t.Errorf("%s at %04o: err = %v", which, mode, err)
			}
		}
	}
}

func TestConfigRefusesCredentialLinkToOpenFile(t *testing.T) {
	e := newCfgEnv(t)
	target := filepath.Join(e.dir, "shared-secret")
	write(t, target, strings.Repeat("k", 40))
	if err := os.Chmod(target, 0o644); err != nil { //nolint:gosec // the test needs a readable file to link to
		t.Fatal(err)
	}
	if err := os.Remove(e.secret); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, e.secret); err != nil {
		t.Fatal(err)
	}
	if _, err := load(t, e.minimal(), nil); err == nil || !strings.Contains(err.Error(), "open to group or others") {
		t.Errorf("err = %v", err)
	}
}

func TestConfigTokenSecretFile(t *testing.T) {
	e := newCfgEnv(t)
	write(t, e.secret, strings.Repeat("k", 31))
	if _, err := load(t, e.minimal(), nil); err == nil || !strings.Contains(err.Error(), "fewer than 32 bytes") {
		t.Errorf("short secret: %v", err)
	}
	if err := os.Remove(e.secret); err != nil {
		t.Fatal(err)
	}
	if _, err := load(t, e.minimal(), nil); err == nil || !strings.Contains(err.Error(), "token_secret_file: the file does not exist") {
		t.Errorf("missing secret: %v", err)
	}
	if err := os.Mkdir(e.secret, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := load(t, e.minimal(), nil); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("secret is a folder: %v", err)
	}
}

func TestConfigRefusesSharedSocketDir(t *testing.T) {
	for _, mode := range []os.FileMode{0o750, 0o705, 0o755, 0o770, 0o777, 0o701} {
		e := newCfgEnv(t)
		if err := os.Chmod(e.socketDir, mode); err != nil {
			t.Fatal(err)
		}
		_, err := load(t, e.minimal(), nil)
		if err == nil || !strings.Contains(err.Error(), "open to group or others") {
			t.Errorf("folder at %04o: err = %v", mode, err)
		}
		// never chmod-ed silently
		if info, _ := os.Stat(e.socketDir); info.Mode().Perm() != mode {
			t.Errorf("the folder was changed from %04o to %04o", mode, info.Mode().Perm())
		}
	}
	// the parent is a file
	e := newCfgEnv(t)
	if err := os.Remove(e.socketDir); err != nil {
		t.Fatal(err)
	}
	write(t, e.socketDir, "x")
	if _, err := load(t, e.minimal(), nil); err == nil || !strings.Contains(err.Error(), "not a folder") {
		t.Errorf("file as parent: %v", err)
	}
	// a private folder is fine
	e = newCfgEnv(t)
	if _, err := load(t, e.minimal(), nil); err != nil {
		t.Errorf("private folder: %v", err)
	}
	// a link is refused, even to a private folder of ours
	e = newCfgEnv(t)
	link := filepath.Join(e.dir, "runlink")
	if err := os.Symlink(e.socketDir, link); err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(e.minimal(), "socket: "+e.socket, "socket: "+filepath.Join(link, "control.sock"), 1)
	if _, err := load(t, text, nil); err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Errorf("link as parent: %v", err)
	}
}

func TestConfigCompletionTools(t *testing.T) {
	e := newCfgEnv(t)
	c, err := load(t, e.minimal(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.CompletionTools(); got.Complete != "" || got.Progress != "" {
		t.Errorf("defaults stay empty for the engine: %+v", got)
	}
	text := strings.Replace(e.minimal(), "  agents: [planner]\n", "  agents: [planner]\n  completion_tool: mcp__sk__done\n  completion_progress_tool: mcp__sk__note\n", 1)
	if c, err = load(t, text, nil); err != nil {
		t.Fatal(err)
	}
	if got := c.CompletionTools(); got.Complete != "mcp__sk__done" || got.Progress != "mcp__sk__note" {
		t.Errorf("custom = %+v", got)
	}
}

func TestConfigErrorOrderIsFixed(t *testing.T) {
	e := newCfgEnv(t)
	text := e.minimal() + "scheduler:\n  wip: { b: 0, a: 0, c: 0 }\n"
	for range 20 {
		_, err := load(t, text, nil)
		if err == nil || !strings.Contains(err.Error(), `"a" must be at least 1; scheduler.wip for "b" must be at least 1; scheduler.wip for "c"`) {
			t.Fatalf("err = %v", err)
		}
	}
}

func TestConfigScrubsBacktickValues(t *testing.T) {
	e := newCfgEnv(t)
	_, err := load(t, e.minimal()+"scheduler:\n  wip: { builder: 'a`b`hunter2' }\n", nil)
	if err == nil || strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "b`") {
		t.Errorf("err = %v", err)
	}
}

// Each quoted value is cut on its own, also when it holds a newline: the
// decoder quotes up to seven characters, and one of them can be a newline.
func TestConfigScrubsValuesThatSpanLines(t *testing.T) {
	e := newCfgEnv(t)
	_, err := load(t, e.minimal()+"scheduler:\n  wip: { builder: \"x\\nqzv\", verifier: \"a`\\nwkj\" }\n", nil)
	if err == nil {
		t.Fatal("no error")
	}
	msg := err.Error()
	for _, secret := range []string{"qzv", "wkj", "`"} {
		if strings.Contains(msg, secret) {
			t.Errorf("%q in %q", secret, msg)
		}
	}
	if strings.Count(msg, "line ") != 2 || strings.Count(msg, "a value") != 2 {
		t.Errorf("each entry is not scrubbed on its own: %q", msg)
	}
}

// The owner check is tested on the function: a folder of another user cannot
// be made without root.
func TestSocketDirOfAnotherUserIsRefused(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a folder, not a credential file
		t.Fatal(err)
	}
	if msg := checkSocketDir(dir, os.Geteuid()); msg != "" {
		t.Errorf("own folder: %s", msg)
	}
	if msg := checkSocketDir(dir, os.Geteuid()+1); !strings.Contains(msg, "another user") {
		t.Errorf("another user's folder: %q", msg)
	}
}

func TestConfigSchedules(t *testing.T) {
	e := newCfgEnv(t)
	text := e.minimal() + `schedules:
  nightly-audit:
    pipeline: audit
    cron: "0 3 * * *"
    timezone: Europe/Athens
    inputs: { repo: main, depth: 2, timeout: 30, tags: [a, b], opts: { dry: true }, since: 2026-12-01, codes: { 404: retry }, ref: &r x, again: *r }
    priority: 5
  hourly:
    pipeline: sweep
    cron: "0 * * * 1-5"
`
	c, err := load(t, text, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Schedules) != 2 {
		t.Fatalf("schedules = %+v", c.Schedules)
	}
	n := c.Schedules["nightly-audit"]
	if n.Pipeline != "audit" || n.Cron != "0 3 * * *" || n.Timezone != "Europe/Athens" || n.Priority == nil || *n.Priority != 5 {
		t.Errorf("nightly = %+v", n)
	}
	if n.loc == nil || n.loc.String() != "Europe/Athens" {
		t.Errorf("nightly zone = %v", n.loc)
	}
	if got, _ := n.expr.next(utc("2026-12-23 00:00:00"), n.loc); !got.Equal(utc("2026-12-23 01:00:00")) {
		t.Errorf("nightly next = %s", got.UTC())
	}
	if string(n.inputs) != `{"again":"x","codes":{"404":"retry"},"depth":2,"opts":{"dry":true},"ref":"x","repo":"main","since":"2026-12-01","tags":["a","b"],"timeout":30}` {
		t.Errorf("nightly inputs = %s", n.inputs)
	}
	h := c.Schedules["hourly"]
	if h.loc != time.UTC || h.Priority != nil || string(h.inputs) != "" {
		t.Errorf("hourly = %+v", h)
	}
}

func TestConfigSchedulesRefused(t *testing.T) {
	e := newCfgEnv(t)
	base := e.minimal()
	cases := []struct{ name, text, want string }{
		{"unknown key", base + "schedules:\n  a: { pipeline: p, cron: \"* * * * *\", every: 1h }\n", "field every not found"},
		{"no pipeline", base + "schedules:\n  a: { cron: \"* * * * *\" }\n", "schedules.a.pipeline is required"},
		{"no cron", base + "schedules:\n  a: { pipeline: p }\n", "schedules.a.cron is required"},
		{"bad cron", base + "schedules:\n  a: { pipeline: p, cron: \"@daily\" }\n", "schedules.a.cron: a cron expression has 5 fields"},
		{"never", base + "schedules:\n  a: { pipeline: p, cron: \"0 0 30 2 *\" }\n", "schedules.a.cron: the cron expression matches no day"},
		{"unknown zone", base + "schedules:\n  a: { pipeline: p, cron: \"* * * * *\", timezone: Mars/Olympus }\n", "schedules.a.timezone: unknown time zone \"Mars/Olympus\""},
		{"bad name", base + "schedules:\n  \"a b\": { pipeline: p, cron: \"* * * * *\" }\n", "schedules: the name \"a b\" must match ^[A-Za-z0-9_.-]{1,64}$"},
		{"empty name", base + "schedules:\n  \"\": { pipeline: p, cron: \"* * * * *\" }\n", "schedules: the name \"\" must match"},
		{"inputs not a mapping", base + "schedules:\n  a: { pipeline: p, cron: \"* * * * *\", inputs: [1, 2] }\n", "schedules.a.inputs must be a mapping"},
		{"local zone", base + "schedules:\n  a: { pipeline: p, cron: \"* * * * *\", timezone: Local }\n", "schedules.a.timezone: unknown time zone \"Local\""},
		{"inputs not JSON", base + "schedules:\n  a: { pipeline: p, cron: \"* * * * *\", inputs: { k: .inf } }\n", "schedules.a.inputs cannot be written as JSON"},
		{"inputs with a mapping key", base + "schedules:\n  a: { pipeline: p, cron: \"* * * * *\", inputs: { k: { ? [hunter2] : y } } }\n", "schedules.a.inputs has a key that is not a plain value"},
		{"priority not a number", base + "schedules:\n  a: { pipeline: p, cron: \"* * * * *\", priority: high }\n", "cannot unmarshal"},
	}
	for _, c := range cases {
		_, err := load(t, c.text, nil)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error quotes the inputs: %v", c.name, err)
		}
	}
	// The problems come in a fixed order, the names sorted.
	text := base + "schedules:\n  b: { pipeline: p }\n  a: { pipeline: p }\n"
	for range 20 {
		_, err := load(t, text, nil)
		if err == nil || !strings.Contains(err.Error(), "schedules.a.cron is required; schedules.b.cron is required") {
			t.Fatalf("err = %v", err)
		}
	}
}

func TestConfigHarnesses(t *testing.T) {
	e := newCfgEnv(t)
	dir := t.TempDir()
	text := e.minimal() + fmt.Sprintf(`harnesses:
  local:
    command: [/usr/local/bin/agent-turn, --fast]
    agents: [checker, reviewer]
    stdout: result
    turn_cap: 30m
    max_concurrent: 2
    dir: %s
    pass_env: [AGENT_API_KEY]
  other:
    command: [/bin/true]
    agents: [scribe]
`, dir)
	c, err := load(t, text, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]HarnessConfig{
		"local": {
			Command: []string{"/usr/local/bin/agent-turn", "--fast"}, Agents: []string{"checker", "reviewer"}, Stdout: "result",
			TurnCap: 30 * time.Minute, MaxConcurrent: 2, Dir: dir, PassEnv: []string{"AGENT_API_KEY"},
		},
		"other": {Command: []string{"/bin/true"}, Agents: []string{"scribe"}},
	}
	if !reflect.DeepEqual(c.Harnesses, want) {
		t.Errorf("harnesses %+v", c.Harnesses)
	}
}

func TestConfigHarnessesRefused(t *testing.T) {
	e := newCfgEnv(t)
	base := e.minimal() + "harnesses:\n"
	missing := filepath.Join(t.TempDir(), "missing")
	cases := []struct{ name, text, want string }{
		{"bad name", base + "  Local: { command: [/bin/true], agents: [a] }\n", `harnesses: the name "Local" must match`},
		{"no program", base + "  l: { agents: [a] }\n", "harnesses.l.command must name a program"},
		{"relative program", base + "  l: { command: [agent], agents: [a] }\n", "harnesses.l.command[0] must be an absolute path"},
		{"no agents", base + "  l: { command: [/bin/true] }\n", "harnesses.l.agents must name at least one agent"},
		{"empty agent", base + "  l: { command: [/bin/true], agents: [\" \"] }\n", "harnesses.l.agents holds an empty name"},
		{"a gateway agent", base + "  l: { command: [/bin/true], agents: [planner] }\n", `harnesses.l.agents: agent "planner" is already run by gateway.agents`},
		{"an agent twice", base + "  a: { command: [/bin/true], agents: [x] }\n  b: { command: [/bin/true], agents: [x] }\n", `harnesses.b.agents: agent "x" is already run by harnesses.a`},
		{"bad stdout", base + "  l: { command: [/bin/true], agents: [a], stdout: json }\n", `harnesses.l.stdout must be "ignore" or "result"`},
		{"negative cap", base + "  l: { command: [/bin/true], agents: [a], turn_cap: -1m }\n", "harnesses.l.turn_cap must not be negative"},
		{"negative lanes", base + "  l: { command: [/bin/true], agents: [a], max_concurrent: -1 }\n", "harnesses.l.max_concurrent must not be negative"},
		{"relative dir", base + "  l: { command: [/bin/true], agents: [a], dir: work }\n", "harnesses.l.dir must be an absolute path"},
		{"missing dir", base + "  l: { command: [/bin/true], agents: [a], dir: " + missing + " }\n", "harnesses.l.dir is not a folder that exists"},
		{"bad env name", base + "  l: { command: [/bin/true], agents: [a], pass_env: [\"A=B\"] }\n", "harnesses.l.pass_env holds a name that is not a variable name"},
		{"unknown key", base + "  l: { command: [/bin/true], agents: [a], shell: true }\n", "field shell not found"},
	}
	for _, c := range cases {
		if _, err := load(t, c.text, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}
