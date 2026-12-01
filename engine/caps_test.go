package engine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A caller waiting for the harness's capabilities while another caller's
// read is in flight gives up when its own ctx ends, not when that read's
// call timeout passes.
func TestCapabilitiesWaitHonoursContext(t *testing.T) {
	r := newRig(t, agentSrc(""), nil, func(o *Options) { o.CallTimeout = time.Minute })
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	r.h.OnCapabilities(func(context.Context) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return nil
	})
	first := make(chan error, 1)
	go func() {
		_, err := r.e.capabilities(context.Background())
		first <- err
	}()
	<-entered
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	waited := make(chan error, 1)
	go func() {
		_, err := r.e.capabilities(short)
		waited <- err
	}()
	select {
	case err := <-waited:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a waiter whose ctx ended: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("a waiter whose ctx ended still waits for the read in flight")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d reads", n)
	}
	if _, err := r.e.capabilities(context.Background()); err != nil || calls.Load() != 1 {
		t.Errorf("a read once made is kept: %v, %d reads", err, calls.Load())
	}
}

// Callers at the same time share one read, and a read that fails fails
// for all of them at once: none of them reads again in turn. The next
// caller after it reads again.
func TestCapabilitiesShareAFailedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, agentSrc(""), nil)
		var calls atomic.Int32
		release := make(chan struct{})
		r.h.OnCapabilities(func(context.Context) error {
			if calls.Add(1) == 1 {
				<-release
				return errors.New("not ready")
			}
			return nil
		})
		var wg sync.WaitGroup
		errs := make([]error, 3)
		for i := range errs {
			wg.Go(func() { _, errs[i] = r.e.capabilities(context.Background()) })
		}
		synctest.Wait()
		close(release)
		wg.Wait()
		for i, err := range errs {
			if err == nil || err.Error() != "not ready" {
				t.Errorf("caller %d: %v", i, err)
			}
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("%d reads for callers at the same time", n)
		}
		if _, err := r.e.capabilities(context.Background()); err != nil || calls.Load() != 2 {
			t.Errorf("the next caller: %v, %d reads", err, calls.Load())
		}
	})
}
