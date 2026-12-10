package openclaw

import "sync"

// maxQueuedLedgerReads bounds the reports waiting for Options.OnLedgerRead
// while it handles one; a report past it is dropped.
const maxQueuedLedgerReads = 64

// ledgerReport is one turn read, for Options.OnLedgerRead.
type ledgerReport struct {
	key        string
	fromLedger bool
}

// ledgerReads hands turn reads to the host's callback from a goroutine of
// its own, one at a time and in order, so a slow or failing callback never
// holds up a read. The goroutine runs only while reports wait.
type ledgerReads struct {
	fn func(idempotencyKey string, fromLedger bool)

	mu    sync.Mutex
	queue []ledgerReport
	busy  bool // a goroutine is draining the queue
}

// report queues one read; it never blocks. With no callback it does
// nothing.
func (l *ledgerReads) report(key string, fromLedger bool) {
	if l.fn == nil {
		return
	}
	l.mu.Lock()
	if len(l.queue) >= maxQueuedLedgerReads {
		l.mu.Unlock()
		return // the callback is behind; the read itself is unaffected
	}
	l.queue = append(l.queue, ledgerReport{key, fromLedger})
	start := !l.busy
	l.busy = true
	l.mu.Unlock()
	if start {
		go l.drain()
	}
}

// drain calls the callback for each queued report, outside the lock, and
// ends when the queue is empty.
func (l *ledgerReads) drain() {
	for {
		l.mu.Lock()
		if len(l.queue) == 0 {
			l.busy = false
			l.mu.Unlock()
			return
		}
		r := l.queue[0]
		l.queue = l.queue[1:]
		l.mu.Unlock()
		l.call(r)
	}
}

// call runs the callback once. A callback that panics is ignored.
func (l *ledgerReads) call(r ledgerReport) {
	defer func() { _ = recover() }() // the callback's panic is its own; the reports carry on
	l.fn(r.key, r.fromLedger)
}
