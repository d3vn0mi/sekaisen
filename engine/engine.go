// Package engine is the interpreter behind the pipeline format: it starts
// runs, dispatches turns, classifies their endings, retries, continues,
// pauses for usage limits, runs checks, actions, waits and gates, cancels,
// and settles a restart, writing every change to the store's transition
// log.
//
// Every change runs in one store transaction, and the events it makes are
// delivered only once that transaction has committed. Harness and host
// calls happen between transactions, never inside one. Nothing the engine
// keeps outside the store is needed for correctness: a new engine on the
// same store carries on where the last one stopped.
package engine

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
)

// The defaults of Options.
const (
	DefaultTickInterval = 5 * time.Second
	DefaultCallTimeout  = 30 * time.Second
	DefaultConcurrency  = 4
)

// DefinitionSource is where the engine finds the definition a new run
// starts on. A run already started stays on the version it was pinned to.
type DefinitionSource interface {
	// Current is the version a new run of the pipeline starts on, if one is
	// loaded.
	Current(pipelineID string) (*format.Loaded, bool)
}

// Options configure an engine. Store is always required; Harness and
// Definitions are required unless CompletionOnly.
type Options struct {
	Store       store.Store
	Harness     adapter.Harness
	Registry    *host.Registry // an empty registry when nil
	Definitions DefinitionSource
	// Clock is SystemClock() when nil.
	Clock Clock
	// TickInterval is the time between ticks of Run; 5s when zero.
	TickInterval time.Duration
	// CompletionOnly runs the engine for completions only: no tick, no
	// turns started, no token secret.
	CompletionOnly bool
	// TokenSecret is what each attempt's completion token is derived from:
	// at least 32 bytes, kept out of the store. Only a dispatching engine
	// uses it. When nil, a dispatching engine uses a random secret held in
	// memory, so a turn resent after a restart carries a new token under a
	// new turn key.
	TokenSecret []byte
	// CallTimeout bounds every harness call and host function; 30s when
	// zero.
	CallTimeout time.Duration
	// Concurrency is how many calls one tick pass makes at once; 4 when
	// zero.
	Concurrency int
	// NewID returns a new id for prefix "r" (a run) or "s" (a stage run),
	// prefix and underscore included. Random ids when nil.
	NewID func(prefix string) string
	// OnError receives what the engine could not do and carried on past:
	// msg is one line, err the error behind it when there is one. When nil,
	// the message goes to stderr, prefixed "sekaisen: ". A handler that
	// panics is ignored.
	OnError func(msg string, err error)
}

// Engine runs pipelines on a store. It is safe for concurrent use.
type Engine struct {
	store          store.Store
	harness        adapter.Harness
	registry       *host.Registry
	definitions    DefinitionSource
	clock          Clock
	tickInterval   time.Duration
	completionOnly bool
	// secret is nil on a completion-only engine, which derives no token.
	secret      []byte
	callTimeout time.Duration
	concurrency int
	newID       func(prefix string) string
	onError     func(msg string, err error)

	pins      *pins
	listeners listeners
}

// New checks o and returns an engine. The errors are about o itself.
func New(o Options) (*Engine, error) {
	if o.Store == nil {
		return nil, errors.New("engine: Options.Store is required")
	}
	if !o.CompletionOnly && o.Harness == nil {
		return nil, errors.New("engine: Options.Harness is required unless CompletionOnly")
	}
	if !o.CompletionOnly && o.Definitions == nil {
		return nil, errors.New("engine: Options.Definitions is required unless CompletionOnly")
	}
	if o.TickInterval < 0 {
		return nil, fmt.Errorf("engine: Options.TickInterval must not be negative (%s)", o.TickInterval)
	}
	if o.CallTimeout < 0 {
		return nil, fmt.Errorf("engine: Options.CallTimeout must not be negative (%s)", o.CallTimeout)
	}
	if o.Concurrency < 0 {
		return nil, fmt.Errorf("engine: Options.Concurrency must be a positive integer (%d)", o.Concurrency)
	}
	if o.TokenSecret != nil && len(o.TokenSecret) < token.MinSecretBytes {
		return nil, fmt.Errorf("engine: Options.TokenSecret must be at least %d bytes (%d)",
			token.MinSecretBytes, len(o.TokenSecret))
	}

	e := &Engine{
		store:          o.Store,
		harness:        o.Harness,
		registry:       o.Registry,
		definitions:    o.Definitions,
		clock:          o.Clock,
		tickInterval:   o.TickInterval,
		completionOnly: o.CompletionOnly,
		callTimeout:    o.CallTimeout,
		concurrency:    o.Concurrency,
		newID:          o.NewID,
		onError:        o.OnError,
		pins:           newPins(),
	}
	if e.registry == nil {
		e.registry = host.NewRegistry()
	}
	if e.clock == nil {
		e.clock = SystemClock()
	}
	if e.tickInterval == 0 {
		e.tickInterval = DefaultTickInterval
	}
	if e.callTimeout == 0 {
		e.callTimeout = DefaultCallTimeout
	}
	if e.concurrency == 0 {
		e.concurrency = DefaultConcurrency
	}
	if e.newID == nil {
		e.newID = randomID
	}
	if e.onError == nil {
		e.onError = toStderr
	}
	switch {
	case o.CompletionOnly:
	case o.TokenSecret != nil:
		e.secret = bytes.Clone(o.TokenSecret)
	default:
		e.secret = make([]byte, token.MinSecretBytes)
		_, _ = rand.Read(e.secret) // never fails: Read crashes the program instead
	}
	return e, nil
}

// The kinds of error StartRun, Cancel, ResolveGate and Status return. Each
// error wraps one of them, and its text is the reference's own.
var (
	ErrUnknownRun = errors.New("unknown run")
	ErrRunEnded   = errors.New("run already ended")
	ErrGate       = errors.New("gate refused")
	ErrInvalid    = errors.New("invalid request")
)

// callError is an error of a public call: its text is the message the
// caller sees, word for word, and it wraps the kind of refusal.
type callError struct {
	kind error
	text string
}

func (e *callError) Error() string { return e.text }
func (e *callError) Unwrap() error { return e.kind }

// refuse is an error of kind whose text is the formatted message.
func refuse(kind error, msg string, args ...any) error {
	return &callError{kind: kind, text: fmt.Sprintf(msg, args...)}
}

// report hands what the engine carried on past to OnError. A handler that
// panics is ignored: its failure is its own.
func (e *Engine) report(msg string, err error) {
	defer func() { _ = recover() }() // the handler's panic is its own; the engine carries on
	e.onError(msg, err)
}

func toStderr(msg string, err error) {
	if err != nil && err.Error() != msg {
		msg += ": " + err.Error()
	}
	_, _ = fmt.Fprintln(os.Stderr, "sekaisen: "+msg) // nowhere left to report a failed write
}

// crockford is Crockford's base 32; 32 letters divide 256 evenly.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// randomID is prefix, an underscore and 12 random Crockford base-32
// characters.
func randomID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:]) // never fails: Read crashes the program instead
	out := make([]byte, 0, len(prefix)+1+len(b))
	out = append(out, prefix...)
	out = append(out, '_')
	for _, c := range b {
		out = append(out, crockford[c&31])
	}
	return string(out)
}
