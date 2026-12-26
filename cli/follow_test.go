package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/sqlitestore"
)

// fastFollow makes status --follow read again every millisecond for the
// test.
func fastFollow(t *testing.T) {
	t.Helper()
	old := followInterval
	followInterval = time.Millisecond
	t.Cleanup(func() { followInterval = old })
}

// scripted is a store that, before the transaction of its n-th InTx (the
// first is status's own read), runs steps[n-1] on the store in a transaction
// of its own: a writer the follower sees between two reads.
type scripted struct {
	store.Store
	steps []func(ctx context.Context, tx store.Tx) error
	n     int
}

func (s *scripted) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	s.n++
	if s.n <= len(s.steps) && s.steps[s.n-1] != nil {
		if err := s.Store.InTx(ctx, s.steps[s.n-1]); err != nil {
			return err
		}
	}
	return s.Store.InTx(ctx, fn)
}

// setState moves stage run id to state.
func setState(ctx context.Context, tx store.Tx, id string, state store.StageRunState) error {
	sr, _, err := tx.StageRun(ctx, id)
	if err != nil {
		return err
	}
	sr.State = state
	if ok, err := tx.UpdateStageRun(ctx, &sr); err != nil || !ok {
		return errors.Join(err, errors.New(id+" changed"))
	}
	return nil
}

// handGateAnswered answers r_hand's gate.
func handGateAnswered(ctx context.Context, tx store.Tx) error {
	if err := setState(ctx, tx, "s_g", store.StateCompleted); err != nil {
		return err
	}
	_, err := tx.AppendTransition(ctx, store.Transition{RunID: "r_hand", StageRunID: "s_g", From: "input_required",
		To: "completed", Event: "gate_answered", Outcome: "approve", Actor: "operator:ann", At: handTime})
	return err
}

// handNextStage starts stage b of r_hand.
func handNextStage(ctx context.Context, tx store.Tx) error {
	if _, err := tx.InsertStageRun(ctx, store.StageRun{ID: "s_b", RunID: "r_hand", Stage: "b", Attempt: 1, Visit: 1,
		State: store.StateWorking, CreatedAt: handTime}, store.InsertOptions{}); err != nil {
		return err
	}
	_, err := tx.AppendTransition(ctx, store.Transition{RunID: "r_hand", StageRunID: "s_b", From: "submitted",
		To: "working", Event: "stage_dispatched", Actor: "engine", At: handTime})
	return err
}

// handRunEnds completes r_hand and every stage run of it still live, as
// the engine leaves a run that ends.
func handRunEnds(ctx context.Context, tx store.Tx) error {
	srs, err := tx.ListStageRuns(ctx, store.StageRunFilter{RunID: "r_hand", Limit: 100})
	if err != nil {
		return err
	}
	for _, sr := range srs {
		if sr.State == store.StateSubmitted || sr.State == store.StateWorking || sr.State == store.StateInputRequired {
			if err := setState(ctx, tx, sr.ID, store.StateCompleted); err != nil {
				return err
			}
		}
	}
	run, _, err := tx.Run(ctx, "r_hand")
	if err != nil {
		return err
	}
	run.Status = store.RunCompleted
	if ok, err := tx.UpdateRun(ctx, &run); err != nil || !ok {
		return errors.Join(err, errors.New("r_hand changed"))
	}
	_, err = tx.AppendTransition(ctx, store.Transition{RunID: "r_hand", From: "working", To: "completed",
		Event: "run_completed", Actor: "engine", At: handTime})
	return err
}

// The status of r_hand as status prints it.
const handStatusText = `run: r_hand
pipeline: demo (0123456789ab)
status: input_required
stage: g
created: 2023-11-14T22:13:20.000Z
updated: 2023-11-14T22:13:20.005Z

live: g input_required attempt 2 visit 1 retry 1
  wait_reason: -
  deadline: -

gate: -
  outcomes: -
  remind_at: -

providers (per stage run):
  a attempt 1: -
  g attempt 2: p

transitions (last 2 of 2):
  1 run: - → working run_created api
  2 a: working → completed stage_completed [ok] agent:x
`

// handFollowed is what follow prints of the three steps after it.
const handFollowed = `  3 g: input_required → completed gate_answered [approve] operator:ann
  4 b: submitted → working stage_dispatched engine
  5 run: working → completed run_completed engine
`

func handScripted(t *testing.T) *scripted {
	t.Helper()
	st := handStore(t, func(ctx context.Context, tx store.Tx) error { return handRun(ctx, tx, store.Gate{}) })
	// A read with nothing new between each step.
	return &scripted{Store: st, steps: []func(context.Context, store.Tx) error{
		nil, handGateAnswered, nil, handNextStage, handRunEnds,
	}}
}

// A run that has ended: --follow prints what status prints and exits 0 at
// once.
func TestFollowEndedRun(t *testing.T) {
	fx := makeStore(t, fixtureOptions{})
	plain := cliWith(t, (&opener{st: fx.st}).options(), "status", fx.done, "--store", memDSN)
	sc := &scripted{Store: fx.st}
	r := cliWith(t, (&opener{st: sc}).options(), "status", fx.done, "--store", memDSN, "--follow")
	if r.code != 0 || r.err != "" || r.out != plain.out || sc.n != 1 {
		t.Errorf("got %+v after %d reads, want the status after one:\n%s", r, sc.n, plain.out)
	}
}

// Each transition a writer adds is printed once, in order, numbered on from
// the status's, its stage named even for a stage run created after the
// status was printed; the read that finds the run ended is the last.
func TestFollowPrintsNewTransitions(t *testing.T) {
	fastFollow(t)
	sc := handScripted(t)
	writes := 0
	o := (&opener{st: readOnly{sc, &writes}}).options()
	r := cliWith(t, o, "status", "r_hand", "--store", memDSN, "--follow")
	if r.code != 0 || r.err != "" || r.out != handStatusText+handFollowed {
		t.Errorf("got %+v, want\n%s", r, handStatusText+handFollowed)
	}
	if sc.n != 5 {
		t.Errorf("%d reads, want 5: the status and four while following", sc.n)
	}
	if writes != 0 {
		t.Errorf("%d writes", writes)
	}
}

// With --json: the status object on one line, then one transition object
// per line, as status --json writes them in "transitions".
func TestFollowJSONLines(t *testing.T) {
	fastFollow(t)
	o := (&opener{st: handScripted(t)}).options()
	r := cliWith(t, o, "status", "r_hand", "--store", memDSN, "--follow", "--json")
	lines := strings.Split(strings.TrimSuffix(r.out, "\n"), "\n")
	if r.code != 0 || r.err != "" || len(lines) != 4 {
		t.Fatalf("got %+v", r)
	}
	plain := cliWith(t, (&opener{st: handStore(t, func(ctx context.Context, tx store.Tx) error {
		return handRun(ctx, tx, store.Gate{})
	})}).options(), "status", "r_hand", "--store", memDSN, "--json")
	want, _ := format.EncodeJSON(statusJSONOf(t, plain))
	if lines[0] != string(want) {
		t.Errorf("first line:\n%s\nwant\n%s", lines[0], want)
	}
	for i, w := range []string{
		`{"seq":3,"stage":"g","from":"input_required","to":"completed","event":"gate_answered","outcome":"approve","actor":"operator:ann","at":"2023-11-14T22:13:20.000Z"}`,
		`{"seq":4,"stage":"b","from":"submitted","to":"working","event":"stage_dispatched","outcome":null,"actor":"engine","at":"2023-11-14T22:13:20.000Z"}`,
		`{"seq":5,"stage":null,"from":"working","to":"completed","event":"run_completed","outcome":null,"actor":"engine","at":"2023-11-14T22:13:20.000Z"}`,
	} {
		if lines[i+1] != w {
			t.Errorf("line %d:\n%s\nwant\n%s", i+2, lines[i+1], w)
		}
	}
}

// hiding is a store whose transactions leave the transition with id hide
// out of Transitions while hidden is true: a transaction that committed
// late, as PostgreSQL's ids allow.
type hiding struct {
	store.Store
	hide   int64
	hidden *bool
}

func (h hiding) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	return h.Store.InTx(ctx, func(ctx context.Context, tx store.Tx) error { return fn(ctx, hidingTx{tx, h}) })
}

type hidingTx struct {
	store.Tx
	h hiding
}

func (t hidingTx) Transitions(ctx context.Context, runID string, limit int) ([]store.Transition, error) {
	all, err := t.Tx.Transitions(ctx, runID, limit)
	if err != nil || !*t.h.hidden {
		return all, err
	}
	var kept []store.Transition
	for _, tr := range all {
		if tr.ID != t.h.hide {
			kept = append(kept, tr)
		}
	}
	return kept, nil
}

// A transition with a lower id that appears after a higher one was printed
// is printed once, after it.
func TestFollowLateLowerID(t *testing.T) {
	fastFollow(t)
	hidden := true
	sc := handScripted(t)
	sc.steps = []func(context.Context, store.Tx) error{
		nil,
		func(ctx context.Context, tx store.Tx) error {
			if err := handGateAnswered(ctx, tx); err != nil {
				return err
			}
			return handNextStage(ctx, tx)
		},
		func(context.Context, store.Tx) error { hidden = false; return nil },
		handRunEnds,
	}
	// Id 3 is the gate's answer: hidden from the first read that has id 4.
	o := (&opener{st: hiding{sc, 3, &hidden}}).options()
	r := cliWith(t, o, "status", "r_hand", "--store", memDSN, "--follow")
	want := handStatusText + `  3 b: submitted → working stage_dispatched engine
  4 g: input_required → completed gate_answered [approve] operator:ann
  5 run: working → completed run_completed engine
`
	if r.code != 0 || r.err != "" || r.out != want {
		t.Errorf("got %+v, want\n%s", r, want)
	}
}

// cancelAfter is a store whose n-th InTx cancels the command's context
// before it reads.
type cancelAfter struct {
	store.Store
	n, at  int
	cancel context.CancelFunc
}

func (c *cancelAfter) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	c.n++
	if c.n == c.at {
		c.cancel()
	}
	return c.Store.InTx(ctx, fn)
}

// A signal while following ends the command with 130 and nothing more
// printed, whether it comes during the wait or the read.
func TestFollowInterrupted(t *testing.T) {
	fastFollow(t)
	for _, at := range []int{2, 3} {
		st := handStore(t, func(ctx context.Context, tx store.Tx) error { return handRun(ctx, tx, store.Gate{}) })
		ctx, cancel := context.WithCancel(context.Background())
		o := (&opener{st: &cancelAfter{Store: st, at: at, cancel: cancel}}).options()
		var out, errOut bytes.Buffer
		code := Main(ctx, []string{"status", "r_hand", "--store", memDSN, "--follow"}, IO{Out: &out, Err: &errOut}, o)
		cancel()
		if code != 130 || out.String() != handStatusText || errOut.String() != "" {
			t.Errorf("cancel at read %d: exit %d, out:\n%s\nerr: %q", at, code, out.String(), errOut.String())
		}
	}
	// A wait the context ends, once the status is out: no read after it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	followInterval = time.Hour
	st := handStore(t, func(ctx context.Context, tx store.Tx) error { return handRun(ctx, tx, store.Gate{}) })
	sc := &scripted{Store: st}
	var out, errOut syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- Main(ctx, []string{"status", "r_hand", "--store", memDSN, "--follow"}, IO{Out: &out, Err: &errOut},
			(&opener{st: sc}).options())
	}()
	for out.String() != handStatusText {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if code := <-done; code != 130 || out.String() != handStatusText || errOut.String() != "" || sc.n != 1 {
		t.Errorf("cancel in the wait: exit %d after %d reads, err %q, out:\n%s", code, sc.n, errOut.String(), out.String())
	}
}

// failAt is a store whose transactions fail one method from the n-th InTx
// on.
type failAt struct {
	store.Store
	method string
	at, n  int
}

func (f *failAt) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	f.n++
	if f.n < f.at {
		return f.Store.InTx(ctx, fn)
	}
	return failOne{f.Store, f.method}.InTx(ctx, fn)
}

// A read that fails while following ends the command as status's failed
// read does, exit 1.
func TestFollowReadFails(t *testing.T) {
	fastFollow(t)
	for _, method := range []string{"Run", "ListStageRuns", "Transitions"} {
		st := handStore(t, func(ctx context.Context, tx store.Tx) error { return handRun(ctx, tx, store.Gate{}) })
		o := (&opener{st: &failAt{Store: st, method: method, at: 3}}).options()
		r := cliWith(t, o, "status", "r_hand", "--store", memDSN, "--follow")
		if r.code != 1 || r.out != handStatusText || r.err != "sekaisen: error store "+method+" failed\n" {
			t.Errorf("%s: %+v", method, r)
		}
	}
}

// A run the store no longer holds while following: not found, exit 1,
// rather than waiting on for an end that cannot come.
func TestFollowRunGone(t *testing.T) {
	fastFollow(t)
	st := handStore(t, func(ctx context.Context, tx store.Tx) error { return handRun(ctx, tx, store.Gate{}) })
	o := (&opener{st: &failAt{Store: st, method: "Run:gone", at: 2}}).options()
	r := cliWith(t, o, "status", "r_hand", "--store", memDSN, "--follow")
	if r.code != 1 || r.out != handStatusText || r.err != "run r_hand not found\n" {
		t.Errorf("got %+v", r)
	}
}

// --follow draws no diagram.
func TestFollowMermaidRefused(t *testing.T) {
	r := cli(t, "status", "r_x", "--store", memDSN, "--follow", "--mermaid")
	if r.code != 2 || r.out != "" || r.err != "sekaisen: --follow cannot be used with --mermaid\nusage: "+statusUsage+"\n" {
		t.Errorf("got %+v", r)
	}
}

// syncBuffer is a bytes.Buffer safe to read while another goroutine writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// followAgainst follows r_hand on st through the default opener with argv's
// store flags, while write adds the three steps once the status is out.
func followAgainst(t *testing.T, writer store.Store, argv ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out, errOut syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- Main(ctx, append([]string{"status", "r_hand", "--follow"}, argv...), IO{Out: &out, Err: &errOut}, Options{})
	}()
	for !strings.Contains(out.String(), "transitions (last") {
		select {
		case code := <-done:
			t.Fatalf("exit %d before the run ended: %s %s", code, out.String(), errOut.String())
		case <-time.After(5 * time.Millisecond):
		}
	}
	for _, step := range []func(context.Context, store.Tx) error{handGateAnswered, handNextStage, handRunEnds} {
		if err := writer.InTx(ctx, step); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case code := <-done:
		if code != 0 || errOut.String() != "" || out.String() != handStatusText+handFollowed {
			t.Errorf("exit %d, err %q, out:\n%s", code, errOut.String(), out.String())
		}
	case <-ctx.Done():
		<-done
		t.Fatalf("still following: %s", out.String())
	}
}

// On SQLite: another connection's store writes, the command reads through
// sqlitestore.Inspect and sees each commit.
func TestFollowSQLite(t *testing.T) {
	fastFollow(t)
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := sqlitestore.Open(context.Background(), path, sqlitestore.Options{Harness: "cli@test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		return handRun(ctx, tx, store.Gate{})
	}); err != nil {
		t.Fatal(err)
	}
	followAgainst(t, st, "--store", "sqlite:"+path)
}

// On PostgreSQL: the engine's role writes, a read-only role follows.
func TestFollowPostgres(t *testing.T) {
	fastFollow(t)
	r := newPGRig(t)
	if err := r.fx.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		return handRun(ctx, tx, store.Gate{})
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGPASSFILE", r.passfile)
	followAgainst(t, r.fx.st, "--store", r.dsn(), "--schema", r.main, "--owner", r.owner)
}

// closingWriter takes ok writes, then fails every later one, as a pipe
// whose reader has gone.
type closingWriter struct{ ok int }

func (w *closingWriter) Write(p []byte) (int, error) {
	if w.ok == 0 {
		return 0, errors.New("broken pipe")
	}
	w.ok--
	return len(p), nil
}

// Out that stops taking lines ends the command with exit 1, whether it
// fails on the status or on a transition, rather than following on.
func TestFollowWriteFails(t *testing.T) {
	fastFollow(t)
	for _, ok := range []int{0, 1} {
		var errOut bytes.Buffer
		code := Main(context.Background(), []string{"status", "r_hand", "--store", memDSN, "--follow"},
			IO{Out: &closingWriter{ok: ok}, Err: &errOut}, (&opener{st: handScripted(t)}).options())
		if code != 1 {
			t.Errorf("after %d writes: exit %d, err %q", ok, code, errOut.String())
		}
	}
}

// handCanceledPending writes r_hand as canceled with its gate's stage run
// canceled and an abort of its turn still pending, and the cancel action
// submitted: the run has ended, its log has not.
func handCanceledPending(ctx context.Context, tx store.Tx) error {
	run, _, err := tx.Run(ctx, "r_hand")
	if err != nil {
		return err
	}
	run.Status = store.RunCanceled
	if ok, err := tx.UpdateRun(ctx, &run); err != nil || !ok {
		return errors.Join(err, errors.New("r_hand changed"))
	}
	g, _, err := tx.StageRun(ctx, "s_g")
	if err != nil {
		return err
	}
	g.State, g.AbortRunID = store.StateCanceled, "turn-1"
	if ok, err := tx.UpdateStageRun(ctx, &g); err != nil || !ok {
		return errors.Join(err, errors.New("s_g changed"))
	}
	if _, err := tx.InsertStageRun(ctx, store.StageRun{ID: "s_c", RunID: "r_hand", Stage: "undo", Attempt: 1, Visit: 1,
		State: store.StateSubmitted, CreatedAt: handTime}, store.InsertOptions{}); err != nil {
		return err
	}
	for _, tr := range []store.Transition{
		{RunID: "r_hand", StageRunID: "s_g", From: "input_required", To: "canceled", Event: "stage_canceled", Actor: "operator:ann", At: handTime},
		{RunID: "r_hand", From: "input_required", To: "canceled", Event: "run_canceled", Actor: "operator:ann", At: handTime},
		{RunID: "r_hand", StageRunID: "s_c", To: "submitted", Event: "stage_submitted", Actor: "engine", At: handTime},
	} {
		if _, err := tx.AppendTransition(ctx, tr); err != nil {
			return err
		}
	}
	return nil
}

// handAbortSettles answers the pending abort of s_g.
func handAbortSettles(ctx context.Context, tx store.Tx) error {
	g, _, err := tx.StageRun(ctx, "s_g")
	if err != nil {
		return err
	}
	g.AbortRunID = ""
	if ok, err := tx.UpdateStageRun(ctx, &g); err != nil || !ok {
		return errors.Join(err, errors.New("s_g changed"))
	}
	_, err = tx.AppendTransition(ctx, store.Transition{RunID: "r_hand", StageRunID: "s_g", From: "canceled", To: "canceled",
		Event: "abort_settled", Actor: "engine", At: handTime})
	return err
}

// handCancelActionDone completes the cancel action s_c.
func handCancelActionDone(ctx context.Context, tx store.Tx) error {
	c, _, err := tx.StageRun(ctx, "s_c")
	if err != nil {
		return err
	}
	c.State = store.StateCompleted
	if ok, err := tx.UpdateStageRun(ctx, &c); err != nil || !ok {
		return errors.Join(err, errors.New("s_c changed"))
	}
	_, err = tx.AppendTransition(ctx, store.Transition{RunID: "r_hand", StageRunID: "s_c", From: "submitted", To: "completed",
		Event: "cancel_action_completed", Actor: "engine", At: handTime})
	return err
}

// A run that has ended but whose log has not: the follower goes on until no
// stage run of it is live and none has an abort pending, so the cancel
// action's result and the abort's answer are printed.
func TestFollowUntilTheLogSettles(t *testing.T) {
	fastFollow(t)
	head := `  3 g: input_required → canceled stage_canceled operator:ann
  4 run: input_required → canceled run_canceled operator:ann
  5 undo: - → submitted stage_submitted engine
`
	settled := "g: canceled → canceled abort_settled engine\n"
	done := "undo: submitted → completed cancel_action_completed engine\n"
	// Settled in either order.
	for _, c := range []struct {
		steps []func(context.Context, store.Tx) error
		tail  string
	}{
		{[]func(context.Context, store.Tx) error{handAbortSettles, handCancelActionDone}, "  6 " + settled + "  7 " + done},
		{[]func(context.Context, store.Tx) error{handCancelActionDone, handAbortSettles}, "  6 " + done + "  7 " + settled},
	} {
		sc := handScripted(t)
		sc.steps = []func(context.Context, store.Tx) error{nil, handCanceledPending, nil, c.steps[0], c.steps[1]}
		r := cliWith(t, (&opener{st: sc}).options(), "status", "r_hand", "--store", memDSN, "--follow")
		if r.code != 0 || sc.n != 5 || r.out != handStatusText+head+c.tail {
			t.Errorf("exit %d after %d reads, out:\n%s\nwant\n%s", r.code, sc.n, r.out, handStatusText+head+c.tail)
		}
	}
	// Ended and settled already when status reads it: no wait.
	sc := handScripted(t)
	sc.steps = []func(context.Context, store.Tx) error{func(ctx context.Context, tx store.Tx) error {
		for _, step := range []func(context.Context, store.Tx) error{handCanceledPending, handAbortSettles, handCancelActionDone} {
			if err := step(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	}}
	if r := cliWith(t, (&opener{st: sc}).options(), "status", "r_hand", "--store", memDSN, "--follow"); r.code != 0 || sc.n != 1 {
		t.Errorf("settled at start: exit %d after %d reads", r.code, sc.n)
	}
	// Ended with an abort pending when status reads it: it follows.
	sc = handScripted(t)
	sc.steps = []func(context.Context, store.Tx) error{handCanceledPending, nil, handAbortSettles, handCancelActionDone}
	if r := cliWith(t, (&opener{st: sc}).options(), "status", "r_hand", "--store", memDSN, "--follow"); r.code != 0 || sc.n != 4 ||
		!strings.HasSuffix(r.out, "  6 g: canceled → canceled abort_settled engine\n  7 undo: submitted → completed cancel_action_completed engine\n") {
		t.Errorf("pending at start: exit %d after %d reads, out:\n%s", r.code, sc.n, r.out)
	}
}

// A status that shows the last 20 of a longer log: the follower knows every
// transition of it, prints none again and numbers on from the whole log.
func TestFollowLongLog(t *testing.T) {
	fastFollow(t)
	st := handStore(t, func(ctx context.Context, tx store.Tx) error {
		if err := handRun(ctx, tx, store.Gate{}); err != nil {
			return err
		}
		for range 23 {
			if _, err := tx.AppendTransition(ctx, store.Transition{RunID: "r_hand", StageRunID: "s_g", From: "input_required",
				To: "input_required", Event: "gate_reminded", Actor: "engine", At: handTime}); err != nil {
				return err
			}
		}
		return nil
	})
	sc := &scripted{Store: st, steps: []func(context.Context, store.Tx) error{nil, handRunEnds}}
	r := cliWith(t, (&opener{st: sc}).options(), "status", "r_hand", "--store", memDSN, "--follow")
	if r.code != 0 || !strings.Contains(r.out, "transitions (last 20 of 25):\n") ||
		!strings.HasSuffix(r.out, "  25 g: input_required → input_required gate_reminded engine\n  26 run: working → completed run_completed engine\n") {
		t.Errorf("got %+v", r)
	}
}

// --interval sets how long --follow waits between two reads.
func TestFollowInterval(t *testing.T) {
	old := followInterval
	followInterval = time.Hour // the default would never read again here
	t.Cleanup(func() { followInterval = old })
	sc := handScripted(t)
	writes := 0
	o := (&opener{st: readOnly{sc, &writes}}).options()
	start := time.Now()
	r := cliWith(t, o, "status", "r_hand", "--store", memDSN, "--follow", "--interval", "100ms")
	if r.code != 0 || r.err != "" || r.out != handStatusText+handFollowed {
		t.Errorf("got %+v, want\n%s", r, handStatusText+handFollowed)
	}
	if took := time.Since(start); took < 400*time.Millisecond || took > 30*time.Second {
		t.Errorf("four reads 100ms apart took %s", took)
	}
}

func TestFollowIntervalRefused(t *testing.T) {
	const bad = "sekaisen: --interval must be a duration from 100ms to 1h, such as 5s\nusage: " + statusUsage + "\n"
	for _, c := range []struct {
		args []string
		err  string
	}{
		{[]string{"--interval", "5s"}, "sekaisen: --interval needs --follow\nusage: " + statusUsage + "\n"},
		{[]string{"--follow", "--interval", "5"}, bad},
		{[]string{"--follow", "--interval", "soon"}, bad},
		{[]string{"--follow", "--interval", "99ms"}, bad},
		{[]string{"--follow", "--interval", "61m"}, bad},
		{[]string{"--follow", "--interval=-1s"}, bad},
	} {
		r := cli(t, append([]string{"status", "r_x", "--store", memDSN}, c.args...)...)
		if r.code != 2 || r.out != "" || r.err != c.err {
			t.Errorf("%q: got %+v", c.args, r)
		}
	}
}
