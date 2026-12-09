// Package format loads pipeline definitions.
//
// The integer fields of a definition are Go ints, so a number in an
// integer position must fit an int, or the load reports it out of range.
// The module assumes a 64-bit platform, where that range is int64's.
package format

import (
	"bytes"
	"encoding/json"
	"iter"
	"slices"
	"strconv"
	"time"
)

// Definition is the normalised pipeline definition: defaults applied,
// durations parsed, field shorthands turned into schemas. It is empty, never
// nil, when the file does not parse or fails the schema.
//
// Optional values the file may leave out are pointers, so that a value
// written as zero ("", false, 0s) stays apart from one not written.
type Definition struct {
	Format  int // always 1
	ID      string
	Title   *string
	Version int
	// Inputs is the schema of the run's inputs, as written.
	Inputs   *Schema
	Defaults *Defaults // nil when the file has no defaults
	// Providers is the provider policy; "fleet" when the file gives none.
	Providers Providers
	Start     string
	// Supervisor is the stage failures and hand-offs go to; nil when the
	// file names none.
	Supervisor *Supervisor
	// Stages in the order the file lists them.
	Stages   Map[Stage]
	OnCancel *string
	// Extensions holds the file's x- keys, which the core ignores.
	Extensions *Object
}

// Supervisor is a pipeline's supervisor: the agent stage the run enters
// when a stage fails and its own definition says nothing more specific, or
// when a target hands off to it.
type Supervisor struct {
	Stage string
	// Max is how many hand-offs one run may make; 5 when not written.
	Max int
}

// DefaultSupervisorMax is a supervisor's Max when the file gives none.
const DefaultSupervisorMax = 5

// The two targets that name no stage of their own. Every other target is a
// stage id.
const (
	// TargetSupervisor leads to the pipeline's supervisor stage.
	TargetSupervisor = "$supervisor"
	// TargetResume leads back to the stage that handed off to the
	// supervisor most recently.
	TargetResume = "$resume"
)

// IsSupervisorTarget reports whether the target s is $supervisor.
func IsSupervisorTarget(s string) bool { return s == TargetSupervisor }

// IsResumeTarget reports whether the target s is $resume.
func IsResumeTarget(s string) bool { return s == TargetResume }

// Defaults are the pipeline's defaults as written.
type Defaults struct {
	Deadline *time.Duration
	// Retry as written: without On, each stage gets its own type's default On.
	Retry    *RetrySpec
	Priority *int
}

// RetrySpec is a retry as the file writes it. On is nil when the file
// leaves it out.
type RetrySpec struct {
	Max int
	On  []RetryEnding
}

// RetryPolicy is a stage's retry once defaults are applied.
type RetryPolicy struct {
	Max int
	On  []RetryEnding
}

// RetryEnding is an ending the engine classifies itself; only these can be
// retried.
type RetryEnding string

// The retryable endings.
const (
	RetryNoResult  RetryEnding = "no_result"
	RetryLost      RetryEnding = "lost"
	RetryTimeout   RetryEnding = "timeout"
	RetryTurnError RetryEnding = "turn_error"
)

// ProviderPolicy names how a pipeline's turns may use providers.
type ProviderPolicy string

// The provider policies.
const (
	PolicyFleet        ProviderPolicy = "fleet"
	PolicySubscription ProviderPolicy = "subscription"
	PolicyAllow        ProviderPolicy = "allow" // only the providers in Allow
)

// Providers is a pipeline's provider policy.
type Providers struct {
	Policy ProviderPolicy
	Allow  []string // for PolicyAllow
}

// Schema is a JSON Schema exactly as the file writes it, keys in order. A
// field shorthand is turned into such a schema.
type Schema = Object

// Outcome is one declared outcome of an agent or gate stage.
type Outcome struct {
	Fields *Schema // nil when the outcome has no fields
	Next   Next
}

// Next is where an outcome leads: either one stage (Stage, the `next: id`
// form) or ordered branches ending with an unconditional one (Branches, the
// list form). Exactly one of the two is set.
type Next struct {
	Stage    string
	Branches []Branch
}

// Branch is one branch of a list-form Next.
type Branch struct {
	If *string // the guard; nil for an unconditional branch
	To string
}

// Stage is one stage of a definition: *AgentStage, *GateStage, *CheckStage,
// *ActionStage, *WaitStage or *EndStage. No other type implements it.
type Stage interface {
	// Type is the stage's type as the file writes it, such as "agent".
	Type() string
	isStage()
	appendJSON(b []byte) ([]byte, error)
}

// AgentStage hands work to an agent.
type AgentStage struct {
	Agent   string
	Session Session // SessionRun when not written
	Brief   string
	// Deadline is the wall-clock budget for one attempt; nil means none.
	Deadline *time.Duration
	Turns    Turns
	Retry    RetryPolicy
	Requires *Requires
	Deploys  *bool
	// OnExhausted is where the stage goes when its retries run out.
	OnExhausted *string
	Outcomes    Map[Outcome]
}

// Turns bounds an agent stage's turns.
type Turns struct {
	Max int            // 1 when not written
	Cap *time.Duration // the cap on one turn; nil when not written
}

// Requires lists what an agent stage needs from the harness.
type Requires struct {
	Tools []string
}

// GateStage waits for an operator's decision or a polled fact.
type GateStage struct {
	Who    Who // WhoOperator, or empty for a poll gate
	Poll   *Poll
	Prompt *string
	// Timeout is counted from when the gate is entered.
	Timeout   time.Duration
	OnTimeout OnTimeout
	Outcomes  Map[Outcome]
}

// Poll is a gate's polled fact.
type Poll struct {
	Fact  string
	Every time.Duration
}

// OnTimeout is what happens once a gate's timeout passes. With Next set the
// gate takes that edge; otherwise it reminds, first at the timeout and then
// once every Remind, and keeps waiting.
type OnTimeout struct {
	Next   string
	Remind time.Duration
}

// CheckStage asks a host check for an outcome.
type CheckStage struct {
	Check    string
	Outcomes Map[string] // outcome -> next stage
}

// ActionStage runs a host action.
type ActionStage struct {
	Action      string
	Next        string
	Retry       RetryPolicy
	OnExhausted *string
}

// WaitStage waits for a time span or until an instant.
type WaitStage struct {
	For *time.Duration
	// Until is a placeholder template that renders to an ISO 8601 date and
	// time with a UTC offset, such as 2026-03-01T09:00:00Z; empty when the
	// stage waits For.
	Until string
	Next  string
}

// EndStage ends the run.
type EndStage struct {
	Status EndStatus
}

// Session says which session an agent stage's turns run in.
type Session string

// The sessions.
const (
	SessionRun     Session = "run"     // one session per run
	SessionProject Session = "project" // one session per project, shared by its runs
)

// Who names who decides an operator gate.
type Who string

// WhoOperator is the only decider the format has.
const WhoOperator Who = "operator"

// EndStatus is the status an end stage ends the run with.
type EndStatus string

// The end statuses.
const (
	EndCompleted EndStatus = "completed"
	EndFailed    EndStatus = "failed"
	EndCanceled  EndStatus = "canceled"
)

// Type implements Stage.
func (*AgentStage) Type() string { return "agent" }

// Type implements Stage.
func (*GateStage) Type() string { return "gate" }

// Type implements Stage.
func (*CheckStage) Type() string { return "check" }

// Type implements Stage.
func (*ActionStage) Type() string { return "action" }

// Type implements Stage.
func (*WaitStage) Type() string { return "wait" }

// Type implements Stage.
func (*EndStage) Type() string { return "end" }

func (*AgentStage) isStage()  {}
func (*GateStage) isStage()   {}
func (*CheckStage) isStage()  {}
func (*ActionStage) isStage() {}
func (*WaitStage) isStage()   {}
func (*EndStage) isStage()    {}

// Map is a string-keyed map that keeps its keys in insertion order. The zero
// value is an empty map ready to use.
type Map[V any] struct {
	keys []string
	vals map[string]V
}

// Len is the number of keys.
func (m *Map[V]) Len() int { return len(m.keys) }

// Keys returns the keys in order.
func (m *Map[V]) Keys() []string { return slices.Clone(m.keys) }

// Get returns the value of key k and whether it is present.
func (m *Map[V]) Get(k string) (V, bool) {
	v, ok := m.vals[k]
	return v, ok
}

// Set sets key k to v; a new key goes last, an existing one keeps its place.
func (m *Map[V]) Set(k string, v V) {
	if m.vals == nil {
		m.vals = map[string]V{}
	}
	if _, ok := m.vals[k]; !ok {
		m.keys = append(m.keys, k)
	}
	m.vals[k] = v
}

// All yields the entries in order.
func (m *Map[V]) All() iter.Seq2[string, V] {
	return func(yield func(string, V) bool) {
		for _, k := range m.keys {
			if !yield(k, m.vals[k]) {
				return
			}
		}
	}
}

// Loaded is a definition together with where it came from.
type Loaded struct {
	File     string            // absolute path
	Dir      string            // directory of File
	Def      *Definition       // empty, never nil, when the file does not load
	Hash     string            // hex SHA-256 of the file and its briefs
	Briefs   map[string]string // brief path as written -> text
	Problems []string
	// Source is the pipeline file's bytes, a copy of what was read, kept
	// whether or not the file loads: with BriefBytes it is what Hash is
	// taken over, so a run pinned to a definition can load it again.
	Source []byte
	// BriefBytes holds each brief's bytes as read, by the same paths as
	// Briefs. Briefs decodes them as UTF-8, a bad sequence as U+FFFD, while
	// Hash is taken over these bytes, so only they load again to the same
	// hash.
	BriefBytes map[string][]byte
}

// MarshalJSON writes the definition with the keys and key order of the
// reference implementation's definition object, durations in milliseconds.
// Through encoding/json the output gets HTML-escaped; JSON writes it exactly.
func (d *Definition) MarshalJSON() ([]byte, error) {
	return d.appendJSON(nil)
}

// JSON writes the definition as the reference implementation does with
// JSON.stringify(def, null, 2): two-space indentation, keys in its order,
// durations in milliseconds, and no escaping beyond what JSON requires.
func (d *Definition) JSON() ([]byte, error) {
	compact, err := d.appendJSON(nil)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, compact, "", "  "); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (d *Definition) appendJSON(b []byte) ([]byte, error) {
	w := objectWriter{b: b}
	w.number("format", float64(d.Format))
	w.string("id", d.ID)
	w.number("version", float64(d.Version))
	w.key("providers")
	if d.Providers.Policy == PolicyAllow {
		p := objectWriter{b: w.b}
		p.strings("allow", d.Providers.Allow)
		w.b, w.err = p.end(w.err)
	} else {
		w.b = appendString(w.b, string(d.Providers.Policy))
	}
	w.string("start", d.Start)
	if d.Supervisor != nil {
		w.key("supervisor")
		sv := objectWriter{b: w.b}
		sv.string("stage", d.Supervisor.Stage)
		sv.number("max", float64(d.Supervisor.Max))
		w.b, w.err = sv.end(w.err)
	}
	w.key("stages")
	{
		s := objectWriter{b: w.b}
		for id, st := range d.Stages.All() {
			s.key(id)
			if s.err == nil {
				s.b, s.err = st.appendJSON(s.b)
			}
		}
		w.b, w.err = s.end(w.err)
	}
	if d.Extensions == nil {
		w.raw("extensions", "{}")
	} else {
		w.value("extensions", d.Extensions)
	}
	if d.Title != nil {
		w.string("title", *d.Title)
	}
	if d.Inputs != nil {
		w.value("inputs", d.Inputs)
	}
	if df := d.Defaults; df != nil {
		w.key("defaults")
		o := objectWriter{b: w.b}
		if df.Deadline != nil {
			o.duration("deadline", *df.Deadline)
		}
		if df.Retry != nil {
			o.key("retry")
			r := objectWriter{b: o.b}
			r.number("max", float64(df.Retry.Max))
			if df.Retry.On != nil {
				r.endings("on", df.Retry.On)
			}
			o.b, o.err = r.end(o.err)
		}
		if df.Priority != nil {
			o.number("priority", float64(*df.Priority))
		}
		w.b, w.err = o.end(w.err)
	}
	if d.OnCancel != nil {
		w.string("onCancel", *d.OnCancel)
	}
	return w.end(nil)
}

func (s *AgentStage) appendJSON(b []byte) ([]byte, error) {
	w := objectWriter{b: b}
	w.string("type", s.Type())
	w.string("agent", s.Agent)
	w.string("session", string(s.Session))
	w.string("brief", s.Brief)
	w.key("turns")
	t := objectWriter{b: w.b}
	t.number("max", float64(s.Turns.Max))
	if s.Turns.Cap != nil {
		t.duration("capMs", *s.Turns.Cap)
	}
	w.b, w.err = t.end(w.err)
	w.retry("retry", s.Retry)
	w.outcomes("outcomes", &s.Outcomes)
	if s.Deadline != nil {
		w.duration("deadline", *s.Deadline)
	}
	if s.Requires != nil {
		w.key("requires")
		r := objectWriter{b: w.b}
		r.strings("tools", s.Requires.Tools)
		w.b, w.err = r.end(w.err)
	}
	if s.Deploys != nil {
		w.bool("deploys", *s.Deploys)
	}
	if s.OnExhausted != nil {
		w.string("onExhausted", *s.OnExhausted)
	}
	return w.end(nil)
}

func (s *GateStage) appendJSON(b []byte) ([]byte, error) {
	w := objectWriter{b: b}
	w.string("type", s.Type())
	w.duration("timeout", s.Timeout)
	w.key("onTimeout")
	ot := objectWriter{b: w.b}
	if s.OnTimeout.Next != "" {
		ot.string("next", s.OnTimeout.Next)
	} else {
		ot.duration("remind", s.OnTimeout.Remind)
	}
	w.b, w.err = ot.end(w.err)
	w.outcomes("outcomes", &s.Outcomes)
	if s.Who != "" {
		w.string("who", string(s.Who))
	}
	if s.Poll != nil {
		w.key("poll")
		p := objectWriter{b: w.b}
		p.string("fact", s.Poll.Fact)
		p.duration("every", s.Poll.Every)
		w.b, w.err = p.end(w.err)
	}
	if s.Prompt != nil {
		w.string("prompt", *s.Prompt)
	}
	return w.end(nil)
}

func (s *CheckStage) appendJSON(b []byte) ([]byte, error) {
	w := objectWriter{b: b}
	w.string("type", s.Type())
	w.string("check", s.Check)
	w.key("outcomes")
	o := objectWriter{b: w.b}
	for name, next := range s.Outcomes.All() {
		o.string(name, next)
	}
	w.b, w.err = o.end(w.err)
	return w.end(nil)
}

func (s *ActionStage) appendJSON(b []byte) ([]byte, error) {
	w := objectWriter{b: b}
	w.string("type", s.Type())
	w.string("action", s.Action)
	w.string("next", s.Next)
	w.retry("retry", s.Retry)
	if s.OnExhausted != nil {
		w.string("onExhausted", *s.OnExhausted)
	}
	return w.end(nil)
}

func (s *WaitStage) appendJSON(b []byte) ([]byte, error) {
	w := objectWriter{b: b}
	w.string("type", s.Type())
	w.string("next", s.Next)
	if s.For != nil {
		w.duration("for", *s.For)
	}
	if s.Until != "" {
		w.string("until", s.Until)
	}
	return w.end(nil)
}

func (s *EndStage) appendJSON(b []byte) ([]byte, error) {
	w := objectWriter{b: b}
	w.string("type", s.Type())
	w.string("status", string(s.Status))
	return w.end(nil)
}

// objectWriter appends one JSON object member by member. The first error
// sticks and is returned by end.
type objectWriter struct {
	b   []byte
	n   int
	err error
}

func (w *objectWriter) key(k string) {
	if w.n == 0 {
		w.b = append(w.b, '{')
	} else {
		w.b = append(w.b, ',')
	}
	w.n++
	w.b = appendString(w.b, k)
	w.b = append(w.b, ':')
}

// end closes the object and returns it with outer, the enclosing writer's
// error, if that is set, else this writer's own.
func (w *objectWriter) end(outer error) ([]byte, error) {
	if w.n == 0 {
		w.b = append(w.b, '{')
	}
	w.b = append(w.b, '}')
	if outer != nil {
		return w.b, outer
	}
	return w.b, w.err
}

func (w *objectWriter) raw(k, text string) {
	w.key(k)
	w.b = append(w.b, text...)
}

func (w *objectWriter) string(k, v string) {
	w.key(k)
	w.b = appendString(w.b, v)
}

func (w *objectWriter) number(k string, v float64) {
	w.key(k)
	w.b = appendNumber(w.b, v)
}

func (w *objectWriter) bool(k string, v bool) {
	w.raw(k, strconv.FormatBool(v))
}

// duration writes d in milliseconds.
func (w *objectWriter) duration(k string, d time.Duration) {
	w.number(k, float64(d.Milliseconds()))
}

func (w *objectWriter) strings(k string, list []string) {
	w.key(k)
	w.b = append(w.b, '[')
	for i, s := range list {
		if i > 0 {
			w.b = append(w.b, ',')
		}
		w.b = appendString(w.b, s)
	}
	w.b = append(w.b, ']')
}

func (w *objectWriter) endings(k string, list []RetryEnding) {
	w.key(k)
	w.b = append(w.b, '[')
	for i, e := range list {
		if i > 0 {
			w.b = append(w.b, ',')
		}
		w.b = appendString(w.b, string(e))
	}
	w.b = append(w.b, ']')
}

func (w *objectWriter) value(k string, v any) {
	w.key(k)
	if w.err != nil {
		return
	}
	w.b, w.err = appendValue(w.b, v)
}

func (w *objectWriter) retry(k string, r RetryPolicy) {
	w.key(k)
	o := objectWriter{b: w.b}
	o.number("max", float64(r.Max))
	o.endings("on", r.On)
	w.b, w.err = o.end(w.err)
}

func (w *objectWriter) outcomes(k string, m *Map[Outcome]) {
	w.key(k)
	o := objectWriter{b: w.b}
	for name, oc := range m.All() {
		o.key(name)
		e := objectWriter{b: o.b}
		e.key("next")
		if oc.Next.Branches == nil {
			e.b = appendString(e.b, oc.Next.Stage)
		} else {
			e.b = append(e.b, '[')
			for i, br := range oc.Next.Branches {
				if i > 0 {
					e.b = append(e.b, ',')
				}
				bw := objectWriter{b: e.b}
				if br.If != nil {
					bw.string("if", *br.If)
				}
				bw.string("to", br.To)
				e.b, e.err = bw.end(e.err)
			}
			e.b = append(e.b, ']')
		}
		if oc.Fields != nil {
			e.value("fields", oc.Fields)
		}
		o.b, o.err = e.end(o.err)
	}
	w.b, w.err = o.end(w.err)
}
