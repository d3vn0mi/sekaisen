// Package serve runs the engine as a service beside an OpenClaw gateway,
// configured by one file: the configuration this file reads, the folder of
// pipelines the engine takes its definitions from, and the control socket
// operators reach it through.
package serve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // a schedule's time zone, also on a host without zone files
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/internal/pgdsn"
	"github.com/d3vn0mi/sekaisen/internal/storedsn"
)

// DefaultSchema is the schema name used when store.schema is not set.
const DefaultSchema = "sekaisen"

// MaxHookTimeout is the longest a hook's own timeout may be: its process
// group is killed at the timeout, and its output may stay open a second
// longer (procWaitDelay); one more second to spare, and its end is still
// reported before the engine's call timeout ends the call.
const MaxHookTimeout = engine.DefaultCallTimeout - 2*procWaitDelay

// DefaultNotifyTimeout is how long the notify command may run when
// notify.timeout is not set.
const DefaultNotifyTimeout = 30 * time.Second

// minTokenSecret is the least a token secret file may hold.
const minTokenSecret = 32

// Config is the configuration file. Field names mirror the YAML keys.
type Config struct {
	Store           StoreConfig     `yaml:"store"`
	TokenSecretFile string          `yaml:"token_secret_file"`
	PipelinesDir    string          `yaml:"pipelines_dir"`
	Gateway         GatewayConfig   `yaml:"gateway"`
	Scheduler       SchedulerConfig `yaml:"scheduler"`
	Control         ControlConfig   `yaml:"control"`
	Notify          *NotifyConfig   `yaml:"notify"`
	Hooks           *HooksConfig    `yaml:"hooks"`
	// Schedules start pipelines at times, by schedule name.
	Schedules map[string]ScheduleConfig `yaml:"schedules"`
	// Harnesses run some agents' turns as commands, by harness name.
	Harnesses map[string]HarnessConfig `yaml:"harnesses"`
}

// HarnessConfig is a command harness: the command run once per turn, the
// agents whose turns it runs, and how.
type HarnessConfig struct {
	Command []string `yaml:"command"`
	Agents  []string `yaml:"agents"`
	// Stdout is "ignore" (when empty) or "result".
	Stdout string `yaml:"stdout"`
	// TurnCap is the longest turn; zero keeps the harness's default.
	TurnCap time.Duration `yaml:"turn_cap"`
	// MaxConcurrent is the lanes it adds; zero is 1.
	MaxConcurrent int `yaml:"max_concurrent"`
	// Dir is the turns' working folder; "/" when empty.
	Dir string `yaml:"dir"`
	// PassEnv names variables kept although their name looks secret.
	PassEnv []string `yaml:"pass_env"`
}

// harnessName is what a harness name must match.
var harnessName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// StoreConfig is where runs are kept: a connection string without a
// password, the schema, and the harness instance the schema is bound to.
type StoreConfig struct {
	DSN     string `yaml:"dsn"`
	Schema  string `yaml:"schema"`
	Harness string `yaml:"harness"`
}

// GatewayConfig is the OpenClaw gateway and the credentials files for it.
type GatewayConfig struct {
	URL            string   `yaml:"url"`
	Identity       string   `yaml:"identity"`
	DeviceToken    string   `yaml:"device_token"`
	BootstrapToken string   `yaml:"bootstrap_token"`
	Agents         []string `yaml:"agents"`
	// TurnCap is the longest turn; zero keeps the adapter's default.
	TurnCap time.Duration `yaml:"turn_cap"`
	// CompletionTool and CompletionProgressTool are the names the engine
	// writes for the completion tools; empty keeps the engine's defaults.
	CompletionTool         string `yaml:"completion_tool"`
	CompletionProgressTool string `yaml:"completion_progress_tool"`
	ResettleOnReconnect    bool   `yaml:"resettle_on_reconnect"`
}

// SchedulerConfig sets the work limit of each agent; an agent not named has
// 1.
type SchedulerConfig struct {
	WIP map[string]int `yaml:"wip"`
}

// ControlConfig is where the control socket lives, and the shared socket
// when there is one.
type ControlConfig struct {
	Socket string        `yaml:"socket"`
	Shared *SharedConfig `yaml:"shared"`
}

// SharedConfig is a second socket for a group of other users, answering
// only the calls it lists.
type SharedConfig struct {
	Socket string   `yaml:"socket"`
	Group  string   `yaml:"group"`
	Calls  []string `yaml:"calls"`
	// GID is Group's id, set when the configuration loads.
	GID int `yaml:"-"`
}

// sharedCalls are the call names a shared socket may list.
var sharedCalls = []string{CallRead, CallComplete, CallProgress, CallGate, CallAnswer, CallCancel, CallStart, CallReload}

// The calls of the control API, by the names a shared socket lists them.
const (
	CallRead     = "read"
	CallComplete = "complete"
	CallProgress = "progress"
	CallGate     = "gate"
	CallAnswer   = "answer"
	CallCancel   = "cancel"
	CallStart    = "start"
	CallReload   = "reload"
)

// lookupGroup, processGroups and processGid are the group lookups the
// shared socket's check makes; tests replace them.
var (
	lookupGroup   = user.LookupGroup
	processGroups = os.Getgroups
	processGid    = os.Getgid
)

// NotifyConfig is the command run once per event, and how long it may run.
type NotifyConfig struct {
	Command []string      `yaml:"command"`
	Timeout time.Duration `yaml:"timeout"`
}

// HooksConfig names the commands serve registers as the host's checks,
// actions and facts, each kind by name, and the jobs, each of which
// registers several of them.
type HooksConfig struct {
	Checks  map[string]HookConfig `yaml:"checks"`
	Actions map[string]HookConfig `yaml:"actions"`
	Facts   map[string]HookConfig `yaml:"facts"`
	// Jobs are long-running actions, by job name.
	Jobs map[string]JobConfig `yaml:"jobs"`
	// StateDir is where the jobs' handles are kept; required with Jobs.
	StateDir string `yaml:"state_dir"`
}

// JobConfig is a job: the command that starts it, the one that reports
// whether it is done, and, optionally, the one that cancels it.
type JobConfig struct {
	Start  HookConfig  `yaml:"start"`
	Poll   HookConfig  `yaml:"poll"`
	Cancel *HookConfig `yaml:"cancel"`
}

// The names a job registers, after its own name and a dot.
const (
	jobStartSuffix  = ".start"
	jobDoneSuffix   = ".done"
	jobResultSuffix = ".result"
	jobCancelSuffix = ".cancel"
)

// jobsCancelAction is the action that cancels every job of a run, registered
// when a job has a cancel command.
const jobsCancelAction = "jobs.cancel"

// HookConfig is one hook: its command, and how long it may run, at most
// MaxHookTimeout; zero leaves the engine's call timeout alone.
type HookConfig struct {
	Command []string      `yaml:"command"`
	Timeout time.Duration `yaml:"timeout"`
}

// ScheduleConfig is one schedule: the pipeline it starts, the cron
// expression of the times it starts it, read as wall time in the time zone
// (UTC when empty), and the run's inputs and priority.
type ScheduleConfig struct {
	Pipeline string `yaml:"pipeline"`
	Cron     string `yaml:"cron"`
	Timezone string `yaml:"timezone"`
	// Inputs is the run's inputs, a mapping, as the file has it.
	Inputs yaml.Node `yaml:"inputs"`
	// Priority is the run's priority; nil keeps the definition's default.
	Priority *int `yaml:"priority"`

	// Filled by LoadConfig.
	expr   cronExpr
	loc    *time.Location
	inputs []byte // Inputs as JSON, keys sorted; nil when there are none
}

// scheduleInputs is a schedule's inputs as JSON, keys sorted: nil when the
// file gives none, or why they cannot be. The reason never quotes the
// inputs, which may hold a secret.
func scheduleInputs(n *yaml.Node) ([]byte, string) {
	if n.Kind == 0 || n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null" {
		return nil, ""
	}
	if n.Kind != yaml.MappingNode {
		return nil, "must be a mapping"
	}
	v, msg := yamlValue(n)
	if msg != "" {
		return nil, msg
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, "cannot be written as JSON"
	}
	return raw, ""
}

// yamlValue is the YAML value at n as json.Marshal writes it: a mapping is
// an object with its keys as their text, a sequence an array, a date or a
// time the text the file gives, any other scalar what the decoder reads.
func yamlValue(n *yaml.Node) (any, string) {
	switch n.Kind {
	case yaml.AliasNode:
		return yamlValue(n.Alias)
	case yaml.MappingNode:
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Kind != yaml.ScalarNode {
				return nil, "has a key that is not a plain value"
			}
			v, msg := yamlValue(n.Content[i+1])
			if msg != "" {
				return nil, msg
			}
			m[n.Content[i].Value] = v
		}
		return m, ""
	case yaml.SequenceNode:
		a := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			v, msg := yamlValue(c)
			if msg != "" {
				return nil, msg
			}
			a = append(a, v)
		}
		return a, ""
	case yaml.ScalarNode:
		if n.ShortTag() == "!!timestamp" {
			return n.Value, ""
		}
		var v any
		if err := n.Decode(&v); err != nil {
			return nil, "has a value that cannot be read"
		}
		return v, ""
	}
	return nil, "has a value that cannot be read"
}

// scheduleName is what a schedule's name may be: it is part of the actor
// its runs are recorded with.
var scheduleName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// LoadConfig reads and validates the configuration file at path. env reads
// an environment variable; nil reads none. A secret value never appears in
// an error: the connection string is not quoted, and credential files are
// checked by mode and size, not read.
func LoadConfig(path string, env func(string) string) (*Config, error) {
	if env == nil {
		env = func(string) string { return "" }
	}
	data, err := os.ReadFile(path) //nolint:gosec // the operator names the configuration file
	if err != nil {
		return nil, fmt.Errorf("serve: read the configuration: %w", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("serve: the configuration is empty")
		}
		return nil, fmt.Errorf("serve: the configuration: %s", scrub(err))
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("serve: the configuration holds more than one document")
	}
	if err := c.validate(env); err != nil {
		return nil, err
	}
	return &c, nil
}

// quotedValue is what the YAML decoder quotes in a type error: from the
// first backtick of a line to the last, so a value that holds a backtick is
// still cut whole.
var quotedValue = regexp.MustCompile("`.*`")

// quotedEntry is the same within one entry of a type error, across lines:
// the quoted value can hold a newline.
var quotedEntry = regexp.MustCompile("(?s)`.*`")

// scrub is a decoding error without the values it quotes: a value of the
// wrong type could be a secret. A type error is cut entry by entry, so a
// value that spans lines is cut whole and the entries between stay.
func scrub(err error) string {
	var te *yaml.TypeError
	if errors.As(err, &te) {
		entries := make([]string, len(te.Errors))
		for i, e := range te.Errors {
			entries[i] = quotedEntry.ReplaceAllString(e, "a value")
		}
		return "unmarshal errors:\n  " + strings.Join(entries, "\n  ")
	}
	return quotedValue.ReplaceAllString(strings.TrimPrefix(err.Error(), "yaml: "), "a value")
}

// CompletionTools is the pair of names the engine writes for the completion
// tools, as Options.CompletionTools takes them: an empty name stays empty, and
// the engine fills in its default.
func (c *Config) CompletionTools() engine.CompletionTools {
	return engine.CompletionTools{Complete: c.Gateway.CompletionTool, Progress: c.Gateway.CompletionProgressTool}
}

func (c *Config) validate(env func(string) string) error {
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }

	required := func(key, v string) bool {
		if v == "" {
			bad("%s is required", key)
			return false
		}
		return true
	}
	absolute := func(key, v string) bool {
		if !required(key, v) {
			return false
		}
		if !filepath.IsAbs(v) {
			bad("%s must be an absolute path", key)
			return false
		}
		return true
	}

	required("store.dsn", c.Store.DSN)
	required("store.harness", c.Store.Harness)
	schemaSet := c.Store.Schema != ""
	if !schemaSet {
		c.Store.Schema = DefaultSchema
	}
	sqlitePath, isSQLite, sqliteErr := storedsn.ParseSQLite(c.Store.DSN)
	switch {
	case sqliteErr != nil:
		bad("store.dsn: %v", sqliteErr)
	case isSQLite:
		if !filepath.IsAbs(sqlitePath) {
			bad("store.dsn: a sqlite: path must be absolute")
		}
		if schemaSet {
			bad("store.schema is PostgreSQL-only and cannot be set with a sqlite: store")
		}
	case c.Store.DSN != "":
		switch has, err := pgdsn.HasPassword(c.Store.DSN); {
		case err != nil:
			bad("store.dsn cannot be read as a connection string")
		case has:
			bad("store.dsn carries a password; use peer authentication or a passfile (PGPASSFILE)")
		}
	}
	if !isSQLite && env("PGPASSWORD") != "" {
		bad("PGPASSWORD is set; give the database credentials through peer authentication or a passfile (PGPASSFILE)")
	}

	if absolute("token_secret_file", c.TokenSecretFile) {
		if msg := checkCredential(c.TokenSecretFile, true); msg != "" {
			bad("token_secret_file: %s", msg)
		}
	}
	if absolute("pipelines_dir", c.PipelinesDir) {
		if info, err := os.Stat(c.PipelinesDir); err != nil || !info.IsDir() {
			bad("pipelines_dir is not a folder that exists")
		}
	}

	required("gateway.url", c.Gateway.URL)
	// Written by the adapter on first run, or only needed before pairing:
	// they are checked when they exist.
	for _, f := range []struct{ key, path string }{
		{"gateway.identity", c.Gateway.Identity},
		{"gateway.device_token", c.Gateway.DeviceToken},
		{"gateway.bootstrap_token", c.Gateway.BootstrapToken},
	} {
		if absolute(f.key, f.path) {
			if msg := checkCredential(f.path, false); msg != "" {
				bad("%s: %s", f.key, msg)
			}
		}
	}
	if len(c.Gateway.Agents) == 0 {
		bad("gateway.agents must name at least one agent")
	}
	for _, a := range c.Gateway.Agents {
		if strings.TrimSpace(a) == "" {
			bad("gateway.agents holds an empty name")
			break
		}
	}
	if c.Gateway.TurnCap < 0 {
		bad("gateway.turn_cap must not be negative")
	}
	for _, agent := range slices.Sorted(maps.Keys(c.Scheduler.WIP)) {
		if c.Scheduler.WIP[agent] < 1 {
			bad("scheduler.wip for %q must be at least 1", agent)
		}
	}
	if err := engine.CheckCompletionTools(c.CompletionTools()); err != nil {
		bad("gateway.completion_tool: %s", strings.TrimPrefix(err.Error(), "engine: Options.CompletionTools."))
	}

	if absolute("control.socket", c.Control.Socket) {
		if msg := checkSocketDir(filepath.Dir(c.Control.Socket), os.Geteuid()); msg != "" {
			bad("control.socket: %s", msg)
		}
	}

	if sh := c.Control.Shared; sh != nil {
		c.checkShared(sh, absolute, required, bad)
	}

	if n := c.Notify; n != nil {
		switch {
		case len(n.Command) == 0 || n.Command[0] == "":
			bad("notify.command must name a program")
		case !filepath.IsAbs(n.Command[0]):
			bad("notify.command[0] must be an absolute path")
		}
		if n.Timeout < 0 {
			bad("notify.timeout must not be negative")
		} else if n.Timeout == 0 {
			n.Timeout = DefaultNotifyTimeout
		}
	}

	if h := c.Hooks; h != nil {
		checkHook := func(key string, hk HookConfig) {
			switch {
			case len(hk.Command) == 0 || hk.Command[0] == "":
				bad("%s.command must name a program", key)
			case !filepath.IsAbs(hk.Command[0]):
				bad("%s.command[0] must be an absolute path", key)
			}
			if hk.Timeout < 0 || hk.Timeout > MaxHookTimeout {
				bad("%s.timeout must not be negative and must be at most %s", key, MaxHookTimeout)
			}
		}
		badName := func(name string) bool { return name == "" || strings.ContainsFunc(name, unicode.IsControl) }
		// owners holds, by kind and name, what registers the name.
		owners := map[string]map[string]string{"check": {}, "action": {}, "fact": {}}
		own := func(kind, name, owner string) {
			if prev, ok := owners[kind][name]; ok {
				bad("the %s %s is both %s and %s", kind, name, prev, owner)
				return
			}
			owners[kind][name] = owner
		}
		for _, kind := range []struct {
			key, kind string
			hooks     map[string]HookConfig
		}{{"checks", "check", h.Checks}, {"actions", "action", h.Actions}, {"facts", "fact", h.Facts}} {
			for _, name := range slices.Sorted(maps.Keys(kind.hooks)) {
				if badName(name) {
					bad("hooks.%s has an empty name or one with a control character", kind.key)
					continue
				}
				key := "hooks." + kind.key + "." + name
				checkHook(key, kind.hooks[name])
				own(kind.kind, name, key)
			}
		}
		anyCancel := false
		for _, name := range slices.Sorted(maps.Keys(h.Jobs)) {
			if badName(name) {
				bad("hooks.jobs has an empty name or one with a control character")
				continue
			}
			key := "hooks.jobs." + name
			j := h.Jobs[name]
			checkHook(key+".start", j.Start)
			checkHook(key+".poll", j.Poll)
			owner := "a name of " + key
			own("action", name+jobStartSuffix, owner)
			own("fact", name+jobDoneSuffix, owner)
			own("check", name+jobResultSuffix, owner)
			if j.Cancel != nil {
				checkHook(key+".cancel", *j.Cancel)
				own("action", name+jobCancelSuffix, owner)
				anyCancel = true
			}
		}
		if anyCancel {
			own("action", jobsCancelAction, "the action that cancels every job of a run")
		}
		switch {
		case len(h.Jobs) > 0 && h.StateDir == "":
			bad("hooks.state_dir must be set when hooks.jobs is")
		case h.StateDir != "" && !filepath.IsAbs(h.StateDir):
			bad("hooks.state_dir must be an absolute path")
		}
	}

	owner := map[string]string{}
	for _, a := range c.Gateway.Agents {
		owner[a] = "gateway.agents"
	}
	for _, name := range slices.Sorted(maps.Keys(c.Harnesses)) {
		hc := c.Harnesses[name]
		if !harnessName.MatchString(name) {
			bad("harnesses: the name %q must match %s", name, harnessName)
			continue
		}
		key := "harnesses." + name
		switch {
		case len(hc.Command) == 0 || hc.Command[0] == "":
			bad("%s.command must name a program", key)
		case !filepath.IsAbs(hc.Command[0]):
			bad("%s.command[0] must be an absolute path", key)
		}
		if len(hc.Agents) == 0 {
			bad("%s.agents must name at least one agent", key)
		}
		for _, a := range hc.Agents {
			if strings.TrimSpace(a) == "" {
				bad("%s.agents holds an empty name", key)
				continue
			}
			if other, taken := owner[a]; taken {
				bad("%s.agents: agent %q is already run by %s", key, a, other)
				continue
			}
			owner[a] = key
		}
		if hc.Stdout != "" && hc.Stdout != "ignore" && hc.Stdout != "result" {
			bad(`%s.stdout must be "ignore" or "result"`, key)
		}
		if hc.TurnCap < 0 {
			bad("%s.turn_cap must not be negative", key)
		}
		if hc.MaxConcurrent < 0 {
			bad("%s.max_concurrent must not be negative", key)
		}
		if hc.Dir != "" && absolute(key+".dir", hc.Dir) {
			if info, err := os.Stat(hc.Dir); err != nil || !info.IsDir() {
				bad("%s.dir is not a folder that exists", key)
			}
		}
		for _, v := range hc.PassEnv {
			if v == "" || strings.ContainsAny(v, "=\x00") {
				bad("%s.pass_env holds a name that is not a variable name", key)
				break
			}
		}
	}

	for _, name := range slices.Sorted(maps.Keys(c.Schedules)) {
		sc := c.Schedules[name]
		if !scheduleName.MatchString(name) {
			bad("schedules: the name %q must match %s", name, scheduleName)
			continue
		}
		key := "schedules." + name
		required(key+".pipeline", sc.Pipeline)
		if required(key+".cron", sc.Cron) {
			expr, err := parseCron(sc.Cron)
			if err != nil {
				bad("%s.cron: %s", key, err)
			}
			sc.expr = expr
		}
		sc.loc = time.UTC
		if sc.Timezone != "" {
			loc, err := time.LoadLocation(sc.Timezone)
			if err != nil || sc.Timezone == "Local" {
				bad("%s.timezone: unknown time zone %q", key, sc.Timezone)
			} else {
				sc.loc = loc
			}
		}
		if raw, msg := scheduleInputs(&sc.Inputs); msg != "" {
			bad("%s.inputs %s", key, msg)
		} else {
			sc.inputs = raw
		}
		c.Schedules[name] = sc
	}

	if len(problems) > 0 {
		return fmt.Errorf("serve: the configuration is refused: %s", strings.Join(problems, "; "))
	}
	return nil
}

// checkCredential returns why the file at path may not hold a credential:
// it is open to group or others, or not a regular file. A file that does
// not exist is a reason only when mustExist. With mustExist the file must
// also hold at least the token secret's minimum, by size: it is not read.
func checkCredential(path string, mustExist bool) string {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if mustExist {
			return "the file does not exist"
		}
		return ""
	case err != nil:
		return "the file cannot be read"
	case !info.Mode().IsRegular():
		return "not a regular file"
	case info.Mode().Perm()&0o077 != 0:
		return fmt.Sprintf("open to group or others (mode %04o); it must be 0600", info.Mode().Perm())
	case mustExist && info.Size() < minTokenSecret:
		return fmt.Sprintf("holds fewer than %d bytes", minTokenSecret)
	}
	return ""
}

// checkShared checks control.shared and sets its GID.
func (c *Config) checkShared(sh *SharedConfig, absolute func(key, v string) bool, required func(key, v string) bool,
	bad func(format string, a ...any),
) {
	socketOK := absolute("control.shared.socket", sh.Socket)
	if socketOK && c.Control.Socket != "" &&
		filepath.Dir(filepath.Clean(sh.Socket)) == filepath.Dir(filepath.Clean(c.Control.Socket)) {
		bad("control.shared.socket must be in another folder than control.socket")
		socketOK = false
	}
	gid, groupOK := -1, false
	if required("control.shared.group", sh.Group) {
		g, err := lookupGroup(sh.Group)
		switch {
		case err != nil:
			bad("control.shared.group %q does not exist", sh.Group)
		default:
			if id, perr := strconv.Atoi(g.Gid); perr != nil {
				bad("control.shared.group %q has an id that is not a number", sh.Group)
			} else {
				gid, groupOK = id, true
			}
		}
	}
	if groupOK {
		member, err := inGroup(gid)
		switch {
		case err != nil:
			bad("control.shared.group: the groups of serve's user cannot be read")
		case !member:
			bad("control.shared.group: serve's user is not a member of the group %q; add it, or name a group it is in", sh.Group)
		}
		sh.GID = gid
	}
	if len(sh.Calls) == 0 {
		bad("control.shared.calls must name at least one call, from %s", strings.Join(sharedCalls, ", "))
	}
	seen := map[string]bool{}
	for _, call := range sh.Calls {
		switch {
		case !slices.Contains(sharedCalls, call):
			bad("control.shared.calls: unknown call %q; the calls are %s", call, strings.Join(sharedCalls, ", "))
		case seen[call]:
			bad("control.shared.calls names %q twice", call)
		}
		seen[call] = true
	}
	if socketOK && groupOK {
		if msg := checkSharedSocketDir(filepath.Dir(sh.Socket), os.Geteuid(), gid); msg != "" {
			bad("control.shared.socket: %s", msg)
		}
	}
}

// inGroup reports whether this process is a member of the group gid.
func inGroup(gid int) (bool, error) {
	if processGid() == gid {
		return true, nil
	}
	groups, err := processGroups()
	if err != nil {
		return false, err
	}
	return slices.Contains(groups, gid), nil
}

// checkSharedSocketDir returns why a folder may not hold the shared socket:
// it must exist, be a folder and not a link, belong to uid, have the group
// gid, and have mode 0750, so the group can reach the socket and never
// replace it. It is never made or changed here or when the socket opens.
func checkSharedSocketDir(dir string, uid, gid int) string {
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "the socket's folder does not exist; make it, owned by serve's user and the group, mode 0750"
	case err != nil:
		return "the socket's folder cannot be read"
	case info.Mode()&os.ModeSymlink != 0:
		return "the socket's folder is a link; name the folder itself"
	case !info.IsDir():
		return "the socket's parent is not a folder"
	case info.Mode().Perm() != 0o750:
		return fmt.Sprintf("the socket's folder has mode %04o; it must be 0750", info.Mode().Perm())
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "the socket's folder's owner cannot be read"
	}
	if int(st.Uid) != uid {
		return "the socket's folder belongs to another user"
	}
	if int(st.Gid) != gid {
		return fmt.Sprintf("the socket's folder has another group (%d) than control.shared.group (%d)", st.Gid, gid)
	}
	return ""
}

// checkSocketDir returns why an existing folder may not hold the control
// socket: it is not a folder, is accessible to group or others, or belongs
// to a user other than uid. A folder that does not exist is made 0700 when the socket
// is opened. It is never changed here.
func checkSocketDir(dir string, uid int) string {
	// Lstat: a link is refused, whoever owns it and wherever it leads, since
	// its owner can repoint it before the socket is bound.
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return ""
	case err != nil:
		return "the socket's folder cannot be read"
	case info.Mode()&os.ModeSymlink != 0:
		return "the socket's folder is a link; name the folder itself"
	case !info.IsDir():
		return "the socket's parent is not a folder"
	case info.Mode().Perm()&0o077 != 0:
		return fmt.Sprintf("the socket's folder is open to group or others (mode %04o); it must be 0700", info.Mode().Perm())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
		return "the socket's folder belongs to another user"
	}
	return ""
}
