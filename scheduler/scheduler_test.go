package scheduler

import (
	"reflect"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/store"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

var caps = adapter.Capabilities{TurnCap: 10 * time.Minute, MaxConcurrent: 8, CanAbort: true, SubscriptionProvider: "included"}

// slot is a submitted agent stage run of drafter on its own run's session.
func slot(id, run string) Slot {
	return Slot{
		StageRun:   store.StageRun{ID: id, RunID: run, Stage: "draft", State: store.StateSubmitted},
		Agent:      "drafter",
		SessionKey: "run:" + run + ":drafter",
	}
}

func on(s Slot, agent, key string) Slot {
	s.Agent, s.SessionKey = agent, key
	return s
}

func working(s Slot) Slot {
	s.StageRun.State = store.StateWorking
	return s
}

func cands(slots ...Slot) []Candidate {
	out := make([]Candidate, len(slots))
	for i, s := range slots {
		out[i] = Candidate{Slot: s}
	}
	return out
}

func with(c Candidate, priority int) Candidate {
	c.Priority = priority
	return c
}

func admit(t *testing.T, s Scheduler, in AdmitInput) ([]string, []Verdict) {
	t.Helper()
	if in.Now.IsZero() {
		in.Now = t0
	}
	if in.Capabilities.TurnCap == 0 {
		in.Capabilities = caps
	}
	got := s.Admit(in)
	if len(got) != len(in.Candidates) {
		t.Fatalf("%d verdicts for %d candidates", len(got), len(in.Candidates))
	}
	var admitted []string
	var waiting []Verdict
	for i, v := range got {
		if v.StageRunID != in.Candidates[i].StageRun.ID {
			t.Fatalf("verdict %d is for %s, candidate %s", i, v.StageRunID, in.Candidates[i].StageRun.ID)
		}
		if v.Admit {
			if v.Reason != "" {
				t.Errorf("%s admitted with reason %q", v.StageRunID, v.Reason)
			}
			admitted = append(admitted, v.StageRunID)
		} else {
			waiting = append(waiting, v)
		}
	}
	return admitted, waiting
}

func refused(id, reason string) Verdict { return Verdict{StageRunID: id, Reason: reason} }

func check(t *testing.T, name string, gotAdmit []string, gotWait []Verdict, wantAdmit []string, wantWait ...Verdict) {
	t.Helper()
	if !reflect.DeepEqual(gotAdmit, wantAdmit) || !reflect.DeepEqual(gotWait, wantWait) {
		t.Errorf("%s: admitted %q, waiting %+v; want %q, %+v", name, gotAdmit, gotWait, wantAdmit, wantWait)
	}
}

func TestNew(t *testing.T) {
	for _, c := range []struct {
		name string
		wip  map[string]int
		err  string
	}{
		{"none", nil, ""},
		{"positive", map[string]int{"drafter": 2, "checker": 1}, ""},
		{"zero", map[string]int{"drafter": 0}, "wip for drafter must be a positive integer"},
		{"negative", map[string]int{"drafter": -1}, "wip for drafter must be a positive integer"},
		{"the first name", map[string]int{"zz": 0, "checker": 3, "aa": -2}, "wip for aa must be a positive integer"},
	} {
		s, err := New(Options{WIP: c.wip})
		switch {
		case c.err == "" && (err != nil || s == nil):
			t.Errorf("%s: %v", c.name, err)
		case c.err != "" && (err == nil || err.Error() != c.err || s != nil):
			t.Errorf("%s: %v, %v", c.name, s, err)
		}
	}

	// The options are read once: a later change to the caller's map
	// changes nothing.
	wip := map[string]int{"drafter": 2}
	s, err := New(Options{WIP: wip})
	if err != nil {
		t.Fatal(err)
	}
	wip["drafter"] = 1
	shared := on(slot("a", "r1"), "drafter", "project:x:drafter")
	in := AdmitInput{Candidates: cands(shared, on(slot("b", "r2"), "drafter", "project:x:drafter"))}
	got, waits := admit(t, s, in)
	check(t, "copied", got, waits, []string{"a", "b"})
}

func TestReasons(t *testing.T) {
	if LaneFull != "lane_full" || WIPReason("drafter") != "wip:drafter" {
		t.Errorf("%q %q", LaneFull, WIPReason("drafter"))
	}
}

// Candidates arrive in admission order (the store sorts them): verdicts come
// back in that order, and the lane cap keeps the first ones.
func TestAdmissionOrder(t *testing.T) {
	in := AdmitInput{Candidates: []Candidate{
		with(Candidate{Slot: slot("c", "r3")}, 5),
		with(Candidate{Slot: slot("d", "r4")}, 5),
		with(Candidate{Slot: slot("b", "r2")}, 5),
		{Slot: slot("a", "r1")},
	}}
	got, waits := admit(t, Default(), in)
	check(t, "all", got, waits, []string{"c", "d", "b", "a"})

	in.Capabilities = caps
	in.Capabilities.MaxConcurrent = 2
	got, waits = admit(t, Default(), in)
	check(t, "two lanes", got, waits, []string{"c", "d"}, refused("b", LaneFull), refused("a", LaneFull))

	if v := Default().Admit(AdmitInput{Now: t0, Capabilities: caps}); len(v) != 0 {
		t.Errorf("no candidates: %+v", v)
	}
}

func TestWIPPerSession(t *testing.T) {
	shared := func(s Slot) Slot { return on(s, "drafter", "project:x:drafter") }
	candidates := cands(shared(slot("a", "r1")), shared(slot("b", "r2")), slot("c", "r3"), slot("d", "r4"))
	busy := []Slot{working(slot("w", "r4"))}

	got, waits := admit(t, Default(), AdmitInput{Working: busy, Candidates: candidates})
	check(t, "wip 1", got, waits, []string{"a", "c"}, refused("b", "wip:drafter"), refused("d", "wip:drafter"))

	// Another agent on a session key of the same text is not held.
	other := cands(shared(slot("a", "r1")), on(slot("b", "r2"), "checker", "project:x:drafter"), slot("c", "r3"), slot("d", "r4"))
	got, waits = admit(t, Default(), AdmitInput{Candidates: other})
	check(t, "another agent", got, waits, []string{"a", "b", "c", "d"})

	// The work limit is per agent.
	two, err := New(Options{WIP: map[string]int{"drafter": 2}})
	if err != nil {
		t.Fatal(err)
	}
	got, waits = admit(t, two, AdmitInput{Candidates: candidates})
	check(t, "wip 2", got, waits, []string{"a", "b", "c", "d"})
	got, waits = admit(t, two, AdmitInput{Working: busy, Candidates: append(candidates, Candidate{Slot: slot("e", "r4")})})
	check(t, "wip 2, one working", got, waits, []string{"a", "b", "c", "d"}, refused("e", "wip:drafter"))
	checker, err := New(Options{WIP: map[string]int{"checker": 2}})
	if err != nil {
		t.Fatal(err)
	}
	got, waits = admit(t, checker, AdmitInput{Candidates: candidates})
	check(t, "another agent's limit", got, waits, []string{"a", "c", "d"}, refused("b", "wip:drafter"))

	// The work limit is checked before the lane cap.
	full := caps
	full.MaxConcurrent = 0
	got, waits = admit(t, Default(), AdmitInput{Capabilities: full, Working: busy, Candidates: cands(slot("d", "r4"), slot("c", "r3"))})
	check(t, "wip first", got, waits, nil, refused("d", "wip:drafter"), refused("c", LaneFull))
}

func TestLaneCap(t *testing.T) {
	var all []Slot
	for _, id := range []string{"s0", "s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8"} {
		all = append(all, slot(id, "r"+id))
	}
	got, waits := admit(t, Default(), AdmitInput{Candidates: cands(all...)})
	check(t, "nine", got, waits, []string{"s0", "s1", "s2", "s3", "s4", "s5", "s6", "s7"}, refused("s8", LaneFull))

	// Working stage runs take lanes.
	busy := []Slot{working(slot("w1", "x1")), working(slot("w2", "x2")), working(slot("w3", "x3"))}
	got, waits = admit(t, Default(), AdmitInput{Working: busy, Candidates: cands(all[:6]...)})
	check(t, "three working", got, waits, []string{"s0", "s1", "s2", "s3", "s4"}, refused("s5", LaneFull))

	// A refused candidate does not stop a later one of another agent.
	shared := func(s Slot) Slot { return on(s, "drafter", "project:x:drafter") }
	in := AdmitInput{Candidates: cands(shared(slot("a", "r1")), shared(slot("b", "r2")), on(slot("c", "r3"), "checker", "project:x:checker"))}
	got, waits = admit(t, Default(), in)
	check(t, "fair", got, waits, []string{"a", "c"}, refused("b", "wip:drafter"))
}

// Lane pools share the harness's lanes out: an agent's turns take at most
// its pool's lanes, as well as at most the harness's.
func TestLanePools(t *testing.T) {
	pooled := caps
	pooled.MaxConcurrent = 3
	pooled.LanePools = []adapter.LanePool{{Agents: []string{"checker"}, MaxConcurrent: 1}, {MaxConcurrent: 2}}
	checker := func(id string) Slot { return on(slot(id, "r"+id), "checker", "run:r"+id+":checker") }
	got, waits := admit(t, Default(), AdmitInput{Capabilities: pooled,
		Candidates: cands(checker("a"), checker("b"), slot("c", "rc"), slot("d", "rd"), slot("e", "re"))})
	check(t, "two pools", got, waits, []string{"a", "c", "d"}, refused("b", LaneFull), refused("e", LaneFull))

	// A working, held or reserved turn takes its own pool's lane.
	held := checker("h")
	held.StageRun.State, held.StageRun.DispatchedAt, held.StageRun.AdapterRunID = store.StateCompleted, t0, "turn-h"
	for name, in := range map[string]AdmitInput{
		"working":  {Working: []Slot{working(checker("w"))}},
		"held":     {Holding: []Slot{held}},
		"reserved": {Reserved: []Slot{checker("v")}},
	} {
		in.Capabilities = pooled
		in.Candidates = cands(checker("a"), slot("c", "rc"))
		got, waits = admit(t, Default(), in)
		check(t, name, got, waits, []string{"c"}, refused("a", LaneFull))
	}

	// A reservation the engine cannot describe (no agent) takes a lane of
	// the harness's, none of a pool's.
	unknown := slot("u", "ru")
	unknown.Agent, unknown.SessionKey = "", ""
	got, waits = admit(t, Default(), AdmitInput{Capabilities: pooled, Reserved: []Slot{unknown},
		Candidates: cands(slot("c", "rc"), slot("d", "rd"), slot("e", "re"))})
	check(t, "an unknown reservation", got, waits, []string{"c", "d"}, refused("e", LaneFull))
	pooled.MaxConcurrent = 8
	got, waits = admit(t, Default(), AdmitInput{Capabilities: pooled, Reserved: []Slot{unknown},
		Candidates: cands(slot("c", "rc"), slot("d", "rd"), slot("e", "re"))})
	check(t, "an unknown reservation, lanes to spare", got, waits, []string{"c", "d"}, refused("e", LaneFull))
	pooled.MaxConcurrent = 3

	// A candidate's own entry in its pool never refuses it.
	self := checker("a")
	self.StageRun.AbortRunID = "turn-old"
	got, waits = admit(t, Default(), AdmitInput{Capabilities: pooled, Holding: []Slot{self}, Candidates: cands(self)})
	check(t, "its own entry", got, waits, []string{"a"})

	// An agent no pool names, with no pool for the rest, takes only the
	// harness's lanes.
	pooled.LanePools = pooled.LanePools[:1]
	got, waits = admit(t, Default(), AdmitInput{Capabilities: pooled,
		Candidates: cands(slot("c", "rc"), slot("d", "rd"), slot("e", "re"), slot("f", "rf"))})
	check(t, "no rest pool", got, waits, []string{"c", "d", "e"}, refused("f", LaneFull))
}

func TestHoldingTakesALane(t *testing.T) {
	one := caps
	one.MaxConcurrent = 1
	candidates := cands(slot("a", "r1"))
	sent := t0.Add(-500 * time.Millisecond)
	// Completed by its agent while its turn still runs, on the candidate's
	// own session.
	done := slot("d", "r1")
	done.StageRun.State, done.StageRun.DispatchedAt, done.StageRun.AdapterRunID = store.StateCompleted, sent, "fr_1"
	aborting := slot("f", "x2")
	aborting.StageRun.State, aborting.StageRun.AbortRunID = store.StateFailed, "fr_2"

	at := func(now time.Time, holding ...Slot) ([]string, []Verdict) {
		return admit(t, Default(), AdmitInput{Now: now, Capabilities: one, Holding: holding, Candidates: candidates})
	}
	got, waits := at(t0, done)
	check(t, "turn in flight", got, waits, nil, refused("a", LaneFull))
	// Past the harness's turn cap the turn has surely ended.
	got, waits = at(sent.Add(caps.TurnCap), done)
	check(t, "past the turn cap", got, waits, []string{"a"})
	// A turn whose abort is still pending holds one too.
	got, waits = at(t0, aborting)
	check(t, "abort pending", got, waits, nil, refused("a", LaneFull))
	// One lane each, counted once.
	two := caps
	two.MaxConcurrent = 2
	got, waits = admit(t, Default(), AdmitInput{Now: t0, Capabilities: two, Holding: []Slot{done, aborting, done}, Candidates: candidates})
	check(t, "two held", got, waits, nil, refused("a", LaneFull))
	two.MaxConcurrent = 3
	got, waits = admit(t, Default(), AdmitInput{Now: t0, Capabilities: two, Holding: []Slot{done, aborting, done}, Candidates: candidates})
	check(t, "a third lane", got, waits, []string{"a"})
	// Neither counts toward the work limit.
	got, waits = admit(t, Default(), AdmitInput{Now: t0, Holding: []Slot{done, aborting}, Candidates: candidates})
	check(t, "not work", got, waits, []string{"a"})
	// A holding row that no longer holds takes nothing.
	ended := done
	ended.StageRun.AdapterRunID = ""
	got, waits = at(t0, ended)
	check(t, "no turn", got, waits, []string{"a"})
}

// A stage run whose dispatch is recorded and whose turn is not yet takes a
// lane and its session slot; its own resend is not refused by them.
func TestReservedCounts(t *testing.T) {
	lanes := func(n int) adapter.Capabilities {
		c := caps
		c.MaxConcurrent = n
		return c
	}
	reserved := slot("r", "r1")
	reserved.StageRun.DispatchSeq = 1
	sameSession := slot("y", "r1")
	other, third := slot("z", "r2"), slot("d", "r3")

	for _, c := range []struct {
		name      string
		in        AdmitInput
		wantAdmit []string
		wantWait  []Verdict
	}{
		{"its own resend", AdmitInput{Capabilities: lanes(1), Reserved: []Slot{reserved}, Candidates: cands(reserved)},
			[]string{"r"}, nil},
		{"its session", AdmitInput{Reserved: []Slot{reserved}, Candidates: cands(sameSession)},
			nil, []Verdict{refused("y", "wip:drafter")}},
		{"its lane", AdmitInput{Capabilities: lanes(1), Reserved: []Slot{reserved}, Candidates: cands(other)},
			nil, []Verdict{refused("z", LaneFull)}},
		{"its session, then its own resend", AdmitInput{Reserved: []Slot{reserved}, Candidates: cands(sameSession, reserved)},
			[]string{"r"}, []Verdict{refused("y", "wip:drafter")}},
		// Admitting it takes nothing more: one lane for it, one for z.
		{"its resend takes no second lane", AdmitInput{Capabilities: lanes(2), Reserved: []Slot{reserved}, Candidates: cands(reserved, other, third)},
			[]string{"r", "z"}, []Verdict{refused("d", LaneFull)}},
		{"behind other candidates", AdmitInput{Capabilities: lanes(2), Reserved: []Slot{reserved}, Candidates: cands(other, reserved, third)},
			[]string{"z", "r"}, []Verdict{refused("d", LaneFull)}},
		{"behind a refused one", AdmitInput{Capabilities: lanes(2), Reserved: []Slot{reserved}, Candidates: cands(other, third, reserved)},
			[]string{"z", "r"}, []Verdict{refused("d", LaneFull)}},
		// Counted once wherever else it is listed.
		{"also working", AdmitInput{Capabilities: lanes(2), Working: []Slot{working(reserved)}, Reserved: []Slot{reserved, reserved}, Candidates: cands(other, third)},
			[]string{"z"}, []Verdict{refused("d", LaneFull)}},
		{"also holding", AdmitInput{Capabilities: lanes(2), Holding: []Slot{working(reserved)}, Reserved: []Slot{reserved}, Candidates: cands(other, third)},
			[]string{"z"}, []Verdict{refused("d", LaneFull)}},
		{"also working, its own resend", AdmitInput{Capabilities: lanes(1), Working: []Slot{working(reserved)}, Reserved: []Slot{reserved}, Candidates: cands(reserved)},
			[]string{"r"}, nil},
		// It already holds its lane and session slot, so no other slot
		// refuses its resend either: refusing it would leave them held with
		// no turn ever sent.
		{"another working on its session", AdmitInput{Working: []Slot{working(slot("w", "r1"))}, Reserved: []Slot{reserved}, Candidates: cands(reserved)},
			[]string{"r"}, nil},
		{"the other lanes taken", AdmitInput{Capabilities: lanes(1), Working: []Slot{working(other)}, Reserved: []Slot{reserved}, Candidates: cands(reserved)},
			[]string{"r"}, nil},
		{"everything taken, then another", AdmitInput{Capabilities: lanes(1), Working: []Slot{working(slot("w", "r1"))}, Reserved: []Slot{reserved}, Candidates: cands(reserved, other)},
			[]string{"r"}, []Verdict{refused("z", LaneFull)}},
		// Only a reservation passes: a candidate that is merely listed as
		// working elsewhere is still counted against.
		{"listed as working, not reserved", AdmitInput{Capabilities: lanes(1), Working: []Slot{working(other), working(reserved)}, Candidates: cands(reserved)},
			nil, []Verdict{refused("r", LaneFull)}},
	} {
		got, waits := admit(t, Default(), c.in)
		check(t, c.name, got, waits, c.wantAdmit, c.wantWait...)
	}
}

func TestHoldsLane(t *testing.T) {
	caps := adapter.Capabilities{TurnCap: 10 * time.Minute}
	sent := t0.Add(-time.Minute)
	for _, c := range []struct {
		name string
		sr   store.StageRun
		now  time.Time
		want bool
	}{
		{"working", store.StageRun{State: store.StateWorking}, t0, true},
		{"abort pending", store.StageRun{State: store.StateFailed, AbortRunID: "fr_1"}, t0, true},
		{"completed, turn running", store.StageRun{State: store.StateCompleted, DispatchedAt: sent, AdapterRunID: "fr_1"}, t0, true},
		{"completed, at the turn cap", store.StageRun{State: store.StateCompleted, DispatchedAt: sent, AdapterRunID: "fr_1"}, sent.Add(10 * time.Minute), false},
		{"completed, no turn", store.StageRun{State: store.StateCompleted, DispatchedAt: sent}, t0, false},
		{"completed, turn read", store.StageRun{State: store.StateCompleted, AdapterRunID: "fr_1"}, t0, false},
		{"submitted", store.StageRun{State: store.StateSubmitted}, t0, false},
		{"a turn waiting on a person", store.StageRun{State: store.StateInputRequired, DispatchedAt: sent, AdapterRunID: "fr_1"}, t0, true},
		{"an operator gate", store.StageRun{State: store.StateInputRequired}, t0, false},
	} {
		if got := HoldsLane(c.sr, c.now, caps); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
