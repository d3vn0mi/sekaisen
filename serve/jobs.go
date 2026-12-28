package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/d3vn0mi/sekaisen/host"
)

const (
	// maxJobHandle is the longest handle a job's start may print.
	maxJobHandle = 4096
	// jobSweepAge is how long after its run ends a job's state is kept.
	jobSweepAge = 24 * time.Hour
	// jobSweepEvery is how often serve sweeps the jobs' state.
	jobSweepEvery = 24 * time.Hour
	// jobSweepDelay is how long after start serve first sweeps, so that a
	// run's on_cancel left pending while serve was down finds its jobs.
	jobSweepDelay = time.Hour
)

// jobState is what serve keeps of one job in one run: the handle its start
// printed, under the start's idempotency key, and how it ended once known.
type jobState struct {
	Run      string    `json:"run"`
	Job      string    `json:"job"`
	Key      string    `json:"idempotency_key"`
	Handle   string    `json:"handle"`
	Started  time.Time `json:"started"`
	Outcome  string    `json:"outcome,omitempty"`
	Canceled bool      `json:"canceled,omitempty"`
	// CancelRequested is set by a cancel action of the run, whatever the
	// state then: a start that ends after it cancels the job it started.
	CancelRequested bool `json:"cancel_requested,omitempty"`
}

// ended reports whether the job is over: done with an outcome, or canceled.
func (s jobState) ended() bool { return s.Outcome != "" || s.Canceled }

// jobStore keeps the jobs' state in a folder: one folder per run and one
// file per job in it, both named from hashes so that no run id or job name
// ever forms a path. Every read and write of a file happens under lock, which
// holds mu, for the goroutines of this process, and an flock on the folder's
// lock file, for the other serve processes that share the folder. The
// commands run outside it.
type jobStore struct {
	dir  string
	mu   sync.Mutex
	lock *os.File
}

// jobLockName is the lock file in the state folder.
const jobLockName = ".lock"

// openJobStore makes dir when it is missing, refuses a link, a folder of
// another user's or one that others can open, and opens its lock file,
// which also shows that it can be written.
func openJobStore(dir string) (*jobStore, error) {
	// Cleaned first: Lstat follows a link named with a trailing slash.
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("hooks.state_dir: %w", err)
	}
	// Lstat: a link is refused wherever it leads, since its owner can
	// repoint it.
	fi, err := os.Lstat(dir)
	switch {
	case err != nil:
		return nil, fmt.Errorf("hooks.state_dir: %w", err)
	case fi.Mode()&os.ModeSymlink != 0:
		return nil, fmt.Errorf("hooks.state_dir %s is a link; name the folder itself", dir)
	case !fi.IsDir():
		return nil, fmt.Errorf("hooks.state_dir %s is not a folder", dir)
	case fi.Mode().Perm()&0o077 != 0:
		return nil, fmt.Errorf("hooks.state_dir %s has mode %04o: it must be closed to other users (0700)", dir, fi.Mode().Perm())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("hooks.state_dir %s belongs to another user", dir)
	}
	f, err := os.OpenFile(filepath.Join(dir, jobLockName), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("hooks.state_dir cannot be written: %w", err)
	}
	return &jobStore{dir: dir, lock: f}, nil
}

// locked runs fn holding the store's lock.
func (s *jobStore) locked(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fd := int(s.lock.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX); err != nil {
		return fmt.Errorf("the state folder cannot be locked: %w", err)
	}
	defer func() {
		// The lock goes with the file when serve exits; an unlock that fails
		// leaves nothing to undo here.
		_ = syscall.Flock(fd, syscall.LOCK_UN)
	}()
	return fn()
}

// hashName is the file name for s: 128 bits of its SHA-256, in hex.
func hashName(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

func (s *jobStore) runDir(run string) string { return filepath.Join(s.dir, hashName(run)) }

func (s *jobStore) path(run, job string) string {
	return filepath.Join(s.runDir(run), hashName(job)+".json")
}

// load reads the state of job in run; false when there is none.
func (s *jobStore) load(run, job string) (st jobState, ok bool, err error) {
	err = s.locked(func() error {
		var err error
		st, ok, err = s.read(s.path(run, job))
		return err
	})
	return st, ok, err
}

// read reads one state file; the lock is held.
func (s *jobStore) read(path string) (jobState, bool, error) {
	data, err := os.ReadFile(path) //nolint:gosec // a path of the store's own, made of hashes
	if errors.Is(err, fs.ErrNotExist) {
		return jobState{}, false, nil
	}
	if err != nil {
		return jobState{}, false, err
	}
	var st jobState
	if err := json.Unmarshal(data, &st); err != nil {
		return jobState{}, false, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return st, true, nil
}

// write writes st in place of the state of its job, all at once: to a
// temporary file, synced, then renamed; the lock is held. The run's folder
// is synced after the rename, so the new file survives a crash.
func (s *jobStore) write(st jobState) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	dir := s.runDir(st.Run)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, s.path(st.Run, st.Job))
	}
	if err != nil {
		// The temporary file is left only when it cannot be removed either;
		// the write's own error is the one to report.
		_ = os.Remove(tmp)
		return err
	}
	d, err := os.Open(dir) //nolint:gosec // a path of the store's own, made of hashes
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// update applies fn to the state of job in run, under the key key, and
// saves it when fn reports a change. A state under another key, or none, is
// left alone: a newer start replaced it.
func (s *jobStore) update(run, job, key string, fn func(*jobState) bool) error {
	return s.locked(func() error {
		st, ok, err := s.read(s.path(run, job))
		if err != nil || !ok || st.Key != key || !fn(&st) {
			return err
		}
		return s.write(st)
	})
}

// listDir reads every state file in dir; the lock is held.
func (s *jobStore) listDir(dir string) ([]jobState, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []jobState
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		st, ok, err := s.read(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, st)
		}
	}
	return out, nil
}

// runEnded reports when run ended, and false while it has not ended or the
// store does not know it.
type runEnded func(ctx context.Context, run string) (time.Time, bool, error)

// sweep removes the state of every run that ended before before. A folder
// that cannot be read, or a run the store cannot answer for, is logged and
// left; the sweep goes on.
func (s *jobStore) sweep(ctx context.Context, ended runEnded, before time.Time, log *slog.Logger) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		log.Warn("jobs: the state folder cannot be read", "err", err.Error())
		return
	}
	for _, e := range entries {
		if !e.IsDir() || ctx.Err() != nil {
			continue
		}
		dir := filepath.Join(s.dir, e.Name())
		var states []jobState
		err := s.locked(func() error {
			var err error
			states, err = s.listDir(dir)
			return err
		})
		if err != nil {
			log.Warn("jobs: a run's state cannot be read", "dir", e.Name(), "err", err.Error())
			continue
		}
		if len(states) == 0 {
			continue
		}
		run := states[0].Run
		at, ok, err := ended(ctx, run)
		if err != nil {
			log.Warn("jobs: cannot tell whether a run has ended", "run", run, "err", err.Error())
			continue
		}
		if !ok || !at.Before(before) {
			continue
		}
		if err := s.locked(func() error { return os.RemoveAll(dir) }); err != nil {
			log.Warn("jobs: a run's state cannot be removed", "run", run, "err", err.Error())
		}
	}
}

// job is one configured job: its commands, as hooks of the kind job, and
// where its state is kept.
type job struct {
	name                string
	start, poll, cancel *hook // cancel is nil without a cancel command
	store               *jobStore
	log                 *slog.Logger
}

// registerJobs registers the names of every job of h and returns where
// their state is kept; nil, and nothing registered, without jobs.
func registerJobs(reg *host.Registry, h *HooksConfig, mk func(kind, name string, c HookConfig) *hook, log *slog.Logger) (*jobStore, error) {
	if len(h.Jobs) == 0 {
		return nil, nil
	}
	store, err := openJobStore(h.StateDir)
	if err != nil {
		return nil, err
	}
	step := func(name, step string, c HookConfig) *hook {
		hk := mk("job", name, c)
		hk.step = step
		return hk
	}
	jobs := map[string]*job{}
	for _, name := range slices.Sorted(maps.Keys(h.Jobs)) {
		c := h.Jobs[name]
		j := &job{name: name, start: step(name, "start", c.Start), poll: step(name, "poll", c.Poll), store: store, log: log}
		if c.Cancel != nil {
			j.cancel = step(name, "cancel", *c.Cancel)
		}
		jobs[name] = j
		if err := reg.RegisterAction(name+jobStartSuffix, j.startAction); err != nil {
			return nil, err
		}
		if err := reg.RegisterFact(name+jobDoneSuffix, j.done); err != nil {
			return nil, err
		}
		if err := reg.RegisterCheck(name+jobResultSuffix, j.result); err != nil {
			return nil, err
		}
		if j.cancel != nil {
			if err := reg.RegisterAction(name+jobCancelSuffix, j.cancelAction); err != nil {
				return nil, err
			}
		}
	}
	var cancelable []*job
	for _, name := range slices.Sorted(maps.Keys(jobs)) {
		if jobs[name].cancel != nil {
			cancelable = append(cancelable, jobs[name])
		}
	}
	if len(cancelable) == 0 {
		return store, nil
	}
	return store, reg.RegisterAction(jobsCancelAction, func(ctx context.Context, sc host.StageCtx, _ string) error {
		return cancelAll(ctx, sc, cancelable)
	})
}

// fail logs err, a failure of serve's own around the job's commands, and
// returns it. err names the job.
func (j *job) fail(sc host.StageCtx, err error) error {
	j.log.Warn("job failed", "name", j.name, "run", sc.RunID, "stage", sc.Stage, "err", err.Error())
	return err
}

// stateErr is the error for a state of run that cannot be read.
func (j *job) stateErr(sc host.StageCtx, err error) error {
	return j.fail(sc, fmt.Errorf("job %s: the state of run %s: %w", j.name, sc.RunID, err))
}

// state reads the job's state in sc's run; a job that has not started
// there is an error.
func (j *job) state(sc host.StageCtx) (jobState, error) {
	st, ok, err := j.store.load(sc.RunID, j.name)
	if err != nil {
		return jobState{}, j.stateErr(sc, err)
	}
	if !ok {
		return jobState{}, j.fail(sc, fmt.Errorf("job %s has not started in run %s", j.name, sc.RunID))
	}
	return st, nil
}

// startAction is <job>.start: it runs start and keeps the handle under key,
// unless the run's handle already has that key. An earlier job of the run
// that has not ended is canceled at the same time, so that each command has
// the whole call timeout for its own.
func (j *job) startAction(ctx context.Context, sc host.StageCtx, key string) error {
	prev, ok, err := j.store.load(sc.RunID, j.name)
	if err != nil {
		return j.stateErr(sc, err)
	}
	if ok && prev.Key == key {
		if prev.CancelRequested && !prev.Canceled && j.cancel != nil {
			// The run was canceled and the cancel of this job failed: a
			// repeat tries it again.
			return j.runCancel(ctx, sc, prev)
		}
		return nil
	}
	var wg sync.WaitGroup
	if ok && !prev.ended() && j.cancel != nil {
		// The new start goes ahead whether or not the earlier job could be
		// canceled: the hook logged the failure.
		wg.Go(func() {
			if err := j.runCancel(ctx, sc, prev); err == nil {
				j.log.Info("job replaced", "name", j.name, "run", sc.RunID, "earlier", prev.Key, "key", key)
			}
		})
	}
	defer wg.Wait()
	var handle string
	err = j.start.call(ctx, sc, callArgs{
		key: key,
		read: func(b []byte) error {
			if err := decodeAnswer(b, "handle", &handle); err != nil {
				return err
			}
			if handle == "" || len(handle) > maxJobHandle {
				return fmt.Errorf("the handle must be 1 to %d bytes", maxJobHandle)
			}
			return nil
		},
		shape: `{"handle": ...}`,
	})
	if err != nil {
		return err
	}
	st := jobState{Run: sc.RunID, Job: j.name, Key: key, Handle: handle, Started: sc.Now.UTC()}
	canceled := false
	err = j.store.locked(func() error {
		cur, ok, err := j.store.read(j.store.path(sc.RunID, j.name))
		if err != nil {
			return err
		}
		canceled = ok && cur.CancelRequested
		st.CancelRequested = canceled
		return j.store.write(st)
	})
	if err == nil && canceled {
		// The run was canceled while start ran: the job it started is
		// canceled now, as the cancel would have done.
		if j.cancel == nil {
			return nil
		}
		return j.runCancel(ctx, sc, st)
	}
	if err != nil {
		err = j.fail(sc, fmt.Errorf("job %s: the handle cannot be kept: %w", j.name, err))
		if j.cancel != nil {
			// The retry starts another job: this one is canceled, if it
			// can be, rather than left running unknown. A cancel that fails
			// is logged by its hook.
			_ = j.cancel.call(ctx, sc, callArgs{key: key, handle: handle})
		}
		return err
	}
	return nil
}

// pollOnce runs poll on st's handle: whether the job is done, and with
// which outcome.
func (j *job) pollOnce(ctx context.Context, sc host.StageCtx, st jobState) (string, bool, error) {
	var done bool
	var outcome string
	err := j.poll.call(ctx, sc, callArgs{
		key: st.Key, handle: st.Handle,
		read: func(b []byte) error {
			seen, err := decodeObject(b, map[string]any{"done": &done, "outcome": &outcome})
			switch {
			case err != nil:
				return err
			case !seen["done"]:
				return errors.New(`no value for "done"`)
			case done && outcome == "":
				return errors.New(`"done": true needs a non-empty "outcome"`)
			case !done && seen["outcome"]:
				return errors.New(`"outcome" is given only with "done": true`)
			}
			return nil
		},
		shape: `{"done": ..., "outcome": ...}`,
	})
	if err != nil || !done {
		return "", false, err
	}
	keep := func(s *jobState) bool {
		if s.ended() {
			return false
		}
		s.Outcome = outcome
		return true
	}
	if err := j.store.update(sc.RunID, j.name, st.Key, keep); err != nil {
		return "", false, j.fail(sc, fmt.Errorf("job %s: the outcome cannot be kept: %w", j.name, err))
	}
	return outcome, true, nil
}

// live reads the job's state in sc's run and refuses a canceled job.
func (j *job) live(sc host.StageCtx) (jobState, error) {
	st, err := j.state(sc)
	if err == nil && st.Canceled {
		err = j.fail(sc, fmt.Errorf("job %s was canceled", j.name))
	}
	return st, err
}

// done is <job>.done: whether the job of sc's run is done, from the kept
// outcome or from poll.
func (j *job) done(ctx context.Context, sc host.StageCtx) (bool, error) {
	st, err := j.live(sc)
	if err != nil {
		return false, err
	}
	if st.Outcome != "" {
		return true, nil
	}
	_, done, err := j.pollOnce(ctx, sc, st)
	return done, err
}

// result is <job>.result: the job's outcome, kept or polled; a job still
// running is an error.
func (j *job) result(ctx context.Context, sc host.StageCtx) (string, error) {
	st, err := j.live(sc)
	if err != nil {
		return "", err
	}
	if st.Outcome != "" {
		return st.Outcome, nil
	}
	outcome, done, err := j.pollOnce(ctx, sc, st)
	if err != nil {
		return "", err
	}
	if !done {
		return "", j.fail(sc, fmt.Errorf("job %s is still running", j.name))
	}
	return outcome, nil
}

// runCancel runs cancel on st's handle and, once it succeeds, keeps that the
// job was canceled.
func (j *job) runCancel(ctx context.Context, sc host.StageCtx, st jobState) error {
	if err := j.cancel.call(ctx, sc, callArgs{key: st.Key, handle: st.Handle}); err != nil {
		return err
	}
	mark := func(s *jobState) bool {
		if s.ended() {
			return false
		}
		s.Canceled = true
		return true
	}
	if err := j.store.update(st.Run, j.name, st.Key, mark); err != nil {
		return j.fail(sc, fmt.Errorf("job %s: the cancel cannot be kept: %w", j.name, err))
	}
	return nil
}

// cancelAction is <job>.cancel: it marks that the run's job is to be
// canceled, so that a start still running cancels the job it starts, and
// cancels the job it has unless that has ended. With no job yet, the mark
// is a state of its own, with no handle.
func (j *job) cancelAction(ctx context.Context, sc host.StageCtx, _ string) error {
	var st jobState
	var ok bool
	err := j.store.locked(func() error {
		var err error
		st, ok, err = j.store.read(j.store.path(sc.RunID, j.name))
		switch {
		case err != nil:
			return err
		case !ok:
			return j.store.write(jobState{Run: sc.RunID, Job: j.name, Started: sc.Now.UTC(), Canceled: true, CancelRequested: true})
		case st.CancelRequested:
			return nil
		}
		marked := st
		marked.CancelRequested = true
		return j.store.write(marked)
	})
	if err != nil {
		return j.stateErr(sc, err)
	}
	if !ok || st.ended() {
		return nil
	}
	return j.runCancel(ctx, sc, st)
}

// cancelAll is jobs.cancel: it runs each job's cancel action for sc's run,
// all at once so that each has the whole call timeout for its own, and
// returns the errors of the jobs it could not cancel together, in the jobs'
// order. One job's state that cannot be read stops no other's cancel.
func cancelAll(ctx context.Context, sc host.StageCtx, jobs []*job) error {
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Go(func() { errs[i] = j.cancelAction(ctx, sc, "") })
	}
	wg.Wait()
	return errors.Join(errs...)
}
