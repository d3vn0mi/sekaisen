package serve

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/d3vn0mi/sekaisen/format"
)

// scheduleTick is the longest a schedule sleeps before it reads the clock
// again, so a clock set forward or back is followed within it.
const scheduleTick = time.Minute

// scheduleActor is the actor a schedule's runs are started with.
func scheduleActor(name string) string { return "schedule:" + name }

// runSchedules runs every schedule of the configuration until ctx ends,
// each in its own goroutine under wg.
func (s *Server) runSchedules(ctx context.Context, wg *sync.WaitGroup) {
	now, sleep := s.deps.scheduleNow, s.deps.scheduleSleep
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	for _, name := range slices.Sorted(maps.Keys(s.cfg.Schedules)) {
		sc := s.cfg.Schedules[name]
		wg.Go(func() {
			s.scheduleLoop(ctx, name, sc, now, sleep, func(ctx context.Context) { s.scheduledStart(ctx, name, sc) })
		})
	}
}

// scheduleLoop fires the schedule at each minute its expression matches,
// until ctx ends or sleep says to stop. It first logs the schedule with
// its next time, and warns when its pipeline is missing from the folder or
// refused. A time that passed while the loop slept late fires once; the
// next time is then the first matching minute after the current one. A
// clock that goes back is followed: the next time is taken again from it.
func (s *Server) scheduleLoop(ctx context.Context, name string, sc ScheduleConfig,
	now func() time.Time, sleep func(context.Context, time.Duration) bool, fire func(context.Context),
) {
	if f := s.folder.Load(); f != nil {
		st, ok := f.State(sc.Pipeline)
		switch {
		case !ok:
			s.log.Warn("schedule's pipeline is not in the pipelines folder", "schedule", name, "pipeline", sc.Pipeline)
		case !st.Ready:
			s.log.Warn("schedule's pipeline is refused", "schedule", name, "pipeline", sc.Pipeline)
		}
	}
	// Wall clocks only: a monotonic reading would hide a clock set back.
	prev := now().Round(0)
	next, ok := sc.expr.next(prev, sc.loc)
	if !ok {
		s.noNextTime(name, sc)
		return
	}
	s.log.Info("schedule", "schedule", name, "pipeline", sc.Pipeline, "next", next.Format(time.RFC3339))
	for {
		n := now().Round(0)
		if n.Before(prev) {
			if next, ok = sc.expr.next(n, sc.loc); !ok {
				s.noNextTime(name, sc)
				return
			}
		}
		prev = n
		if d := next.Sub(n); d > 0 {
			if !sleep(ctx, min(d, scheduleTick)) {
				return
			}
			continue
		}
		fire(ctx)
		if ctx.Err() != nil {
			return
		}
		if next, ok = sc.expr.next(n, sc.loc); !ok {
			s.noNextTime(name, sc)
			return
		}
	}
}

// noNextTime logs a schedule that stops because its expression matches no
// time ahead. parseCron refuses such an expression; this keeps the stop
// from going unseen should one get through.
func (s *Server) noNextTime(name string, sc ScheduleConfig) {
	s.log.Warn("schedule has no next time and stops", "schedule", name, "pipeline", sc.Pipeline)
}

// sleepCtx waits d; false when ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// scheduledStart starts the schedule's run as the control socket's start
// does, with the actor schedule:<name>, and logs it: the run started, or
// why it was not. A start that failed because serve was stopping logs
// nothing; one that committed is logged whenever serve stops.
func (s *Server) scheduledStart(ctx context.Context, name string, sc ScheduleConfig) {
	var inputs any
	if sc.inputs != nil {
		v, err := format.DecodeJSON(sc.inputs)
		if err != nil {
			s.log.Warn("schedule failed", "schedule", name, "pipeline", sc.Pipeline, "err", "the inputs: "+err.Error())
			return
		}
		inputs = v
	}
	id, err := startRun(ctx, s.eng, s.folder.Load(), sc.Pipeline, inputs, sc.Priority, scheduleActor(name))
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		reason := s.clean(err)
		if ce, ok := errors.AsType[*ControlError](err); ok {
			reason = ce.Message // the kind is for the socket's clients
		}
		s.log.Warn("schedule failed", "schedule", name, "pipeline", sc.Pipeline, "err", reason)
		return
	}
	s.log.Info("schedule started a run", "schedule", name, "pipeline", sc.Pipeline, "run", id)
}
