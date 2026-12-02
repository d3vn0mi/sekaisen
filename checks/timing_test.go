package checks

import (
	"context"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
)

var tenMinutes = &adapter.Capabilities{TurnCap: 10 * time.Minute, MaxConcurrent: 2, CanAbort: true, ReportsRuntime: true}

func timingErr(stage, msg string) diag.Finding {
	return diag.Finding{Check: "timing", Severity: diag.Error, Stage: stage, Message: msg}
}

// withTurns is an agent going to z with the turns and deadline given; a nil
// deadline leaves it unset.
func withTurns(turns format.Turns, deadline *time.Duration) *format.AgentStage {
	a := agent("briefs/a.md", "ok", to("z"))
	a.Turns = turns
	a.Deadline = deadline
	return a
}

func timing(t *testing.T, l *format.Loaded, caps *adapter.Capabilities) []diag.Finding {
	t.Helper()
	fs, err := Run(context.Background(), l, Options{Registry: host.NewRegistry(), Capabilities: caps})
	if err != nil {
		t.Fatal(err)
	}
	return only(fs, "timing")
}

func TestTurnCapAboveTheHarnessCap(t *testing.T) {
	l := loaded(stages("a", withTurns(format.Turns{Max: 1, Cap: ptr(15 * time.Minute)}, nil), "z", end("completed")))
	wantEqual(t, timing(t, l, tenMinutes), timingErr("a", "stage a turn cap 900s is above the harness cap 600s"))
}

func TestTurnCapWithoutCapabilities(t *testing.T) {
	l := loaded(stages("a", withTurns(format.Turns{Max: 1, Cap: ptr(15 * time.Minute)}, nil), "z", end("completed")))
	wantEqual(t, timing(t, l, nil))
}

func TestTurnCapAtTheHarnessCap(t *testing.T) {
	l := loaded(stages("a", withTurns(format.Turns{Max: 1, Cap: ptr(10 * time.Minute)}, nil), "z", end("completed")))
	wantEqual(t, timing(t, l, tenMinutes))
}

func TestDeadlineBelowTurnsMaxMinutes(t *testing.T) {
	l := loaded(stages("a", withTurns(format.Turns{Max: 3}, ptr(2*time.Minute)), "z", end("completed")))
	for _, caps := range []*adapter.Capabilities{tenMinutes, nil} {
		wantEqual(t, timing(t, l, caps), timingErr("a", "stage a deadline 120s is below 3 turn(s) of 60s"))
	}
	l = loaded(stages("a", withTurns(format.Turns{Max: 3}, ptr(3*time.Minute)), "z", end("completed")))
	wantEqual(t, timing(t, l, tenMinutes))
}

// turns.max has no upper limit; the comparison does not overflow.
func TestDeadlineAgainstAHugeTurnsMax(t *testing.T) {
	l := loaded(stages("a", withTurns(format.Turns{Max: 1 << 40}, ptr(time.Duration(1<<62))), "z", end("completed")))
	wantEqual(t, timing(t, l, nil), timingErr("a", "stage a deadline 4611686018.427s is below 1099511627776 turn(s) of 60s"))
}

func TestDefaultDeadlineCounts(t *testing.T) {
	l := loaded(stages("a", withTurns(format.Turns{Max: 3}, nil), "z", end("completed")))
	l.Def.Defaults = &format.Defaults{Deadline: ptr(time.Minute)}
	wantEqual(t, timing(t, l, tenMinutes), timingErr("a", "stage a deadline 60s is below 3 turn(s) of 60s"))
	// The stage's own deadline wins over the default.
	l.Def.Stages.Set("a", withTurns(format.Turns{Max: 3}, ptr(time.Hour)))
	wantEqual(t, timing(t, l, tenMinutes))
}

func TestGateReminder(t *testing.T) {
	gate := func(remind time.Duration) *format.GateStage {
		return &format.GateStage{Timeout: 2 * time.Minute, OnTimeout: format.OnTimeout{Remind: remind},
			Outcomes: outs("yes", to("z"))}
	}
	low := loaded(stages("g", gate(30*time.Second), "z", end("completed")))
	wantEqual(t, timing(t, low, tenMinutes), timingErr("g", "stage g reminder 30s is below 60s"))
	high := loaded(stages("g", gate(3*time.Minute), "z", end("completed")))
	wantEqual(t, timing(t, high, tenMinutes), timingErr("g", "stage g reminder 180s is later than its timeout 120s"))
	// Both too early and past a short timeout: only the first is reported.
	both := loaded(stages("g", &format.GateStage{Timeout: 30 * time.Second, OnTimeout: format.OnTimeout{Remind: 45 * time.Second},
		Outcomes: outs("yes", to("z"))}, "z", end("completed")))
	wantEqual(t, timing(t, both, tenMinutes), timingErr("g", "stage g reminder 45s is below 60s"))
	ok := loaded(stages("g", gate(2*time.Minute), "z", end("completed")))
	wantEqual(t, timing(t, ok, tenMinutes))
	// A gate that takes an edge at its timeout has no reminder.
	next := loaded(stages("g", &format.GateStage{Timeout: time.Second, OnTimeout: format.OnTimeout{Next: "z"},
		Outcomes: outs("yes", to("z"))}, "z", end("completed")))
	wantEqual(t, timing(t, next, tenMinutes))
}

// Seconds are written as JavaScript writes a number of milliseconds over a
// thousand.
func TestSecs(t *testing.T) {
	for d, want := range map[time.Duration]string{
		90 * time.Second:        "90s",
		1500 * time.Millisecond: "1.5s",
		time.Millisecond:        "0.001s",
		1999 * time.Microsecond: "0.001s",
		0:                       "0s",
	} {
		if got := secs(d); got != want {
			t.Errorf("secs(%v) = %q, want %q", d, got, want)
		}
	}
}
