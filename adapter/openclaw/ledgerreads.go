package openclaw

import (
	"fmt"
	"sync"
	"time"
)

// maxQueuedLedgerReads bounds the reports waiting for Options.OnLedgerRead
// while it handles one; a report past it is dropped.
const maxQueuedLedgerReads = 64

// dropReportEvery is how often, at most, dropped reports are told.
const dropReportEvery = time.Minute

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
	// onDrop is told how many reports were dropped, at most once every
	// dropReportEvery; nil tells nobody.
	onDrop func(msg string)
	now    func() time.Time

	mu    sync.Mutex
	queue []ledgerReport
	busy  bool // a goroutine is draining the queue
	// dropped counts the reports dropped since the last told; told is when
	// that was.
	dropped int
	told    time.Time
}

// report queues one read; it never blocks. With no callback it does
// nothing.
func (l *ledgerReads) report(key string, fromLedger bool) {
	if l.fn == nil {
		return
	}
	l.mu.Lock()
	if len(l.queue) >= maxQueuedLedgerReads {
		// The callback is behind; the read itself is unaffected.
		msg := l.drop()
		l.mu.Unlock()
		if msg != "" {
			l.onDrop(msg)
		}
		return
	}
	l.queue = append(l.queue, ledgerReport{key, fromLedger})
	start := !l.busy
	l.busy = true
	l.mu.Unlock()
	if start {
		go l.drain()
	}
}

// drop counts one dropped report and returns the line to tell, or "" when
// a line was told less than dropReportEvery ago. The caller holds mu.
func (l *ledgerReads) drop() string {
	l.dropped++
	if l.onDrop == nil {
		return ""
	}
	now := l.now()
	if !l.told.IsZero() && now.Sub(l.told) < dropReportEvery {
		return ""
	}
	n := l.dropped
	l.dropped, l.told = 0, now
	if n == 1 {
		return "1 ledger read report was dropped: the OnLedgerRead callback is behind"
	}
	return fmt.Sprintf("%d ledger read reports were dropped: the OnLedgerRead callback is behind", n)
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
