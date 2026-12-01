package engine

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store"
)

func TestWaitFor(t *testing.T) {
	r := newRig(t, flowSrc("w", "  w: { type: wait, for: 10m, next: done }\n"), nil)
	id := r.start(t, "flow", nil)
	r.tick(t)
	if row := r.rows(t, id)[0]; row.State != store.StateWorking || !row.WakeAt.Equal(t0.Add(10*time.Minute)) {
		t.Fatalf("row: %+v", row)
	}
	if got := r.find(t, id, "wait_started"); got != "submitted>working engine  {\"until\":"+msText(t0.Add(10*time.Minute))+"}" {
		t.Errorf("started: %s", got)
	}
	r.advance(t, 10*time.Minute-time.Millisecond)
	r.tick(t)
	if r.run(t, id).Status != store.RunWorking {
		t.Fatalf("ended early: %+v", r.run(t, id))
	}
	r.advance(t, time.Millisecond)
	r.tick(t)
	if run := r.run(t, id); run.Status != store.RunCompleted || run.CurrentStage != "done" {
		t.Fatalf("run: %+v", run)
	}
	want := []string{"run_created", "stage_submitted", "wait_started", "wait_elapsed", "run_ended"}
	if got := r.events(t, id); !reflect.DeepEqual(got, want) {
		t.Errorf("events: %v", got)
	}
	if got := r.find(t, id, "wait_elapsed"); got != `working>completed engine  {"next":"done"}` {
		t.Errorf("elapsed: %s", got)
	}
}

func msText(at time.Time) string { return numberText(float64(at.UnixMilli())) }

func TestWaitUntil(t *testing.T) {
	r := newRig(t, flowSrc("w", "  w: { type: wait, until: \"{{inputs.at}}\", next: done }\n"), nil)
	at := t0.Add(30 * time.Minute)
	id := r.start(t, "flow", map[string]any{"at": "  " + at.Format("2006-01-02T15:04:05.000Z") + " "})
	r.tick(t)
	if row := r.rows(t, id)[0]; !row.WakeAt.Equal(at) {
		t.Fatalf("wake %v", row.WakeAt)
	}
	r.advance(t, 30*time.Minute)
	r.tick(t)
	if r.run(t, id).Status != store.RunCompleted {
		t.Fatalf("run: %+v", r.run(t, id))
	}

	past := newRig(t, flowSrc("w", "  w: { type: wait, until: \"1970-01-01T00:00:00Z\", next: done }\n"), nil)
	id = past.start(t, "flow", nil)
	past.tick(t)
	if past.run(t, id).Status != store.RunCompleted {
		t.Errorf("a past until did not take next at once: %v", past.events(t, id))
	}
}

func TestWaitUntilUnreadable(t *testing.T) {
	for _, until := range []string{"{{inputs.missing}}", "{{inputs.year}}", "tomorrow", "2026-11-22T10:00:00"} {
		r := newRig(t, flowSrc("w", "  w: { type: wait, until: \""+until+"\", next: done }\n"), nil)
		id := r.start(t, "flow", map[string]any{"year": 2027})
		r.tick(t)
		if run := r.run(t, id); run.Status != store.RunFailed || run.CurrentStage != "failed" {
			t.Errorf("%s: run %+v", until, run)
		}
		rendered := until
		switch until {
		case "{{inputs.missing}}":
			rendered = "(unset: inputs.missing)"
		case "{{inputs.year}}":
			rendered = "2027"
		}
		want := `submitted>failed engine  {"error":"until is not an ISO 8601 date and time with a UTC offset","until":"` +
			until + `","rendered":"` + rendered + `","exhausted":true,"next":"failed"}`
		if got := r.find(t, id, "wait_invalid_until"); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", until, got, want)
		}
	}
}

func TestOrphanedStageRun(t *testing.T) {
	r := newRig(t, flowSrc("w", "  w: { type: wait, for: 10m, next: done }\n"), nil)
	id := r.start(t, "flow", nil)
	// The run ends without its live stage run (not something the engine does).
	if err := r.st.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		run, _, _ := tx.Run(ctx, id)
		run.Status, run.EndedAt = store.RunFailed, t0
		_, err := tx.UpdateRun(ctx, &run)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if row := r.rows(t, id)[0]; row.State != store.StateCanceled || !row.WakeAt.IsZero() {
		t.Errorf("row: %+v", row)
	}
	if got := r.find(t, id, "orphaned_stage_run"); got != `submitted>canceled engine  {"run":"failed"}` {
		t.Errorf("orphaned: %s", got)
	}
}

func TestStagesWithoutCapabilities(t *testing.T) {
	var checked []string
	r := newRig(t, flowSrc("c", checkReady), func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.ready", func(_ context.Context, sc host.StageCtx) (string, error) {
			checked = append(checked, sc.RunID)
			return "yes", nil
		})
	})
	r.h.OnCapabilities(func(context.Context) error { return errors.New("not ready") })
	id := r.start(t, "flow", nil)
	r.tick(t)
	if !reflect.DeepEqual(checked, []string{id}) || r.run(t, id).Status != store.RunCompleted {
		t.Fatalf("checked %v, run %+v", checked, r.run(t, id))
	}
	if got := r.errs.got(); !reflect.DeepEqual(got, []string{"not ready"}) {
		t.Errorf("reported: %q", got)
	}
}

// Host functions run at most Concurrency at a time, and each records its
// result when it arrives.
func TestStagesConcurrency(t *testing.T) {
	var (
		mu         sync.Mutex
		open, most int
	)
	release, entered := make(chan struct{}), make(chan struct{}, 5)
	r := newRig(t, flowSrc("c", checkReady), func(reg *host.Registry) {
		_ = reg.RegisterCheck("demo.ready", func(context.Context, host.StageCtx) (string, error) {
			mu.Lock()
			open++
			most = max(most, open)
			mu.Unlock()
			entered <- struct{}{}
			<-release
			mu.Lock()
			open--
			mu.Unlock()
			return "yes", nil
		})
	}, func(o *Options) { o.Concurrency = 2 })
	var runs []string
	for range 5 {
		runs = append(runs, r.start(t, "flow", nil))
	}
	done := make(chan error)
	go func() { done <- r.e.Tick(context.Background()) }()
	// Two calls start; each release lets the next one in.
	<-entered
	for i := range 5 {
		if i < 4 {
			<-entered
		}
		release <- struct{}{}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if most != 2 {
		t.Errorf("at most %d calls at once", most)
	}
	for _, id := range runs {
		if s := r.run(t, id).Status; s != store.RunCompleted {
			t.Errorf("%s: %s", id, s)
		}
	}
}
