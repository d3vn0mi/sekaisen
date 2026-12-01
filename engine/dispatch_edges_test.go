package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/fakeharness"
	"github.com/d3vn0mi/sekaisen/internal/token"
	"github.com/d3vn0mi/sekaisen/store"
)

// scripted is the fake harness with StartTurn answered by start when it is
// set.
type scripted struct {
	*fakeharness.Harness
	start func(ctx context.Context, p adapter.StartTurn) (string, error)
}

func (s *scripted) StartTurn(ctx context.Context, p adapter.StartTurn) (string, error) {
	if s.start != nil {
		return s.start(ctx, p)
	}
	return s.Harness.StartTurn(ctx, p)
}

// startFailures are the details of the run's turn_start_failed transitions.
func startFailures(t *testing.T, r *rig, runID string) []string {
	t.Helper()
	_, _, ts := snapshot(t, r.st, runID)
	var out []string
	for _, tr := range ts {
		if tr.Event == "turn_start_failed" {
			out = append(out, tr.From+">"+tr.To+" "+string(tr.Detail))
		}
	}
	return out
}

func TestHarnessEdgeAnswers(t *testing.T) {
	t.Run("no run id", func(t *testing.T) {
		s := &scripted{start: func(context.Context, adapter.StartTurn) (string, error) { return "", nil }}
		r := newRig(t, agentSrc(""), nil)
		s.Harness = r.h
		r.e = r.engine(t, r.h, func(o *Options) { o.Harness = s })
		id := r.start(t, "draft", nil)
		r.tick(t)
		r.tick(t)
		want := []string{`submitted>submitted {"dispatchSeq":1,"error":"the harness returned no run id"}`}
		if got := startFailures(t, r, id); !reflect.DeepEqual(got, want) {
			t.Errorf("failures %q", got)
		}
		if live := r.live(t, id); live.State != store.StateSubmitted || live.AdapterRunID != "" || live.DispatchSeq != 1 ||
			live.StartError != "the harness returned no run id" {
			t.Errorf("live: %+v", live)
		}
		// Once the harness names its turn, the same key goes out again.
		s.start = nil
		r.tick(t)
		if live := r.live(t, id); live.State != store.StateWorking || live.AdapterRunID != "fr_1" || live.StartError != "" {
			t.Errorf("live: %+v", live)
		}
	})

	t.Run("empty error text, twice", func(t *testing.T) {
		r := newRig(t, agentSrc(""), nil)
		id := r.start(t, "draft", nil)
		r.h.BeforeStart(func(context.Context, adapter.StartTurn) error { return errors.New("") })
		r.tick(t)
		r.tick(t)
		want := []string{`submitted>submitted {"dispatchSeq":1,"error":"(no error text)"}`}
		if got := startFailures(t, r, id); !reflect.DeepEqual(got, want) || len(r.h.Calls()) != 2 {
			t.Errorf("failures %q after %d calls", got, len(r.h.Calls()))
		}
		r.h.BeforeStart(func(context.Context, adapter.StartTurn) error { return errors.New("harness down") })
		r.tick(t)
		r.tick(t)
		want = append(want, `submitted>submitted {"dispatchSeq":1,"error":"harness down"}`)
		if got := startFailures(t, r, id); !reflect.DeepEqual(got, want) {
			t.Errorf("failures %q", got)
		}
		if live := r.live(t, id); live.StartError != "harness down" || live.DispatchSeq != 1 {
			t.Errorf("live: %+v", live)
		}
	})

	t.Run("completed by a fast agent", func(t *testing.T) {
		r := newRig(t, agentSrc(""), nil)
		id := r.start(t, "draft", nil)
		r.h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
			// The agent reads its token from the message and completes
			// before the harness has even answered the start.
			res, err := r.e.Complete(context.Background(), CompleteParams{Token: tokenIn(t, p.Message), Outcome: "drafted"})
			if err != nil || res != (Result{OK: true, Next: "done", Applied: "now"}) {
				t.Errorf("complete: %+v %v", res, err)
			}
			return nil
		})
		r.advance(t, time.Second)
		r.tick(t)
		row := r.rows(t, id)[0]
		if row.State != store.StateCompleted || row.AdapterRunID != "fr_1" || row.TurnsUsed != 1 ||
			!row.StartedAt.Equal(t0.Add(time.Second)) || !row.DispatchedAt.Equal(t0.Add(time.Second)) || row.AbortRunID != "" {
			t.Errorf("row: %+v", row)
		}
		if got := r.find(t, id, "turn_start_superseded"); got != `completed>completed engine  {"adapterRunId":"fr_1","dispatchSeq":1,"idempotencyKey":"`+id+`:draft:1"}` {
			t.Errorf("superseded: %s", got)
		}
		if aborted := r.h.Aborted(); len(aborted) != 0 {
			t.Errorf("aborted %q", aborted)
		}
		// The reference logs a completion of a submitted attempt from submitted.
		if got := r.find(t, id, "stage_completed"); got != `submitted>completed agent:drafter drafted {"next":"done"}` {
			t.Errorf("stage_completed: %s", got)
		}
	})

	t.Run("canceled meanwhile", func(t *testing.T) {
		r := newRig(t, agentSrc(""), nil)
		id := r.start(t, "draft", nil)
		r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
			setState(t, r.st, r.live(t, id).ID, store.StateCanceled)
			return nil
		})
		r.tick(t)
		if got := r.h.Aborted(); !reflect.DeepEqual(got, []string{"fr_1"}) {
			t.Errorf("aborted %q", got)
		}
		events := r.events(t, id)
		if got := events[len(events)-3:]; !reflect.DeepEqual(got, []string{"turn_start_superseded", "abort_requested", "abort_settled"}) {
			t.Errorf("events %q", got)
		}
		if got := r.find(t, id, "abort_requested"); got != `canceled>canceled engine  {"adapterRunId":"fr_1"}` {
			t.Errorf("abort_requested: %s", got)
		}
		if row := r.rows(t, id)[0]; row.AbortRunID != "" || row.AdapterRunID != "" || row.TurnsUsed != 0 {
			t.Errorf("row: %+v", row)
		}
	})

	// The row moved on while the turn was being started: the engine no
	// longer holds it, so the failure is neither written nor logged.
	t.Run("a failed start on a row that moved on writes nothing", func(t *testing.T) {
		r := newRig(t, agentSrc(""), nil)
		id := r.start(t, "draft", nil)
		srID := r.live(t, id).ID
		var moved store.StageRun
		r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
			setState(t, r.st, srID, store.StateCanceled)
			moved = readStageRun(t, r.st, srID)
			return errors.New("harness down")
		})
		r.tick(t)
		if got := startFailures(t, r, id); len(got) != 0 {
			t.Errorf("failures %q", got)
		}
		if got := readStageRun(t, r.st, srID); !reflect.DeepEqual(got, moved) {
			t.Errorf("the row was written:\n got %+v\nwant %+v", got, moved)
		}
	})
}

func TestHarnessCallIgnoresContext(t *testing.T) {
	release, returned := make(chan struct{}), make(chan struct{})
	s := &scripted{}
	s.start = func(_ context.Context, p adapter.StartTurn) (string, error) {
		<-release // ignores its ctx
		defer close(returned)
		return s.Harness.StartTurn(context.Background(), p)
	}
	r := newRig(t, agentSrc(""), nil)
	s.Harness = r.h
	r.e = r.engine(t, r.h, func(o *Options) { o.Harness, o.CallTimeout = s, 50*time.Millisecond })
	id := r.start(t, "draft", nil)

	began := time.Now()
	r.tick(t)
	if took := time.Since(began); took > time.Second {
		t.Errorf("the tick waited %s for a call past its timeout", took)
	}
	want := []string{`submitted>submitted {"dispatchSeq":1,"error":"startTurn timed out after 50 ms"}`}
	if got := startFailures(t, r, id); !reflect.DeepEqual(got, want) {
		t.Errorf("failures %q", got)
	}
	logged := logOf(t, r.st, id)
	row := r.live(t, id)

	// The abandoned call returns: its answer writes nothing.
	close(release)
	<-returned
	if got := logOf(t, r.st, id); !reflect.DeepEqual(got, logged) {
		t.Errorf("log moved:\n%q\nwant\n%q", got, logged)
	}
	if got := r.live(t, id); !reflect.DeepEqual(got, row) || got.State != store.StateSubmitted || got.DispatchSeq != 1 {
		t.Errorf("row moved: %+v", got)
	}

	// The abandoned call may still be in the harness, so the start waits
	// for its lease. It then goes out under the same key, and the harness
	// drops the duplicate: one turn.
	s.start = nil
	r.tick(t)
	if n := len(r.h.Calls()); n != 1 { // the abandoned call itself
		t.Errorf("%d calls inside the lease, want the abandoned one only", n)
	}
	r.advance(t, leaseCalls*50*time.Millisecond)
	r.tick(t)
	calls := r.h.Calls()
	if len(calls) != 2 || calls[0].IdempotencyKey != id+":draft:1" || calls[1].IdempotencyKey != calls[0].IdempotencyKey {
		t.Errorf("calls: %+v", calls)
	}
	started := 0
	for _, ev := range r.events(t, id) {
		if ev == "turn_started" {
			started++
		}
	}
	if live := r.live(t, id); started != 1 || live.AdapterRunID != "fr_1" || live.State != store.StateWorking {
		t.Errorf("turn_started %d, live %+v", started, live)
	}
}

func TestDispatchCtxEnds(t *testing.T) {
	r := newRig(t, agentSrc(""), nil)
	id := r.start(t, "draft", nil)
	ctx, stop := context.WithCancel(context.Background())
	r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
		stop()
		return errors.New("too late")
	})
	if err := r.e.Tick(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("tick: %v", err)
	}
	if got := startFailures(t, r, id); len(got) != 0 {
		t.Errorf("an abandoned start was recorded: %q", got)
	}
	if live := r.live(t, id); live.State != store.StateSubmitted || live.DispatchSeq != 1 || live.StartError != "" {
		t.Errorf("live: %+v", live)
	}
	r.h.BeforeStart(nil)
	// The abandoned call may still be in the harness: the lease it took
	// holds the reservation until it lapses.
	r.tick(t)
	if calls := r.h.Calls(); len(calls) != 1 {
		t.Errorf("sent again inside the lease: %+v", calls)
	}
	r.advance(t, leaseCalls*DefaultCallTimeout)
	r.tick(t)
	if calls := r.h.Calls(); len(calls) != 2 || calls[1].IdempotencyKey != id+":draft:1" || r.live(t, id).State != store.StateWorking {
		t.Errorf("calls: %+v", calls)
	}
	if errs := r.errs.got(); len(errs) != 0 {
		t.Errorf("reported %q", errs)
	}
}

func TestRecordTimeout(t *testing.T) {
	r := newRig(t, agentSrc("    deadline: 10m\n"), nil)
	id := r.start(t, "draft", nil)
	r.tick(t)
	seen := r.live(t, id)
	caps := fakeharness.DefaultCapabilities()
	timeOut := func(sr store.StageRun) {
		t.Helper()
		if err := r.e.timeOut(context.Background(), sr, &caps, ""); err != nil {
			t.Fatal(err)
		}
	}
	// Before the deadline, or on another turn, nothing happens.
	timeOut(seen)
	other := seen
	other.DispatchSeq++
	r.advance(t, 10*time.Minute)
	timeOut(other)
	if got := r.live(t, id); got.Version != seen.Version {
		t.Fatalf("changed: %+v", got)
	}
	timeOut(seen)
	if got := r.find(t, id, "timeout"); got != `working>failed engine  {"deadlineAt":`+msText(t0.Add(10*time.Minute))+`,"adapterRunId":"fr_1","exhausted":true,"next":"failed"}` {
		t.Errorf("timeout: %s", got)
	}
	if got := r.find(t, id, "abort_requested"); got != `failed>failed engine  {"adapterRunId":"fr_1"}` {
		t.Errorf("abort_requested: %s", got)
	}
	if got := r.h.Aborted(); !reflect.DeepEqual(got, []string{"fr_1"}) {
		t.Errorf("aborted %q", got)
	}
	if row := r.rows(t, id)[0]; row.Ending != store.EndingTimeout || row.AbortRunID != "" || !row.DispatchedAt.IsZero() {
		t.Errorf("row: %+v", row)
	}
	// Once the run has ended, a second look changes nothing.
	n := len(r.events(t, id))
	timeOut(r.rows(t, id)[0])
	if len(r.events(t, id)) != n {
		t.Error("timed out twice")
	}
}

// noToken fails when tok is in any of the run's rows, any transition or any
// message reported through OnError.
func noToken(t *testing.T, r *rig, runID, tok string) {
	t.Helper()
	run, srs, ts := snapshot(t, r.st, runID)
	all := []string{fmt.Sprintf("%+v", run)}
	for _, sr := range srs {
		all = append(all, fmt.Sprintf("%+v", sr))
	}
	for _, tr := range ts {
		all = append(all, fmt.Sprintf("%+v %s", tr, tr.Detail))
	}
	all = append(all, r.errs.got()...)
	for _, s := range all {
		if strings.Contains(s, tok) {
			t.Fatalf("the token is in %q", s)
		}
	}
}

func TestHarnessErrorTexts(t *testing.T) {
	t.Run("a start error echoing the message", func(t *testing.T) {
		r := newRig(t, agentSrc(""), nil)
		id := r.start(t, "draft", nil)
		r.h.BeforeStart(func(_ context.Context, p adapter.StartTurn) error {
			return errors.New("refused: " + p.Message)
		})
		r.tick(t)
		r.tick(t)
		tok := tokenIn(t, r.h.Calls()[0].Message)
		noToken(t, r, id, tok)
		live := r.live(t, id)
		if !strings.Contains(live.StartError, tokenMark) {
			t.Errorf("start error %q", live.StartError)
		}
		// Cleaned before it is compared, so the same error is logged once.
		if got := startFailures(t, r, id); len(got) != 1 {
			t.Errorf("failures %q", got)
		}
	})

	t.Run("a long start error", func(t *testing.T) {
		r := newRig(t, agentSrc(""), nil)
		id := r.start(t, "draft", nil)
		long := strings.Repeat("x", 1<<20)
		r.h.BeforeStart(func(context.Context, adapter.StartTurn) error { return errors.New(long) })
		r.tick(t)
		r.tick(t)
		live := r.live(t, id)
		if live.StartError != strings.Repeat("x", maxErrorUnits)+"…" {
			t.Errorf("start error of %d bytes", len(live.StartError))
		}
		if got := startFailures(t, r, id); len(got) != 1 || len(got[0]) > 2*maxErrorUnits {
			t.Errorf("%d failures, the first of %d bytes", len(got), len(got[0]))
		}
	})

	t.Run("an abort error echoing the token", func(t *testing.T) {
		r := newRig(t, agentSrc(""), nil)
		id := r.start(t, "draft", nil)
		r.h.BeforeStart(func(context.Context, adapter.StartTurn) error {
			setState(t, r.st, r.live(t, id).ID, store.StateCanceled)
			return nil
		})
		tok := token.Derive(make([]byte, 32), id+":draft:1")
		r.h.OnAbort(func(context.Context, string) (bool, error) { return false, errors.New("cannot abort " + tok) })
		for range maxAbortAttempts {
			r.tick(t)
			r.advance(t, abortBackoffCap)
		}
		if tok != tokenIn(t, r.h.Calls()[0].Message) {
			t.Fatal("the test's token is not the dispatched one")
		}
		noToken(t, r, id, tok)
		if got := r.find(t, id, "abort_abandoned"); !strings.Contains(got, `"error":"cannot abort [token]"`) {
			t.Errorf("abandoned: %s", got)
		}
		if got := r.errs.got(); len(got) != maxAbortAttempts || got[0] != "aborting turn fr_1: cannot abort [token]" {
			t.Errorf("reports %q", got)
		}
	})
}
