package engine

import (
	"errors"
	"sync"
	"time"
)

// Clock is the engine's only source of time, so tests and the simulator can
// run on a manual one. The engine reads it once per transaction and keeps
// that instant, in UTC at millisecond resolution.
type Clock interface {
	Now() time.Time
}

// SystemClock reads real time.
func SystemClock() Clock { return systemClock{} }

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// ManualClock moves only when told to. It is safe for concurrent use.
type ManualClock struct {
	mu sync.Mutex
	t  time.Time
}

// NewManualClock returns a clock that reads t until it is set or advanced.
func NewManualClock(t time.Time) *ManualClock { return &ManualClock{t: t} }

// Now returns the clock's time.
func (c *ManualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Set moves the clock to t, forwards or backwards.
func (c *ManualClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// ErrNegativeAdvance is Advance given a negative step.
var ErrNegativeAdvance = errors.New("a clock cannot advance by a negative amount")

// Advance moves the clock forwards by d. A negative d is ErrNegativeAdvance
// and leaves the clock where it is.
func (c *ManualClock) Advance(d time.Duration) error {
	if d < 0 {
		return ErrNegativeAdvance
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	return nil
}

// instant is t as the engine stores it: UTC, cut to the millisecond, with no
// monotonic reading.
func instant(t time.Time) time.Time {
	return t.Truncate(time.Millisecond).UTC()
}
