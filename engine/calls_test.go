package engine

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store"
)

func TestEachLimit(t *testing.T) {
	var (
		mu   sync.Mutex
		done []int
	)
	// One call in flight, so the first error to happen is item 1's: with
	// more, a slow scheduler may let item 3 fail first.
	err := eachLimit(context.Background(), []int{1, 2, 3, 4, 5}, 1, func(n int) error {
		time.Sleep(time.Millisecond)
		switch n {
		case 1:
			return errors.New("first")
		case 3:
			return errors.New("second")
		}
		mu.Lock()
		done = append(done, n)
		mu.Unlock()
		return nil
	})
	slices.Sort(done)
	if err == nil || err.Error() != "first" || !reflect.DeepEqual(done, []int{2, 4, 5}) {
		t.Errorf("err %v, done %v", err, done)
	}

	var open, most int
	_ = eachLimit(context.Background(), []int{1, 2, 3, 4, 5, 6}, 3, func(int) error {
		mu.Lock()
		open++
		most = max(most, open)
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		open--
		mu.Unlock()
		return nil
	})
	if most != 3 {
		t.Errorf("at most %d in flight", most)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ran := 0
	err = eachLimit(ctx, []int{1, 2, 3}, 1, func(int) error {
		ran++
		cancel()
		return nil
	})
	if ran != 1 || !errors.Is(err, context.Canceled) {
		t.Errorf("after the ctx ended: %d ran, %v", ran, err)
	}
	if err := eachLimit(context.Background(), []int(nil), 4, func(int) error { return errors.New("x") }); err != nil {
		t.Errorf("no items: %v", err)
	}
}

func TestCall(t *testing.T) {
	ctx := context.Background()
	v, err := call(ctx, time.Second, "x", func(context.Context) (int, error) { return 7, nil }, nil)
	if v != 7 || err != nil {
		t.Errorf("a call: %d %v", v, err)
	}
	_, err = call(ctx, 10*time.Millisecond, "check demo.slow", func(ctx context.Context) (int, error) {
		<-ctx.Done()
		return 0, errors.New("gave up")
	}, nil)
	var te *timeoutError
	if !errors.As(err, &te) || err.Error() != "check demo.slow timed out after 10 ms" {
		t.Errorf("past the timeout: %v", err)
	}
	_, err = call(ctx, 1500*time.Microsecond, "abortTurn", func(ctx context.Context) (int, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	}, nil)
	if err == nil || err.Error() != "abortTurn timed out after 1.5 ms" {
		t.Errorf("a fraction of a millisecond: %v", err)
	}
	// A deadline the function keeps itself is its own error, not a timeout.
	_, err = call(ctx, time.Second, "x", func(context.Context) (int, error) { return 0, context.DeadlineExceeded }, nil)
	if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &te) || callEnding(err) != store.EndingTurnError {
		t.Errorf("its own deadline: %v", err)
	}
	_, err = call(ctx, time.Second, "x", func(context.Context) (int, error) { panic("boom") }, nil)
	if err == nil || err.Error() != "boom" {
		t.Errorf("a panic: %v", err)
	}
	parent, cancel := context.WithCancel(ctx)
	go func() { time.Sleep(5 * time.Millisecond); cancel() }()
	_, err = call(parent, time.Minute, "x", func(context.Context) (int, error) { select {} }, nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("an ended parent: %v", err)
	}
	_, err = call(parent, time.Minute, "x", func(context.Context) (int, error) { return 0, errors.New("late") }, nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("an ended parent, answered: %v", err)
	}
}

func TestClip(t *testing.T) {
	a := strings.Repeat("a", 1000)
	if clip(a) != a {
		t.Error("1000 units were cut")
	}
	if got := clip(a + "b"); got != a+"…" {
		t.Errorf("1001 units: %d bytes", len(got))
	}
	// A pair that would straddle the cut goes whole.
	if got := clip(a[:999] + "😀"); got != a[:999]+"…" {
		t.Errorf("a pair at the cut: %q", got[990:])
	}
	if got := clip(a[:998] + "😀b"); got != a[:998]+"😀…" {
		t.Errorf("a pair before the cut: %q", got[990:])
	}
	if errorText(errors.New("")) != "(no error text)" || errorText(errors.New("x")) != "x" {
		t.Error("errorText")
	}
}

// A host function that ignores its ctx and blocks past the call timeout:
// the stage ends timeout on time, the tick is not held, and the late answer
// writes nothing.
func TestHostCallIgnoresContext(t *testing.T) {
	release, returned := make(chan struct{}), make(chan struct{})
	r := newRig(t, flowSrc("c", checkReady), func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.ready", func(context.Context, host.StageCtx) (string, error) {
			defer close(returned)
			<-release
			return "yes", nil
		})
	}, func(o *Options) { o.CallTimeout = 50 * time.Millisecond })
	id := r.start(t, "flow", nil)
	began := time.Now()
	r.tick(t)
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("the tick waited %s for the call", took)
	}
	if row := r.rows(t, id)[0]; row.State != store.StateFailed || row.Ending != store.EndingTimeout {
		t.Fatalf("row: %+v", row)
	}
	before := logOf(t, r.st, id)
	close(release)
	<-returned
	time.Sleep(10 * time.Millisecond) // let the abandoned call deliver its answer
	r.tick(t)
	if after := logOf(t, r.st, id); !reflect.DeepEqual(after, before) {
		t.Errorf("the late answer wrote:\n%q\nafter\n%q", after, before)
	}
	if run := r.run(t, id); run.Status != store.RunFailed {
		t.Errorf("run: %+v", run)
	}
}

// Nothing a caller or a host function changes in a value it was given or
// handed reaches the store, another call, or a later answer.
func TestValuesNotAliased(t *testing.T) {
	var seen []string
	r := newRig(t, `format: 1
id: flow
version: 1
start: draft
stages:
  draft: { type: agent, agent: drafter, brief: briefs/draft.md, outcomes: { drafted: { next: c1 } } }
  c1: { type: check, check: demo.mutate, outcomes: { ok: c2 } }
  c2: { type: check, check: demo.read, outcomes: { ok: done } }
  done: { type: end, status: completed }
  failed: { type: end, status: failed }
`, func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.mutate", func(_ context.Context, sc host.StageCtx) (string, error) {
			sc.Inputs.(*format.Object).Set("topic", "evil")
			pr, _ := sc.Field("draft", "pr")
			pr.(*format.Object).Set("url", "evil")
			tags, _ := sc.Field("draft", "tags")
			tags.([]any)[0] = "evil"
			again, _ := sc.Field("draft", "pr.url")
			seen = append(seen, again.(string))
			return "ok", nil
		})
		_ = reg.RegisterCheck("demo.read", func(_ context.Context, sc host.StageCtx) (string, error) {
			topic, _ := sc.Inputs.(*format.Object).Get("topic")
			url, _ := sc.Field("draft", "pr.url")
			tags, _ := sc.Field("draft", "tags")
			seen = append(seen, topic.(string), url.(string), tags.([]any)[0].(string))
			return "ok", nil
		})
	})
	inputs := format.NewObject()
	inputs.Set("topic", "x")
	id := r.start(t, "flow", inputs)
	inputs.Set("topic", "changed")
	mustComplete(t, r.e, id, "drafted", `{"pr":{"url":"u"},"tags":["a"]}`, "c1")
	r.tick(t)
	r.tick(t)
	if want := []string{"u", "x", "u", "a"}; !reflect.DeepEqual(seen, want) {
		t.Errorf("seen %q, want %q", seen, want)
	}
	if run := r.run(t, id); string(run.Inputs) != `{"topic":"x"}` || run.Status != store.RunCompleted {
		t.Errorf("run: %s %s", run.Inputs, run.Status)
	}
	if f := string(r.rows(t, id)[0].Fields); f != `{"pr":{"url":"u"},"tags":["a"]}` {
		t.Errorf("fields: %s", f)
	}
}

// A Tick made while a pass is in flight shares it.
func TestTickSharesThePass(t *testing.T) {
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	r := newRig(t, flowSrc("c", checkReady), func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.ready", func(context.Context, host.StageCtx) (string, error) {
			calls.Add(1)
			close(entered)
			<-release
			return "yes", nil
		})
	})
	id := r.start(t, "flow", nil)
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- r.e.Tick(context.Background()) }()
	<-entered
	go func() { second <- r.e.Tick(context.Background()) }()
	short, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := r.e.Tick(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a waiting tick whose ctx ended: %v", err)
	}
	select {
	case err := <-second:
		t.Fatalf("the second tick returned before the pass: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || r.run(t, id).Status != store.RunCompleted {
		t.Errorf("%d calls, run %+v", calls.Load(), r.run(t, id))
	}
	if err := testEngine(t, r.st).Tick(context.Background()); err != nil {
		t.Errorf("a completion-only tick: %v", err)
	}
}

func TestRun(t *testing.T) {
	checked := make(chan string, 4)
	r := newRig(t, flowSrc("c", checkReady), func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.ready", func(_ context.Context, sc host.StageCtx) (string, error) {
			checked <- sc.RunID
			return "yes", nil
		})
	}, func(o *Options) { o.TickInterval = 5 * time.Millisecond })
	a := r.start(t, "flow", nil)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error)
	go func() { stopped <- r.e.Run(ctx) }()
	if got := <-checked; got != a {
		t.Errorf("first tick checked %s", got)
	}
	b := r.start(t, "flow", nil)
	if got := <-checked; got != b {
		t.Errorf("a later tick checked %s", got)
	}
	cancel()
	if err := <-stopped; err != nil {
		t.Errorf("Run: %v", err)
	}
	if err := testEngine(t, r.st).Run(context.Background()); err != nil {
		t.Errorf("a completion-only Run: %v", err)
	}
}

// A host function that ignores its ctx is reported once, through OnError,
// when it still has not returned a while after its call was abandoned; one
// that returns once its ctx ends is not.
func TestAbandonedCallReported(t *testing.T) {
	release := make(chan struct{})
	r := newRig(t, flowSrc("c", "  c: { type: check, check: demo.slow, outcomes: { yes: done } }\n"), func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.slow", func(context.Context, host.StageCtx) (string, error) {
			<-release
			return "yes", nil
		})
	}, func(o *Options) { o.CallTimeout = 20 * time.Millisecond })
	r.start(t, "flow", nil)
	r.tick(t)
	deadline := time.Now().Add(5 * time.Second)
	for len(r.errs.got()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	want := []string{"check demo.slow did not return 20 ms after the engine stopped waiting for it; it ignores its ctx and its goroutine runs until it returns"}
	if got := r.errs.got(); !reflect.DeepEqual(got, want) {
		t.Errorf("reported %q", got)
	}
	close(release)
	time.Sleep(50 * time.Millisecond)
	if got := r.errs.got(); len(got) != 1 {
		t.Errorf("reported again: %q", got)
	}

	p := newRig(t, flowSrc("c", "  c: { type: check, check: demo.slow, outcomes: { yes: done } }\n"), func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.slow", func(ctx context.Context, _ host.StageCtx) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		})
	}, func(o *Options) { o.CallTimeout = 20 * time.Millisecond })
	p.start(t, "flow", nil)
	p.tick(t)
	time.Sleep(100 * time.Millisecond)
	if got := p.errs.got(); len(got) != 0 {
		t.Errorf("a call that honours its ctx was reported: %q", got)
	}
}
