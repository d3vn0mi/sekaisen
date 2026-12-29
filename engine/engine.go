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
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/internal/brief"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/scheduler"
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
	// zero. It also sets the reservation lease, three call timeouts (90s at
	// the default): how long a crashed or abandoned reservation waits before
	// any engine resends it. Engines on different hosts need clocks within
	// one call timeout of each other, since the lease is compared with each
	// engine's own clock.
	CallTimeout time.Duration
	// Concurrency is how many calls one tick pass makes at once; 4 when
	// zero.
	Concurrency int
	// Scheduler decides which submitted agent stage runs start a turn;
	// scheduler.Default() when nil: one working stage run per agent per
	// session key, and no more turns in flight than the harness's lanes.
	Scheduler Scheduler
	// NewID returns a new id for prefix "r" (a run) or "s" (a stage run),
	// prefix and underscore included. Random ids when nil.
	NewID func(prefix string) string
	// OnError receives what the engine could not do and carried on past:
	// msg is one line, err the error behind it when there is one. When nil,
	// the message goes to stderr, prefixed "sekaisen: ". A handler that
	// panics is ignored.
	OnError func(msg string, err error)
	// CompletionTools names the tools an agent reports through; the brief's
	// footer tells the agent to call them and the harness is handed them
	// with each turn. An empty name is "stage_complete" or "stage_progress".
	// A name must match ^[A-Za-z0-9_.:-]{1,64}$.
	CompletionTools CompletionTools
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
	// completionTools are the names the footer and the harness get.
	completionTools brief.Tools
	// secret is nil on a completion-only engine, which derives no token.
	secret      []byte
	callTimeout time.Duration
	concurrency int
	scheduler   Scheduler
	newID       func(prefix string) string
	onError     func(msg string, err error)

	pins      *pins
	listeners listeners

	// The harness's capabilities, once read, and the read in flight.
	capsMu      sync.Mutex
	caps        adapter.Capabilities
	capsKnown   bool
	capsReading *capsRead

	// aborting holds the harness turns an abort is being asked for now.
	abortMu  sync.Mutex
	aborting map[string]bool

	// answering holds the stage runs an answer is being sent to now, by id:
	// a second answer to one of them is refused, not sent, and the turn
	// pass does not take one the harness reports running as answered
	// outside sekaisen.
	answering sync.Map

	// capReported is whether the agent pass last went past its page cap,
	// and said so.
	capReported atomic.Bool

	// recon is the start-up reconciliation's state.
	recon reconciliation

	// ticking is the pass in flight, which a concurrent Tick shares.
	tickMu  sync.Mutex
	ticking *pass
	// lastTick is when the last pass ended, by the engine's clock, and
	// lastTickWall by the wall clock; zero before the first. Guarded by
	// tickMu.
	lastTick     time.Time
	lastTickWall time.Time
	// wake holds one request for Run to tick at once.
	wake chan struct{}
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

	tools, err := checkCompletionTools(o.CompletionTools)
	if err != nil {
		return nil, err
	}

	e := &Engine{
		completionTools: tools,
		store:           o.Store,
		harness:         o.Harness,
		registry:        o.Registry,
		definitions:     o.Definitions,
		clock:           o.Clock,
		tickInterval:    o.TickInterval,
		completionOnly:  o.CompletionOnly,
		callTimeout:     o.CallTimeout,
		concurrency:     o.Concurrency,
		scheduler:       o.Scheduler,
		newID:           o.NewID,
		onError:         o.OnError,
		pins:            newPins(),
		aborting:        map[string]bool{},
		wake:            make(chan struct{}, 1),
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
	if e.scheduler == nil {
		e.scheduler = scheduler.Default()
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

// The kinds of error StartRun, Cancel, ResolveGate, AnswerTurn and Status
// return. Each error wraps one of them, and its text is the reference's
// own.
var (
	ErrUnknownRun = errors.New("unknown run")
	ErrRunEnded   = errors.New("run already ended")
	ErrGate       = errors.New("gate refused")
	ErrTurn       = errors.New("answer refused")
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

// reportFailure hands a failed unit of tick work to OnError. A race lost
// to another engine (store.ErrConflict) is not a failure: the row is read
// again on the next tick.
func (e *Engine) reportFailure(err error) {
	if lostRace(err) {
		return
	}
	e.report(errorText(err), err)
}

// lostRace reports whether err is a compare-and-set lost to another writer.
func lostRace(err error) bool { return errors.Is(err, store.ErrConflict) }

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

// pass is one pass of the tick over the work, shared by the Tick calls
// made while it runs.
type pass struct {
	done chan struct{}
	err  error
}

// Run reconciles the store (see Reconcile), then ticks at once and every
// TickInterval until ctx ends, and returns nil then. A reconciliation that
// fails returns its error before any tick; a tick that fails is reported
// through OnError and the next one runs on time. A completion-only engine
// has nothing to run: Run returns at once.
func (e *Engine) Run(ctx context.Context) error {
	if e.completionOnly {
		return nil
	}
	if err := e.Reconcile(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	t := time.NewTicker(e.tickInterval)
	defer t.Stop()
	for {
		if err := e.Tick(ctx); err != nil && ctx.Err() == nil {
			e.reportFailure(err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-e.wake:
		}
	}
}

// Wake asks Run for a pass now rather than at the next interval, for work
// just committed, such as a run StartRun created. A pass in flight may
// have read the work before the commit, so Run makes one more pass after
// it. Wake never blocks; wakes made before that pass starts are one. With
// no Run loop going, it does nothing.
func (e *Engine) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// LastTick is when the last pass of Tick ended, by the engine's clock,
// whether it did all its work or not; zero before the first. A host reads
// how long ago it was to see that the engine is still ticking.
func (e *Engine) LastTick() time.Time {
	e.tickMu.Lock()
	defer e.tickMu.Unlock()
	return e.lastTick
}

// TickAge is how long ago, by the wall clock, the last pass of Tick ended,
// whatever the engine's clock says; false before the first.
func (e *Engine) TickAge() (time.Duration, bool) {
	e.tickMu.Lock()
	defer e.tickMu.Unlock()
	if e.lastTickWall.IsZero() {
		return 0, false
	}
	return time.Since(e.lastTickWall), true
}

// Tick makes one pass over the work: the agent turns in flight, then the
// checks, actions, waits and gates whose time has come, then the agent
// stage runs that may start a turn, then the aborts still due. A call made
// while a pass is in flight shares that pass and returns its error, or its
// own ctx's error if ctx ends first. A completion-only engine does nothing.
//
// What one stage run could not do is reported through OnError and does
// not stop the pass; the error is the store's, met reading the work, or
// ctx's once it ends. A pass cut short by ctx leaves every stage run as
// its last transaction did, and the next pass carries on.
func (e *Engine) Tick(ctx context.Context) error {
	if e.completionOnly {
		return nil
	}
	e.tickMu.Lock()
	if p := e.ticking; p != nil {
		e.tickMu.Unlock()
		select {
		case <-p.done:
			return p.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	p := &pass{done: make(chan struct{})}
	e.ticking = p
	e.tickMu.Unlock()
	defer func() {
		e.tickMu.Lock()
		e.ticking = nil
		e.lastTick, e.lastTickWall = e.clock.Now(), time.Now()
		e.tickMu.Unlock()
		close(p.done)
	}()
	p.err = e.walk(ctx)
	return p.err
}

// walk is one pass. Turns in flight come first, so a continuation or
// retry they submit is dispatched in the same pass; then the stages the
// tick runs itself, which need nothing from the harness; then the agent
// dispatch; then, last, so a harness slow to abort cannot hold up the work
// before, the aborts still due. Without the harness's capabilities,
// deadlines are still enforced and the stages still run; turn ends,
// dispatch and aborts wait for them.
func (e *Engine) walk(ctx context.Context) error {
	// A reconciliation in progress settles the start-up turns first.
	if err := e.awaitReconcile(ctx); err != nil {
		return err
	}
	if err := e.pruneSettled(ctx); err != nil {
		return err
	}
	var known *adapter.Capabilities
	caps, capsErr := e.capabilities(ctx)
	if capsErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Clipped, and without the error itself, so no handler sees more.
		e.report(harnessText(errorText(capsErr), ""), nil)
	} else {
		known = &caps
	}
	if err := e.observeTurns(ctx, known); err != nil {
		return err
	}
	if err := e.runStages(ctx); err != nil {
		return err
	}
	if known == nil {
		return nil
	}
	if err := e.dispatchAgents(ctx, caps); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.reportFailure(err)
	}
	return e.flushAborts(ctx, caps)
}
