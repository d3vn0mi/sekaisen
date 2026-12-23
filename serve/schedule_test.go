package serve

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
	"github.com/d3vn0mi/sekaisen/store/memstore"
)

// loopClock is a schedule loop's clock in a test: sleep moves it by what
// the loop asks, plus whatever jump the test set for that sleep, and ends
// the loop after the fires it wants.
type loopClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
	jumps  map[int]time.Duration // added to the sleep of that index
	fires  []time.Time
	want   int
}

func (c *loopClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *loopClock) sleep(_ context.Context, d time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.fires) >= c.want || len(c.sleeps) > 10000 {
		return false
	}
	c.now = c.now.Add(d + c.jumps[len(c.sleeps)])
	c.sleeps = append(c.sleeps, d)
	return true
}

func (c *loopClock) fire(context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fires = append(c.fires, c.now)
}

func schedule(t *testing.T, expr string) ScheduleConfig {
	t.Helper()
	return ScheduleConfig{Pipeline: "demo", Cron: expr, expr: mustCron(t, expr), loc: time.UTC}
}

func runLoop(t *testing.T, sc ScheduleConfig, c *loopClock) string {
	t.Helper()
	var logs bytes.Buffer
	s := newServer(&Config{}, &logs, deps{})
	s.scheduleLoop(context.Background(), "nightly", sc, c.Now, c.sleep, c.fire)
	return logs.String()
}

func times(ts []time.Time) string {
	var out []string
	for _, t := range ts {
		out = append(out, t.UTC().Format("01-02 15:04:05"))
	}
	return strings.Join(out, " ")
}

func TestScheduleFiresAtEachMatchingMinute(t *testing.T) {
	c := &loopClock{now: utc("2026-12-23 10:00:30"), want: 3}
	logs := runLoop(t, schedule(t, "*/15 * * * *"), c)
	if got := times(c.fires); got != "12-23 10:15:00 12-23 10:30:00 12-23 10:45:00" {
		t.Errorf("fired at %s", got)
	}
	for _, d := range c.sleeps {
		if d > time.Minute || d <= 0 {
			t.Fatalf("slept %s: the loop reads the clock at least once a minute", d)
		}
	}
	if !strings.Contains(logs, `msg=schedule schedule=nightly pipeline=demo next=2026-12-23T10:15:00Z`) {
		t.Errorf("logs: %s", logs)
	}
}

func TestScheduleDoesNotFireAgainInTheSameMinute(t *testing.T) {
	// A restart ten seconds after the 03:00 fire waits for the next day.
	c := &loopClock{now: utc("2026-12-23 03:00:10"), want: 1}
	runLoop(t, schedule(t, "0 3 * * *"), c)
	if got := times(c.fires); got != "12-24 03:00:00" {
		t.Errorf("fired at %s", got)
	}
}

func TestScheduleFiresOnceAfterALateWake(t *testing.T) {
	// The first sleep oversleeps by three hours: the missed 11:00, 12:00
	// and 13:00 fire once, then the loop goes on from the current minute.
	c := &loopClock{now: utc("2026-12-23 10:59:30"), want: 3, jumps: map[int]time.Duration{0: 3*time.Hour - 10*time.Second}}
	runLoop(t, schedule(t, "0 * * * *"), c)
	if got := times(c.fires); got != "12-23 13:59:50 12-23 14:00:00 12-23 15:00:00" {
		t.Errorf("fired at %s", got)
	}
}

func TestScheduleFollowsAClockSetBack(t *testing.T) {
	// At 10:30 the clock is set back to 08:30: the 09:00 fire comes next,
	// not 11:00.
	c := &loopClock{now: utc("2026-12-23 10:29:00"), want: 2, jumps: map[int]time.Duration{1: -2 * time.Hour}}
	runLoop(t, schedule(t, "0 * * * *"), c)
	if got := times(c.fires); got != "12-23 09:00:00 12-23 10:00:00" {
		t.Errorf("fired at %s", got)
	}
}

func TestScheduleStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := newServer(&Config{}, &bytes.Buffer{}, deps{})
	done := make(chan struct{})
	go func() {
		s.scheduleLoop(ctx, "n", schedule(t, "* * * * *"), time.Now, sleepCtx, func(context.Context) { t.Error("fired") })
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop")
	}
	if sleepCtx(ctx, time.Hour) {
		t.Error("sleepCtx went on after its context ended")
	}
	if !sleepCtx(context.Background(), time.Millisecond) {
		t.Error("sleepCtx stopped early")
	}
}

// scheduleRig is a Server over the control rig's engine and folder.
func scheduleRig(t *testing.T) (*rig, *Server, *bytes.Buffer, store.Store) {
	t.Helper()
	st := memstore.New()
	r := newRig(t, func(o *rigOptions) { o.store = st })
	write(t, filepath.Join(r.f.dir, "topic", "pipeline.yaml"), strings.Replace(strings.Replace(gatedPipeline, "id: gated", "id: topic", 1),
		"start: ask", "inputs:\n  type: object\n  properties:\n    topic: { type: string }\n  required: [topic]\nstart: ask", 1))
	r.f.Reload()
	var logs bytes.Buffer
	s := newServer(&Config{}, &logs, deps{})
	s.eng = r.e
	s.folder.Store(r.f)
	return r, s, &logs, st
}

func listRuns(t *testing.T, st store.Store) []store.Run {
	t.Helper()
	var runs []store.Run
	if err := st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		var err error
		runs, err = tx.ListRuns(ctx, store.RunFilter{Limit: 10})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return runs
}

func TestScheduledStart(t *testing.T) {
	r, s, logs, st := scheduleRig(t)
	five := 5
	sc := ScheduleConfig{Pipeline: "topic", Priority: &five, inputs: []byte(`{"topic":"release"}`)}
	s.scheduledStart(context.Background(), "nightly", sc)
	runs := listRuns(t, st)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v", runs)
	}
	run := runs[0]
	if run.Priority != 5 || string(run.Inputs) != `{"topic":"release"}` {
		t.Errorf("run = %+v", run)
	}
	v, err := r.e.Status(context.Background(), run.ID)
	if err != nil || len(v.Transitions) == 0 || v.Transitions[0].Actor != "schedule:nightly" {
		t.Errorf("transitions = %+v, %v", v.Transitions, err)
	}
	if !strings.Contains(logs.String(), "msg=\"schedule started a run\" schedule=nightly pipeline=topic run="+run.ID) {
		t.Errorf("logs: %s", logs)
	}
}

func TestScheduledStartFails(t *testing.T) {
	for _, c := range []struct {
		name string
		sc   ScheduleConfig
		want string
	}{
		{"missing", ScheduleConfig{Pipeline: "gone"}, `pipeline=gone err="no pipeline gone in the pipelines folder"`},
		{"refused", ScheduleConfig{Pipeline: "broken"}, `pipeline=broken err="pipeline broken is refused:`},
		{"invalid inputs", ScheduleConfig{Pipeline: "topic", inputs: []byte(`{"topic":7}`)}, `pipeline=topic err="invalid inputs: /topic: must be string"`},
		{"no inputs", ScheduleConfig{Pipeline: "topic"}, `pipeline=topic err="invalid inputs: /topic: is required"`},
	} {
		_, s, logs, st := scheduleRig(t)
		s.scheduledStart(context.Background(), "n", c.sc)
		if !strings.Contains(logs.String(), `level=WARN msg="schedule failed" schedule=n `+c.want) {
			t.Errorf("%s: logs: %s", c.name, logs)
		}
		if runs := listRuns(t, st); len(runs) != 0 {
			t.Errorf("%s: started %d runs", c.name, len(runs))
		}
	}
}

// cancelStore cancels a context once a transaction has ended, as SIGTERM
// arriving while a scheduled start commits would, and fails that
// transaction when told to.
type cancelStore struct {
	store.Store
	mu     sync.Mutex
	cancel context.CancelFunc
	fail   error
}

func (c *cancelStore) InTx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error {
	err := c.Store.InTx(ctx, fn)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
		if c.fail != nil {
			return c.fail
		}
	}
	return err
}

func TestScheduledStartAsServeStops(t *testing.T) {
	cs := &cancelStore{Store: memstore.New()}
	r := newRig(t, func(o *rigOptions) { o.store = cs })
	var logs bytes.Buffer
	s := newServer(&Config{}, &logs, deps{})
	s.eng = r.e
	s.folder.Store(r.f)

	// The run commits, then serve stops: the run is logged.
	ctx, cancel := context.WithCancel(context.Background())
	cs.mu.Lock()
	cs.cancel = cancel
	cs.mu.Unlock()
	s.scheduledStart(ctx, "n", ScheduleConfig{Pipeline: "demo"})
	if runs := listRuns(t, cs.Store); len(runs) != 1 || !strings.Contains(logs.String(), `msg="schedule started a run" schedule=n pipeline=demo run=`+runs[0].ID) {
		t.Errorf("runs %+v, logs: %s", runs, logs.String())
	}

	// A start that fails because serve stopped logs nothing.
	logs.Reset()
	ctx, cancel = context.WithCancel(context.Background())
	cs.mu.Lock()
	cs.cancel, cs.fail = cancel, context.Canceled
	cs.mu.Unlock()
	s.scheduledStart(ctx, "n", ScheduleConfig{Pipeline: "demo"})
	if logs.Len() != 0 {
		t.Errorf("logs after stop: %s", logs.String())
	}
}

// A start that fails is logged, and the schedule fires again at its next
// time.
func TestScheduleGoesOnAfterAFailedStart(t *testing.T) {
	_, s, logs, _ := scheduleRig(t)
	c := &loopClock{now: utc("2026-12-23 10:00:30"), want: 2}
	sc := ScheduleConfig{Pipeline: "gone", expr: mustCron(t, "* * * * *"), loc: time.UTC}
	s.scheduleLoop(context.Background(), "n", sc, c.Now, c.sleep, func(ctx context.Context) {
		s.scheduledStart(ctx, "n", sc)
		c.fire(ctx)
	})
	if got := strings.Count(logs.String(), `msg="schedule failed" schedule=n pipeline=gone`); got != 2 || times(c.fires) != "12-23 10:01:00 12-23 10:02:00" {
		t.Errorf("failed %d times at %s: %s", got, times(c.fires), logs)
	}
}

func TestScheduleLogsAMissingPipelineAtStart(t *testing.T) {
	_, s, logs, _ := scheduleRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, p := range []string{"gone", "broken", "demo"} {
		s.scheduleLoop(ctx, "n-"+p, ScheduleConfig{Pipeline: p, expr: mustCron(t, "0 3 * * *"), loc: time.UTC}, time.Now, sleepCtx, func(context.Context) {})
	}
	out := logs.String()
	for _, want := range []string{
		`level=WARN msg="schedule's pipeline is not in the pipelines folder" schedule=n-gone pipeline=gone`,
		`level=WARN msg="schedule's pipeline is refused" schedule=n-broken pipeline=broken`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("want %s in %s", want, out)
		}
	}
	if strings.Contains(out, "WARN msg=\"schedule's pipeline is not in the pipelines folder\" schedule=n-demo") ||
		strings.Contains(out, "WARN msg=\"schedule's pipeline is refused\" schedule=n-demo") {
		t.Errorf("demo warned: %s", out)
	}
}
