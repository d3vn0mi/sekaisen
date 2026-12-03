package openclaw

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/d3vn0mi/sekaisen/format"
)

// The frames the client sends and the fake gateway answers are validated
// against the gateway's published contract, testdata/protocol.schema.json,
// with this repository's own validator. The validator refuses keywords
// outside its documented subset, and a few parts of the contract use some
// (patternProperties, uniqueItems, the annotation x-openclaw-since). The
// contract is never rewritten to fit: a definition is compiled whole when
// it can be; when it cannot, its object or array node is checked here
// (type, required names, no names beyond its properties when
// additionalProperties is false, each item) and each of its properties is
// compiled whole again, down to the nodes that still cannot be compiled.
// Those nodes are the leaves below, each with a hand-written check taken
// from its schema. TestProtocolLeaves pins the list, so a new leaf is never
// skipped silently.

// vendoredSchemaSHA256 is the hash of testdata/protocol.schema.json, as
// fetched from @openclaw/gateway-protocol 2026.9.2.
const vendoredSchemaSHA256 = "b7bb8b895b576d00be8108659a31fd5556fb02a3e3ba62baaacabe30dc04f862"

// paramsDef names the definition of each method's params. The contract's
// method table carries only each method's scope and first version, so the
// mapping is kept here, by hand, from the definitions' names.
var paramsDef = map[string]string{
	"connect":           "ConnectParams",
	"agent":             "AgentParams",
	"agent.wait":        "AgentWaitParams",
	"sessions.list":     "SessionsListParams",
	"tasks.list":        "TasksListParams",
	"tasks.get":         "TasksGetParams",
	"sessions.describe": "SessionsDescribeParams",
	"sessions.abort":    "SessionsAbortParams",
}

// resultDef names the definition of each method's answer, where the
// contract has one. The others have none: agent and agent.wait answers are
// checked by checkRunAnswer, the sessions answers by checkDescribeAnswer
// and checkAbortAnswer.
var resultDef = map[string]string{
	"connect":    "HelloOk",
	"tasks.list": "TasksListResult",
	"tasks.get":  "TasksGetResult",
}

// leafChecks are the hand-written checks of the nodes the validator cannot
// compile, by JSON pointer into the contract's definitions.
var leafChecks = map[string]func(v any) []string{
	// "permissions": {"type": "object", "patternProperties": {"^.*$": {"type": "boolean"}}}
	"/ConnectParams/properties/permissions": objectOf("boolean", false),
	// "workerRuns" is a worker's admission data (its protocolFeatures carry
	// uniqueItems); an operator client never sends it.
	"/ConnectParams/properties/workerRuns": func(any) []string {
		return []string{"workerRuns is a worker's field; an operator client must not send it"}
	},
	// "channels": {"type": "object", "patternProperties": {"^.*$": {}}}
	"/HelloOk/properties/snapshot/properties/health/properties/channels": objectOf("", false),
	// "channelLabels": {"type": "object", "patternProperties": {"^.*$": {"type": "string"}}}
	"/HelloOk/properties/snapshot/properties/health/properties/channelLabels": objectOf("string", false),
	// "pluginSurfaceUrls": {"type": "object", "patternProperties": {"^.*$": {"type": "string", "minLength": 1}}}
	"/HelloOk/properties/pluginSurfaceUrls": objectOf("string", true),
	// "swarmOutputSchema": {"type": "object", "patternProperties": {"^.*$": {}}}
	"/AgentParams/properties/swarmOutputSchema": objectOf("", false),
	// "lastActivity": {"type": "string", "maxLength": 200, "x-openclaw-since": "2026.8"}
	"/TasksGetResult/properties/task/properties/lastActivity":         lastActivity,
	"/TasksListResult/properties/tasks/items/properties/lastActivity": lastActivity,
	// "diffStat": {"type": "object", "required": ["files", "added", "removed"], ..., "x-openclaw-since": "2026.8"}
	"/TasksGetResult/properties/task/properties/diffStat":         diffStat,
	"/TasksListResult/properties/tasks/items/properties/diffStat": diffStat,
	// "sortBy": {"type": "string", "enum": ["updatedAt", "endedAt"], "x-openclaw-since": "2026.8"}
	"/TasksListParams/properties/sortBy": func(v any) []string {
		if v != "updatedAt" && v != "endedAt" {
			return []string{"sortBy must be updatedAt or endedAt"}
		}
		return nil
	},
}

// lastActivity checks a task's lastActivity.
func lastActivity(v any) []string {
	s, ok := v.(string)
	if !ok || len([]rune(s)) > 200 {
		return []string{"lastActivity must be a string of at most 200 characters"}
	}
	return nil
}

// diffStat checks a task's diffStat.
func diffStat(v any) []string {
	o, ok := v.(*format.Object)
	if !ok {
		return []string{"diffStat must be an object"}
	}
	var problems []string
	for _, k := range o.Keys() {
		n, _ := o.Get(k)
		f, isNum := n.(float64)
		if !slices.Contains([]string{"files", "added", "removed"}, k) || !isNum || f < 0 || f != float64(int64(f)) {
			problems = append(problems, "diffStat."+k+" must be one of files, added, removed, a non-negative integer")
		}
	}
	for _, k := range []string{"files", "added", "removed"} {
		if !o.Has(k) {
			problems = append(problems, "diffStat."+k+" is required")
		}
	}
	return problems
}

// objectOf checks an object whose every value is of type typ ("" for any),
// and not empty when nonEmpty.
func objectOf(typ string, nonEmpty bool) func(v any) []string {
	return func(v any) []string {
		o, ok := v.(*format.Object)
		if !ok {
			return []string{"must be an object"}
		}
		var problems []string
		for _, k := range o.Keys() {
			val, _ := o.Get(k)
			s, isString := val.(string)
			switch typ {
			case "boolean":
				if _, isBool := val.(bool); !isBool {
					problems = append(problems, k+" must be a boolean")
				}
			case "string":
				if !isString || (nonEmpty && s == "") {
					problems = append(problems, k+" must be a non-empty string")
				}
			}
		}
		return problems
	}
}

// protoSchema is the vendored contract, compiled as far as the validator
// allows.
type protoSchema struct {
	defs    *format.Object
	methods *format.Object

	mu     sync.Mutex
	nodes  map[string]*vnode
	leaves map[string]bool
	// walked are the nodes this file walks itself (type, required names,
	// additionalProperties false, items) because a node under them cannot
	// be compiled.
	walked map[string]bool
}

// vnode validates a value against one schema node.
type vnode struct {
	ptr      string
	compiled *format.CompiledSchema
	leaf     bool
	// A node checked here: an object or an array.
	typ        string
	required   []string
	props      map[string]*vnode
	closed     bool // additionalProperties is false
	items      *vnode
	splitError string
}

var loadProtocol = sync.OnceValues(func() (*protoSchema, error) {
	data, err := os.ReadFile("testdata/protocol.schema.json")
	if err != nil {
		return nil, err
	}
	doc, err := format.DecodeJSON(data)
	if err != nil {
		return nil, err
	}
	root, ok := doc.(*format.Object)
	if !ok {
		return nil, fmt.Errorf("protocol.schema.json is not an object")
	}
	defs, _ := root.Get("definitions")
	methods, _ := root.Get("methods")
	d, ok1 := defs.(*format.Object)
	m, ok2 := methods.(*format.Object)
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("protocol.schema.json has no definitions or methods")
	}
	return &protoSchema{defs: d, methods: m, nodes: map[string]*vnode{}, leaves: map[string]bool{}, walked: map[string]bool{}}, nil
})

func protocol(t testing.TB) *protoSchema {
	t.Helper()
	ps, err := loadProtocol()
	if err != nil {
		t.Fatalf("load the protocol schema: %v", err)
	}
	return ps
}

// splittable are the keywords of a node this file can check itself.
var splittable = []string{"type", "properties", "required", "additionalProperties", "items", "description", "title", "default"}

// def returns the validator of one definition.
func (ps *protoSchema) def(name string) (*vnode, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if n := ps.nodes[name]; n != nil {
		return n, nil
	}
	raw, ok := ps.defs.Get(name)
	if !ok {
		return nil, fmt.Errorf("the protocol has no definition %s", name)
	}
	n := ps.build(raw, "/"+name)
	ps.nodes[name] = n
	return n, nil
}

func (ps *protoSchema) build(raw any, ptr string) *vnode {
	o, ok := raw.(*format.Object)
	if !ok {
		return &vnode{ptr: ptr, splitError: "schema node is not an object"}
	}
	if c, err := format.CompileSchema(o); err == nil {
		return &vnode{ptr: ptr, compiled: c}
	}
	n := &vnode{ptr: ptr}
	for _, k := range o.Keys() {
		if !slices.Contains(splittable, k) {
			n.leaf = true
		}
	}
	typ, _ := o.Get("type")
	n.typ, _ = typ.(string)
	if n.typ != "object" && n.typ != "array" {
		n.leaf = true
	}
	if ap, has := o.Get("additionalProperties"); has {
		b, isBool := ap.(bool)
		if !isBool {
			n.leaf = true
		}
		n.closed = isBool && !b
	}
	if n.leaf {
		ps.leaves[ptr] = true
		return n
	}
	ps.walked[ptr] = true
	if req, has := o.Get("required"); has {
		list, _ := req.([]any)
		for _, r := range list {
			s, _ := r.(string)
			n.required = append(n.required, s)
		}
	}
	if props, has := o.Get("properties"); has {
		po, _ := props.(*format.Object)
		n.props = map[string]*vnode{}
		for _, k := range po.Keys() {
			sub, _ := po.Get(k)
			n.props[k] = ps.build(sub, ptr+"/properties/"+k)
		}
	}
	if items, has := o.Get("items"); has {
		n.items = ps.build(items, ptr+"/items")
	}
	return n
}

// validate returns the problems of v, each prefixed with path.
func (n *vnode) validate(v any, path string) []string {
	switch {
	case n.splitError != "":
		return []string{path + ": " + n.splitError}
	case n.compiled != nil:
		problems, err := n.compiled.Validate(v, path)
		if err != nil {
			return []string{path + ": " + err.Error()}
		}
		return problems
	case n.leaf:
		check := leafChecks[n.ptr]
		if check == nil {
			return []string{path + ": no check for the contract node " + n.ptr}
		}
		var problems []string
		for _, p := range check(v) {
			problems = append(problems, path+": "+p)
		}
		return problems
	case n.typ == "array":
		list, ok := v.([]any)
		if !ok {
			return []string{path + ": must be an array"}
		}
		var problems []string
		for i, item := range list {
			problems = append(problems, n.items.validate(item, fmt.Sprintf("%s/%d", path, i))...)
		}
		return problems
	}
	o, ok := v.(*format.Object)
	if !ok {
		return []string{path + ": must be an object"}
	}
	var problems []string
	for _, r := range n.required {
		if !o.Has(r) {
			problems = append(problems, path+": "+r+" is required")
		}
	}
	for _, k := range o.Keys() {
		val, _ := o.Get(k)
		if sub := n.props[k]; sub != nil {
			problems = append(problems, sub.validate(val, path+"/"+k)...)
		} else if n.closed {
			problems = append(problems, path+": "+k+" is not allowed")
		}
	}
	return problems
}

// validateDef validates v against the named definition.
func (ps *protoSchema) validateDef(name string, v any, path string) []string {
	n, err := ps.def(name)
	if err != nil {
		return []string{path + ": " + err.Error()}
	}
	return n.validate(v, path)
}

// methodScope is the scope the contract's method table gives method.
func (ps *protoSchema) methodScope(method string) string {
	m, ok := ps.methods.Get(method)
	if !ok {
		return ""
	}
	o, _ := m.(*format.Object)
	if o == nil {
		return ""
	}
	s, _ := o.Get("scope")
	str, _ := s.(string)
	return str
}

// checkClientFrame validates a frame the client sent and returns its id,
// method and params.
func (ps *protoSchema) checkClientFrame(raw []byte) (problems []string, id, method string, params *format.Object) {
	v, err := format.DecodeJSON(raw)
	if err != nil {
		return []string{"client frame: " + err.Error()}, "", "", nil
	}
	problems = ps.validateDef("RequestFrame", v, "client frame")
	o, _ := v.(*format.Object)
	if o == nil {
		return problems, "", "", nil
	}
	idv, _ := o.Get("id")
	mv, _ := o.Get("method")
	id, _ = idv.(string)
	method, _ = mv.(string)
	pv, _ := o.Get("params")
	params, _ = pv.(*format.Object)
	def := paramsDef[method]
	if def == "" {
		return append(problems, "client frame: no params definition is mapped for method "+method), id, method, params
	}
	problems = append(problems, ps.validateDef(def, pv, "client frame "+method+" params")...)
	if scope := ps.methodScope(method); method != "connect" && !slices.Contains(scopes, scope) && (method != "agent" || scope != "dynamic") {
		problems = append(problems, "client frame: method "+method+" needs scope "+scope+", which the client does not ask for")
	}
	return problems, id, method, params
}

// checkServerFrame validates a frame the fake gateway sends. Method is the
// method of the request a response answers.
func (ps *protoSchema) checkServerFrame(raw []byte, method string) []string {
	v, err := format.DecodeJSON(raw)
	if err != nil {
		return []string{"server frame: " + err.Error()}
	}
	o, _ := v.(*format.Object)
	if o == nil {
		return []string{"server frame: not an object"}
	}
	typ, _ := o.Get("type")
	payload, hasPayload := o.Get("payload")
	switch typ {
	case "res":
		problems := ps.validateDef("ResponseFrame", v, "server frame")
		ok, _ := o.Get("ok")
		if ok != true || !hasPayload {
			return problems
		}
		if def := resultDef[method]; def != "" {
			return append(problems, ps.validateDef(def, payload, "server frame "+method+" payload")...)
		}
		switch method {
		case "agent", "agent.wait":
			return append(problems, checkRunAnswer(payload, "server frame "+method+" payload")...)
		case "sessions.list":
			return append(problems, checkSessionsListAnswer(payload, "server frame "+method+" payload")...)
		case "sessions.describe":
			return append(problems, checkDescribeAnswer(payload, "server frame "+method+" payload")...)
		case "sessions.abort":
			return append(problems, checkAbortAnswer(payload, "server frame "+method+" payload")...)
		}
		return append(problems, "server frame: no result definition is mapped for method "+method)
	case "event":
		problems := ps.validateDef("EventFrame", v, "server frame")
		name, _ := o.Get("event")
		switch name {
		case "connect.challenge":
			return append(problems, checkChallenge(payload)...)
		case "tick":
			return append(problems, ps.validateDef("TickEvent", payload, "server frame tick payload")...)
		}
		return append(problems, fmt.Sprintf("server frame: the fake sends no event %v", name))
	}
	return []string{fmt.Sprintf("server frame: unknown type %v", typ)}
}

// checkChallenge checks a connect.challenge payload, which the contract
// does not define: the protocol documentation gives it as a non-empty nonce
// and a non-negative integer ts.
func checkChallenge(v any) []string {
	o, _ := v.(*format.Object)
	if o == nil {
		return []string{"connect.challenge payload must be an object"}
	}
	var problems []string
	nonce, _ := o.Get("nonce")
	if s, _ := nonce.(string); s == "" {
		problems = append(problems, "connect.challenge nonce must be a non-empty string")
	}
	ts, _ := o.Get("ts")
	if f, ok := ts.(float64); !ok || f < 0 || f != float64(int64(f)) {
		problems = append(problems, "connect.challenge ts must be a non-negative integer")
	}
	return problems
}

// checkRunAnswer checks an agent or agent.wait answer, which the contract
// does not define: a non-empty runId and a status string.
func checkRunAnswer(v any, path string) []string {
	o, _ := v.(*format.Object)
	if o == nil {
		return []string{path + ": must be an object"}
	}
	var problems []string
	for _, k := range []string{"runId", "status"} {
		s, _ := o.Get(k)
		if str, _ := s.(string); str == "" {
			problems = append(problems, path+": "+k+" must be a non-empty string")
		}
	}
	return problems
}

// checkSessionsListAnswer checks a sessions.list answer, which the
// contract does not define: a sessions array of rows with a non-empty key,
// and an optional hasMore flag.
func checkSessionsListAnswer(v any, path string) []string {
	o, _ := v.(*format.Object)
	if o == nil {
		return []string{path + ": must be an object"}
	}
	rows, _ := o.Get("sessions")
	list, ok := rows.([]any)
	if !ok {
		return []string{path + ": sessions must be an array"}
	}
	var problems []string
	for i, r := range list {
		row, _ := r.(*format.Object)
		if row == nil {
			problems = append(problems, fmt.Sprintf("%s: sessions/%d must be an object", path, i))
			continue
		}
		if k, _ := row.Get("key"); k == nil || k == "" {
			problems = append(problems, fmt.Sprintf("%s: sessions/%d needs a key", path, i))
		}
	}
	if more, has := o.Get("hasMore"); has {
		if _, isBool := more.(bool); !isBool {
			problems = append(problems, path+": hasMore must be a boolean")
		}
	}
	return problems
}

// checkDescribeAnswer checks a sessions.describe answer, which the contract
// does not define: the gateway answers {session: null} for a session it
// does not have, else {session: row}, where the row's provider and model
// fields, when present, are strings.
func checkDescribeAnswer(v any, path string) []string {
	o, _ := v.(*format.Object)
	if o == nil {
		return []string{path + ": must be an object"}
	}
	if keys := o.Keys(); !slices.Equal(keys, []string{"session"}) {
		return []string{path + ": must hold session alone"}
	}
	s, _ := o.Get("session")
	if s == nil {
		return nil
	}
	row, _ := s.(*format.Object)
	if row == nil {
		return []string{path + ": session must be an object or null"}
	}
	var problems []string
	for _, k := range []string{"modelProvider", "model", "activeModelProvider", "activeModel"} {
		if val, has := row.Get(k); has {
			if _, isString := val.(string); !isString {
				problems = append(problems, path+": session."+k+" must be a string")
			}
		}
	}
	return problems
}

// checkAbortAnswer checks a sessions.abort answer, which the contract does
// not define: ok true, abortedRunId a string or null, and a status, which
// is "aborted" exactly when a run id is named.
func checkAbortAnswer(v any, path string) []string {
	o, _ := v.(*format.Object)
	if o == nil {
		return []string{path + ": must be an object"}
	}
	var problems []string
	if ok, _ := o.Get("ok"); ok != true {
		problems = append(problems, path+": ok must be true")
	}
	run, has := o.Get("abortedRunId")
	runID, isString := run.(string)
	if !has || (run != nil && (!isString || runID == "")) {
		problems = append(problems, path+": abortedRunId must be a non-empty string or null")
	}
	status, _ := o.Get("status")
	switch status {
	case "aborted":
		if runID == "" {
			problems = append(problems, path+": an aborted answer must name its run")
		}
	case "no-active-run":
		if run != nil {
			problems = append(problems, path+": no-active-run must name no run")
		}
	default:
		problems = append(problems, fmt.Sprintf("%s: status %v is not aborted or no-active-run", path, status))
	}
	return problems
}

func TestVendoredSchemaUnchanged(t *testing.T) {
	data, err := os.ReadFile("testdata/protocol.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != vendoredSchemaSHA256 {
		t.Fatalf("protocol.schema.json hash %s, want %s: the vendored contract changed", got, vendoredSchemaSHA256)
	}
}

// TestProtocolLeaves pins the contract nodes checked by hand rather than by
// the validator, for every definition the tests use.
func TestProtocolLeaves(t *testing.T) {
	ps := protocol(t)
	for _, name := range []string{"RequestFrame", "ResponseFrame", "EventFrame", "TickEvent"} {
		n, err := ps.def(name)
		if err != nil {
			t.Fatal(err)
		}
		if n.compiled == nil {
			t.Errorf("%s: not compiled whole by the validator", name)
		}
	}
	for _, name := range append(mapValues(paramsDef), mapValues(resultDef)...) {
		if _, err := ps.def(name); err != nil {
			t.Fatal(err)
		}
	}
	ps.mu.Lock()
	leaves := mapKeys(ps.leaves)
	walked := mapKeys(ps.walked)
	ps.mu.Unlock()
	if want := mapKeys(leafChecks); !slices.Equal(leaves, want) {
		t.Errorf("contract nodes checked by hand:\n got  %s\n want %s", strings.Join(leaves, "\n      "), strings.Join(want, "\n      "))
	}
	if !slices.Equal(walked, walkedNodes) {
		t.Errorf("contract nodes walked by this file:\n got  %s\n want %s", strings.Join(walked, "\n      "), strings.Join(walkedNodes, "\n      "))
	}
}

// walkedNodes are the nodes above the leaves: each is checked here for its
// type, its required names, no names beyond its properties (when its
// additionalProperties is false) and its items, and every property or item
// under it is compiled whole by the validator unless it is itself walked
// or a leaf.
var walkedNodes = []string{
	"/AgentParams",
	"/ConnectParams",
	"/HelloOk",
	"/HelloOk/properties/snapshot",
	"/HelloOk/properties/snapshot/properties/health",
	"/TasksGetResult",
	"/TasksGetResult/properties/task",
	"/TasksListParams",
	"/TasksListResult",
	"/TasksListResult/properties/tasks",
	"/TasksListResult/properties/tasks/items",
}

// TestProtocolValidatorRefuses shows the validation is not vacuous: frames
// that break the contract are reported, at each level.
func TestProtocolValidatorRefuses(t *testing.T) {
	ps := protocol(t)
	cases := []struct {
		name, frame, want string
	}{
		{"request without method", `{"type":"req","id":"1"}`, "method"},
		{"request with an extra field", `{"type":"req","id":"1","method":"tasks.get","params":{"taskId":"t"},"x":1}`, "x"},
		{"params against their definition", `{"type":"req","id":"1","method":"tasks.get","params":{}}`, "taskId"},
		{"connect with an unknown client id", `{"type":"req","id":"1","method":"connect","params":{"minProtocol":4,"maxProtocol":4,"client":{"id":"nope","version":"1","platform":"linux","mode":"cli"}}}`, "client/id"},
		{"connect with an unknown field", `{"type":"req","id":"1","method":"connect","params":{"minProtocol":4,"maxProtocol":4,"client":{"id":"cli","version":"1","platform":"linux","mode":"cli"},"bogus":true}}`, "bogus is not allowed"},
		{"connect missing client", `{"type":"req","id":"1","method":"connect","params":{"minProtocol":4,"maxProtocol":4}}`, "client is required"},
		{"connect with permissions not boolean", `{"type":"req","id":"1","method":"connect","params":{"minProtocol":4,"maxProtocol":4,"client":{"id":"cli","version":"1","platform":"linux","mode":"cli"},"permissions":{"a":1}}}`, "a must be a boolean"},
		{"an unmapped method", `{"type":"req","id":"1","method":"config.get","params":{}}`, "no params definition"},
		{"a ledger page over 500", `{"type":"req","id":"1","method":"tasks.list","params":{"sessionKey":"k","limit":501}}`, "limit"},
		{"a ledger sort the contract lacks", `{"type":"req","id":"1","method":"tasks.list","params":{"sortBy":"createdAt"}}`, "sortBy must be"},
		{"an abort with an unknown field", `{"type":"req","id":"1","method":"sessions.abort","params":{"key":"k","run":"r"}}`, "run"},
	}
	for _, c := range cases {
		problems, _, _, _ := ps.checkClientFrame([]byte(c.frame))
		if !strings.Contains(strings.Join(problems, "\n"), c.want) {
			t.Errorf("%s: problems %q, want one naming %q", c.name, problems, c.want)
		}
	}
	server := []struct {
		name, frame, method, want string
	}{
		{"hello-ok missing policy", `{"type":"res","id":"1","ok":true,"payload":{"type":"hello-ok","protocol":4,"server":{"version":"x","connId":"c"},"features":{"methods":[],"events":[]},"snapshot":{"presence":[],"health":{},"stateVersion":{"presence":0,"health":0},"uptimeMs":0},"auth":{"role":"operator","scopes":[]}}}`, "connect", "policy is required"},
		{"error without message", `{"type":"res","id":"1","ok":false,"error":{"code":"X"}}`, "tasks.get", "message"},
		{"challenge with a negative ts", `{"type":"event","event":"connect.challenge","payload":{"nonce":"n","ts":-1}}`, "", "ts must be"},
		{"tick without ts", `{"type":"event","event":"tick","payload":{}}`, "", "ts"},
		{"agent answer without runId", `{"type":"res","id":"1","ok":true,"payload":{"status":"accepted"}}`, "agent", "runId"},
		{"a ledger row with an unknown status", `{"type":"res","id":"1","ok":true,"payload":{"tasks":[{"id":"t","status":"lost"}]}}`, "tasks.list", "tasks/0/status"},
		{"a ledger page with an extra field", `{"type":"res","id":"1","ok":true,"payload":{"tasks":[],"more":true}}`, "tasks.list", "more is not allowed"},
		{"describe without session", `{"type":"res","id":"1","ok":true,"payload":{}}`, "sessions.describe", "session alone"},
		{"describe with a numeric model", `{"type":"res","id":"1","ok":true,"payload":{"session":{"model":1}}}`, "sessions.describe", "session.model"},
		{"describe with a string session", `{"type":"res","id":"1","ok":true,"payload":{"session":"s"}}`, "sessions.describe", "object or null"},
		{"describe answer not an object", `{"type":"res","id":"1","ok":true,"payload":[]}`, "sessions.describe", "must be an object"},
		{"abort aborted naming no run", `{"type":"res","id":"1","ok":true,"payload":{"ok":true,"abortedRunId":null,"status":"aborted"}}`, "sessions.abort", "must name its run"},
		{"abort with no run naming one", `{"type":"res","id":"1","ok":true,"payload":{"ok":true,"abortedRunId":"r","status":"no-active-run"}}`, "sessions.abort", "must name no run"},
		{"abort with another status", `{"type":"res","id":"1","ok":true,"payload":{"ok":false,"abortedRunId":1,"status":"x"}}`, "sessions.abort", "ok must be true"},
		{"abort answer not an object", `{"type":"res","id":"1","ok":true,"payload":"x"}`, "sessions.abort", "must be an object"},
		{"a ledger row's diffStat short", `{"type":"res","id":"1","ok":true,"payload":{"tasks":[{"id":"t","status":"running","diffStat":{"files":1}}]}}`, "tasks.list", "added is required"},
	}
	for _, c := range server {
		problems := ps.checkServerFrame([]byte(c.frame), c.method)
		if !strings.Contains(strings.Join(problems, "\n"), c.want) {
			t.Errorf("%s: problems %q, want one naming %q", c.name, problems, c.want)
		}
	}
}

// TestMethodScopes: every method the client calls needs only the scopes it
// asks for (agent's scope depends on its params; a model override would
// need operator.admin, and the client never sends one).
func TestMethodScopes(t *testing.T) {
	ps := protocol(t)
	for method := range paramsDef {
		if method == "connect" {
			continue
		}
		scope := ps.methodScope(method)
		if !slices.Contains(scopes, scope) && (method != "agent" || scope != "dynamic") {
			t.Errorf("%s needs %q", method, scope)
		}
	}
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func mapValues(m map[string]string) []string {
	vals := make([]string, 0, len(m))
	for _, v := range m {
		vals = append(vals, v)
	}
	return vals
}
