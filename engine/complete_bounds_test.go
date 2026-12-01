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
