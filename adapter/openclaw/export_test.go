package openclaw

import (
	"testing"
	"time"
)

// What the end-to-end test, in package openclaw_test, drives: the fake
// gateway with its task ledger, and the client's backoff.

// FakeLedger is the fake gateway's task ledger.
type FakeLedger = fakeLedger

// NewFakeLedger starts a fake gateway with a task ledger that pairs any
// device presenting its gateway token.
func NewFakeLedger(t *testing.T) *FakeLedger { return newFakeLedger(t) }

// URL is the fake gateway's address.
func (l *fakeLedger) URL() string { return l.g.URL }

// SharedToken is the gateway token the fake pairs devices with.
func (l *fakeLedger) SharedToken() string { return l.g.sharedToken }

// Connects is how many connections the fake has accepted.
func (l *fakeLedger) Connects() int { return len(l.g.acceptTimes()) }

// SetBackoff sets the client's reconnect backoff, for a test that restarts
// the gateway.
func SetBackoff(a *Adapter, minimum, maximum time.Duration) {
	a.c.minBackoff, a.c.maxBackoff = minimum, maximum
}

// SetAutoApprove sets whether the fake pairs a device on its first connect
// with the gateway token; off, the connect waits for Approve.
func (l *fakeLedger) SetAutoApprove(on bool) { l.g.set(func(g *fakeGateway) { g.autoApprove = on }) }

// Approve pairs the device, as `openclaw devices approve` does.
func (l *fakeLedger) Approve(deviceID string) { l.g.approve(deviceID) }

// Methods are the methods the fake received after the handshake.
func (l *fakeLedger) Methods() []string { return l.g.receivedMethods() }
