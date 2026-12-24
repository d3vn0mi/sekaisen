package command

import "time"

// SetClock gives h the clock it stamps a turn's end and prunes with.
func SetClock(h *Harness, now func() time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = now
}
