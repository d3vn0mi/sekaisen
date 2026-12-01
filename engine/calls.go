package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/internal/jstext"
	"github.com/d3vn0mi/sekaisen/internal/token"
)

// Calls to the harness and to host functions run between transactions,
// each bounded by the call timeout on real time, whatever the engine's
// clock says, so a call that hangs cannot hold a tick.

// errCallTimeout is the cause of a call ctx whose call timeout passed.
var errCallTimeout = errors.New("the call timeout passed")

// timeoutError is a call that ran past the call timeout.
type timeoutError struct {
	name  string
	after time.Duration
}

func (e *timeoutError) Error() string {
	return fmt.Sprintf("%s timed out after %s ms", e.name, numberText(float64(e.after)/float64(time.Millisecond)))
}

// call runs fn with a ctx that ends once timeout passes and returns what fn
// returns, or a *timeoutError once the timeout passes first. fn runs on its
// own goroutine: a call that ignores its ctx is abandoned when the timeout
// passes, and whatever it returns later is dropped. Whether the call timed
// out is read from the call's own ctx, not from fn's error. A panic in fn is
// its error.
//
// When ctx itself ends, the call is abandoned and ctx's error returned; the
// caller records nothing, and the next tick asks again.
//
// Go cannot stop a call that ignores its ctx. An abandoned call that still
// has not returned once timeout has passed again is handed to abandoned,
// once, when abandoned is not nil.
func call[T any](ctx context.Context, timeout time.Duration, name string, fn func(ctx context.Context) (T, error), abandoned func(name string, after time.Duration)) (T, error) {
	cctx, cancel := context.WithTimeoutCause(ctx, timeout, errCallTimeout)
	defer cancel()
	type answer struct {
		v   T
		err error
	}
	done := make(chan answer, 1) // buffered: an abandoned call never blocks
	go func() {
		var a answer
		defer func() {
			if r := recover(); r != nil {
				a = answer{err: panicked(r)}
			}
			done <- a
		}()
		a.v, a.err = fn(cctx)
	}()
	var zero T
	select {
	case a := <-done:
		switch {
		case a.err == nil:
			return a.v, nil
		case ctx.Err() != nil:
			return zero, ctx.Err()
		case errors.Is(context.Cause(cctx), errCallTimeout):
			return zero, &timeoutError{name: name, after: timeout}
		}
		return zero, a.err
	case <-cctx.Done():
		if abandoned != nil {
			go watchAbandoned(done, timeout, func() { abandoned(name, timeout) })
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		return zero, &timeoutError{name: name, after: timeout}
	}
}

// watchAbandoned waits up to grace for an abandoned call to return, and
// calls report when it has not.
func watchAbandoned[A any](done <-chan A, grace time.Duration, report func()) {
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		report()
	}
}

// abandoned reports, through OnError, a call the engine stopped waiting for
// that did not return once its ctx ended.
func (e *Engine) abandoned(name string, after time.Duration) {
	e.report(fmt.Sprintf("%s did not return %s ms after the engine stopped waiting for it; "+
		"it ignores its ctx and its goroutine runs until it returns",
		name, numberText(float64(after)/float64(time.Millisecond))), nil)
}

// panicked is a recovered panic as an error with the panic's own text, as
// a thrown value reads in the reference.
func panicked(r any) error {
	if err, ok := r.(error); ok {
		return err
	}
	return errors.New(fmt.Sprint(r))
}

// eachLimit runs fn over items with at most limit calls in flight, started
// in order. An item that fails does not stop the others: every item runs,
// then the first error to happen is returned. Once ctx ends no further item
// starts, and ctx's error counts as that item's.
func eachLimit[T any](ctx context.Context, items []T, limit int, fn func(item T) error) error {
	var (
		mu    sync.Mutex
		next  int
		first error
		wg    sync.WaitGroup
	)
	take := func() (T, bool) {
		mu.Lock()
		defer mu.Unlock()
		var zero T
		if next >= len(items) {
			return zero, false
		}
		if err := ctx.Err(); err != nil {
			next = len(items)
			if first == nil {
				first = err
			}
			return zero, false
		}
		next++
		return items[next-1], true
	}
	for range min(limit, len(items)) {
		wg.Go(func() {
			for {
				item, ok := take()
				if !ok {
					return
				}
				if err := fn(item); err != nil {
					mu.Lock()
					if first == nil {
						first = err
					}
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	return first
}

// noErrorText stands for an error whose text is empty, so a stored error is
// never absent by accident and a change of error is always seen.
const noErrorText = "(no error text)"

// errorText is err's text, or noErrorText when it has none.
func errorText(err error) string {
	if s := err.Error(); s != "" {
		return s
	}
	return noErrorText
}

// maxErrorUnits is the longest error text kept in a transition, a limit's
// reason or a gate row, in UTF-16 code units.
const maxErrorUnits = 1000

// clip cuts text to maxErrorUnits UTF-16 code units and marks the cut with
// "…". A cut never splits a surrogate pair: one that would is made before
// the pair.
func clip(text string) string {
	if jstext.UnitLen(text) <= maxErrorUnits {
		return text
	}
	units, end := 0, 0
	for end < len(text) {
		r, n := jstext.DecodeRune(text[end:])
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > maxErrorUnits {
			break
		}
		units += w
		end += n
	}
	return text[:end] + "…"
}

// maxClassifiedBytes is how much of a harness error text, in bytes, the
// engine reads to classify how a turn ended. The refusal line of a usage
// limit sits near the start of a real error.
const maxClassifiedBytes = 64 * 1024

// cutBytes is text cut to at most n bytes, never inside a character.
func cutBytes(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && text[n]&0xC0 == 0x80 { // a continuation byte
		n--
	}
	return text[:n]
}

// bounded is what a harness said a turn ended with, as the engine reads
// it: the provider and model clipped, and the error text, with the token
// tok replaced first so a token echoed across the cut cannot leave a part
// behind, cut to what classifying it reads. The harness's own value is not
// changed.
func bounded(o adapter.RunOutcome, tok string) adapter.RunOutcome {
	if tok != "" {
		o.Error = strings.ReplaceAll(o.Error, tok, tokenMark)
	}
	o.Error = cutBytes(o.Error, maxClassifiedBytes)
	if o.Runtime != nil {
		o.Runtime = &adapter.Runtime{Provider: clip(o.Runtime.Provider), Model: clip(o.Runtime.Model)}
	}
	return o
}

// tokenMark stands in a harness error text for the attempt's token.
const tokenMark = "[token]"

// harnessText is the text of a harness error as the engine stores, logs or
// reports it: the attempt's token, which a harness may echo back from the
// message it was sent, replaced by tokenMark, then clipped. tok is empty
// when there is no token to hide.
func harnessText(text, tok string) string {
	if tok != "" {
		text = strings.ReplaceAll(text, tok, tokenMark)
	}
	return clip(text)
}

// harnessError is harnessText of err's text for the attempt whose
// idempotency key is key.
func (e *Engine) harnessError(err error, key string) string {
	return harnessText(errorText(err), e.tokenOf(key))
}

// tokenOf is the token of the attempt whose idempotency key is key, or ""
// on an engine that derives none.
func (e *Engine) tokenOf(key string) string {
	if e.secret == nil || key == "" {
		return ""
	}
	return token.Derive(e.secret, key)
}

// capsRead is a read of the harness's capabilities in flight. Every caller
// meanwhile waits on it, and gets what it got, a failure included.
type capsRead struct {
	done chan struct{}
	caps adapter.Capabilities
	err  error
}

// capabilities are the harness's capabilities, read once. Callers at the
// same time share one read; each waits on it only until its own ctx ends.
// A read that fails fails for every caller waiting on it and is not kept,
// so the next caller reads again.
func (e *Engine) capabilities(ctx context.Context) (adapter.Capabilities, error) {
	e.capsMu.Lock()
	if e.capsKnown {
		caps := e.caps
		e.capsMu.Unlock()
		return caps, nil
	}
	r := e.capsReading
	if r == nil {
		r = &capsRead{done: make(chan struct{})}
		e.capsReading = r
		// The read is not cut short when the caller that started it gives
		// up: the others wait on it. The call timeout bounds it.
		go e.readCapabilities(context.WithoutCancel(ctx), r)
	}
	e.capsMu.Unlock()
	select {
	case <-r.done:
		return r.caps, r.err
	case <-ctx.Done():
		return adapter.Capabilities{}, ctx.Err()
	}
}

// readCapabilities makes the read r and hands its answer to every caller
// waiting on it.
func (e *Engine) readCapabilities(ctx context.Context, r *capsRead) {
	caps, err := call(ctx, e.callTimeout, "capabilities", e.harness.Capabilities, e.abandoned)
	caps.SubscriptionProvider = clip(caps.SubscriptionProvider)
	e.capsMu.Lock()
	if err == nil {
		e.caps, e.capsKnown = caps, true
	}
	r.caps, r.err = caps, err
	e.capsReading = nil
	e.capsMu.Unlock()
	close(r.done)
}
