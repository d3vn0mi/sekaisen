package engine

import (
	"fmt"
	"slices"
	"sync"

	"github.com/d3vn0mi/sekaisen/store"
)

// Event is something the engine did, delivered to the listeners of
// Subscribe once the transaction that did it has committed: StageChanged,
// RunEnded, GateOpened, GateReminder or TurnInputRequired.
type Event interface{ isEvent() }

// StageChanged is a stage run that changed state. From is empty for a new
// stage run.
type StageChanged struct {
	RunID      string
	StageRunID string
	Stage      string
	From       store.StageRunState
	To         store.StageRunState
	// Handoff is set on the new stage run of the supervisor a hand-off
	// entered: the hand-off its move recorded. nil otherwise.
	Handoff *Handoff
}

// Handoff is a move into the supervisor that counts against the run's
// budget, as the detail of its transition records it: the stage that
// handed off and its stage run, and the ending or the outcome it ended
// with (the other empty).
type Handoff struct {
	Stage    string
	StageRun string
	Ending   string
	Outcome  string
}

// RunEnded is a run that ended, in the stage it ended in.
type RunEnded struct {
	RunID  string
	Status store.RunStatus
	Stage  string
}

// GateOpened is a gate that began waiting.
type GateOpened struct {
	RunID      string
	StageRunID string
	Stage      string
	Prompt     *string
	Outcomes   []string
}

// GateReminder is an operator gate still open past its timeout. Reminder
// counts from 1.
type GateReminder struct {
	RunID      string
	StageRunID string
	Stage      string
	Prompt     *string
	Outcomes   []string
	Reminder   int
}

// TurnInputRequired is an agent's turn that began waiting on a person,
// with the harness's question.
type TurnInputRequired struct {
	RunID      string
	StageRunID string
	Stage      string
	Question   string
}

func (StageChanged) isEvent()      {}
func (RunEnded) isEvent()          {}
func (GateOpened) isEvent()        {}
func (GateReminder) isEvent()      {}
func (TurnInputRequired) isEvent() {}

type listener struct {
	id int
	fn func(Event)
}

// listeners holds the functions Subscribe added, in the order they were
// added.
type listeners struct {
	mu   sync.Mutex
	next int
	fns  []listener
}

func (l *listeners) add(fn func(Event)) (cancel func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.next++
	id := l.next
	l.fns = append(l.fns, listener{id: id, fn: fn})
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		for i, x := range l.fns {
			if x.id == id {
				l.fns = append(l.fns[:i:i], l.fns[i+1:]...)
				return
			}
		}
	}
}

func (l *listeners) snapshot() []listener {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.fns)
}

// Subscribe calls fn with every event from now on, after the transaction
// that made it commits, on the goroutine that committed. The events of one
// goroutine's commits come in their commit order; commits made on several
// goroutines at once (a tick runs several stage runs at once, and calls
// may arrive together) are delivered as they come, so fn may be called
// from several goroutines at once and must be safe for that. fn must not
// block for long: the call that committed waits for it. fn must not call
// Tick: the pass would wait on fn and fn on the pass. A listener that
// panics is recovered and reported through OnError; the other listeners
// still get the event. cancel stops the calls; it may be called more than
// once.
func (e *Engine) Subscribe(fn func(Event)) (cancel func()) {
	return e.listeners.add(fn)
}

// emit delivers events that have committed, in the order they were queued.
// The listener list is read once, so a listener that subscribes or cancels
// changes only later deliveries.
func (e *Engine) emit(events []Event) {
	if len(events) == 0 {
		return
	}
	fns := e.listeners.snapshot()
	for _, ev := range events {
		for _, l := range fns {
			e.deliver(l.fn, ev)
		}
	}
}

func (e *Engine) deliver(fn func(Event), ev Event) {
	defer func() {
		if r := recover(); r != nil {
			e.report("an event listener panicked", fmt.Errorf("%v", r))
		}
	}()
	fn(ev)
}
