package engine

import (
	"reflect"
	"strings"
	"testing"
)

// Fields text over 1 MiB is refused before it is decoded, for any token,
// and the refusal writes nothing; text of 1 MiB exactly goes on to the
// usual checks.
func TestCompleteFieldsTextBound(t *testing.T) {
	const want = "fields are larger than 1 MiB; put large content in an artifact and pass its location"
	r := loopRig(t)
	id, tok := r.started(t)
	before := logOf(t, r.st, id)
	over := raw(`{"pr_url":"` + strings.Repeat("x", 1<<20) + `"}`)
	for _, token := range []string{tok, "an-unknown-token-that-no-attempt-was-handed"} {
		if got := r.complete(t, CompleteParams{Token: token, Outcome: "drafted", Fields: over}); got != deny(want) {
			t.Errorf("over 1 MiB: %.120q", got.Error)
		}
	}
	if got := logOf(t, r.st, id); !reflect.DeepEqual(got, before) {
		t.Errorf("the refusal wrote: %q", got[len(before):])
	}
	head := `{"pr_url":"u"`
	exact := raw(head + strings.Repeat(" ", 1<<20-len(head)-1) + `}`)
	if len(exact) != 1<<20 {
		t.Fatalf("%d bytes", len(exact))
	}
	if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", Fields: exact}); !got.OK {
		t.Errorf("1 MiB exactly: %+v", got)
	}
}

// The caller a harness names is clipped before any use, as every other
// text a harness hands the engine is: in a refusal, and in the actor of a
// logged refusal.
func TestCallerClipped(t *testing.T) {
	big := strings.Repeat("a", 1<<20)
	clipped := strings.Repeat("a", maxErrorUnits) + "…"
	r := loopRig(t)
	id, tok := r.started(t)
	if got := r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", CallerAgent: big}); got != deny("this stage belongs to agent drafter, not "+clipped) {
		t.Errorf("complete: %.80q", got.Error)
	}
	if got := r.progress(t, ProgressParams{Token: tok, Note: "n", CallerAgent: big}); got != deny("this stage belongs to agent drafter, not "+clipped) {
		t.Errorf("progress: %.80q", got.Error)
	}
	r.pastLag(t)
	reconcile(t, r.restarted(t, nil))
	r.complete(t, CompleteParams{Token: tok, Outcome: "drafted", CallerAgent: big})
	r.progress(t, ProgressParams{Token: tok, Note: "n", CallerAgent: big})
	_, _, ts := snapshot(t, r.st, id)
	n := 0
	for _, tr := range ts {
		if tr.Event == "completion_refused" || tr.Event == "progress_refused" {
			n++
			if tr.Actor != "agent:"+clipped {
				t.Errorf("%s actor: %d bytes", tr.Event, len(tr.Actor))
			}
		}
	}
	if n != 2 {
		t.Errorf("%d refusals logged", n)
	}
}
