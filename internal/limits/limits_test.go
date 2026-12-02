package limits

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/store"
)

// TestRefusalLine pins the refusal pattern. The expected values are the
// reference's refusalLine, run in Node.js.
func TestRefusalLine(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"You've hit your limit \xed\xa0\x80 x\r y\u2028z\nnext", "You've hit your limit \xed\xa0\x80 x\r y\u2028z", true},
		{"turn failed: You've hit your session limit", "You've hit your session limit", true},
		{"You've hit your monthly limit", "", false},
		{"you've hit your limit", "", false},
		{"You've hit your  limit", "", false},
		{"You've hit your usage limitless", "You've hit your usage limitless", true},
		{"x You've hit your weekly limit\n", "You've hit your weekly limit", true},
		{"\xff\xfe You've hit your limit \xff tail", "You've hit your limit \xff tail", true},
		{"\U0001f600 You've hit your limit \U0001f600", "You've hit your limit \U0001f600", true},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := RefusalLine(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("RefusalLine(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestClassify(t *testing.T) {
	ended := func(e adapter.Ending, err string) adapter.RunOutcome {
		return adapter.RunOutcome{State: adapter.StateEnded, Ending: e, Error: err}
	}
	cases := []struct {
		name string
		o    adapter.RunOutcome
		sr   store.StageRun
		want string
	}{
		{"ok without a note", ended(adapter.EndingOK, ""), store.StageRun{DispatchSeq: 1}, NoResult},
		{"ok with a fresh note", ended(adapter.EndingOK, ""), store.StageRun{DispatchSeq: 2, ProgressSeq: 2}, Continue},
		{"ok with an earlier turn's note", ended(adapter.EndingOK, ""), store.StageRun{DispatchSeq: 2, ProgressSeq: 1}, NoResult},
		{"no note and nothing dispatched", ended(adapter.EndingOK, ""), store.StageRun{}, NoResult},
		{"an error", ended(adapter.EndingError, "boom"), store.StageRun{DispatchSeq: 1}, TurnError},
		{"a refusal", ended(adapter.EndingError, "You've hit your limit"), store.StageRun{DispatchSeq: 1}, UsageLimited},
		{"a killed turn with a refusal", ended(adapter.EndingKilled, "x\nYou've hit your weekly limit \u00b7 resets 7pm"), store.StageRun{}, UsageLimited},
		{"a timeout without text", ended(adapter.EndingTimeout, ""), store.StageRun{}, TurnError},
		// The ending decides first: a refusal text on an ok turn is not read.
		{"ok with a refusal text", ended(adapter.EndingOK, "You've hit your limit"), store.StageRun{DispatchSeq: 1, ProgressSeq: 1}, Continue},
	}
	for _, c := range cases {
		got, err := Classify(c.o, c.sr)
		if err != nil || got != c.want {
			t.Errorf("%s: Classify = %q, %v; want %q", c.name, got, err, c.want)
		}
	}
	for _, state := range []adapter.RunState{adapter.StateRunning, adapter.StateUnknown} {
		got, err := Classify(adapter.RunOutcome{State: state}, store.StageRun{})
		if !errors.Is(err, errNotEnded) || got != "" {
			t.Errorf("Classify(%s) = %q, %v; want the not-ended error", state, got, err)
		}
		if want := "the turn has not ended (" + string(state) + ")"; err.Error() != want {
			t.Errorf("error text %q, want %q", err.Error(), want)
		}
	}
	if NoResult != "no_result" || TurnError != "turn_error" || UsageLimited != "usage_limited" || Continue != "continue" {
		t.Error("ending names moved")
	}
}

func TestPinned(t *testing.T) {
	if DefaultPause != 3_600_000*time.Millisecond || ResetGrace != 300_000*time.Millisecond {
		t.Errorf("pause %v, grace %v", DefaultPause, ResetGrace)
	}
	if ProviderScope != "provider" || PolicyScope != "policy" || DefaultProvider != "default" {
		t.Error("scope names moved")
	}
}

func TestPausedReason(t *testing.T) {
	if got := PausedReason(ProviderScope, "included"); got != "paused:provider:included" {
		t.Errorf("got %q", got)
	}
	if got := PausedReason(PolicyScope, "a,b"); got != "paused:policy:a,b" {
		t.Errorf("got %q", got)
	}
	for reason, want := range map[string]bool{
		"paused:provider:x": true, "paused:policy:a,b": true, "paused:": true,
		"wip:drafter": false, "lane_full": false, "": false, "Paused:provider:x": false,
	} {
		if IsPause(reason) != want {
			t.Errorf("IsPause(%q) = %v", reason, !want)
		}
	}
}

func TestRefusedProvider(t *testing.T) {
	sub := adapter.Capabilities{SubscriptionProvider: "included"}
	cases := []struct {
		name string
		rt   *adapter.Runtime
		caps adapter.Capabilities
		want string
	}{
		{"the turn's own provider", &adapter.Runtime{Provider: "metered"}, sub, "metered"},
		{"the harness's subscription", nil, sub, "included"},
		{"neither", nil, adapter.Capabilities{}, DefaultProvider},
		// The reference falls back only on an absent runtime, not an empty name.
		{"an empty name the turn gave", &adapter.Runtime{}, sub, ""},
	}
	for _, c := range cases {
		if got := RefusedProvider(c.rt, c.caps); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestAllowedSet(t *testing.T) {
	sub := adapter.Capabilities{SubscriptionProvider: "included"}
	allow := func(p ...string) format.Providers { return format.Providers{Policy: format.PolicyAllow, Allow: p} }
	cases := []struct {
		name  string
		p     format.Providers
		caps  adapter.Capabilities
		want  []string
		judge bool
	}{
		{"fleet", format.Providers{Policy: format.PolicyFleet}, sub, nil, false},
		{"no policy set", format.Providers{}, sub, nil, false},
		{"subscription", format.Providers{Policy: format.PolicySubscription}, sub, []string{"included"}, true},
		{"subscription without a provider", format.Providers{Policy: format.PolicySubscription}, adapter.Capabilities{}, []string{}, true},
		{"allow, sorted and deduplicated", allow("other", "included", "other"), sub, []string{"included", "other"}, true},
		{"allow, empty", allow(), sub, []string{}, true},
		// JavaScript sorts by UTF-16 code units: an astral character (a
		// surrogate pair, from U+D800) sorts before U+FF21, though its UTF-8
		// bytes sort after.
		{"allow, UTF-16 order", allow("\uff21", "\U0001f600", "b"), sub, []string{"b", "\U0001f600", "\uff21"}, true},
	}
	for _, c := range cases {
		got, ok := AllowedSet(c.p, c.caps)
		if ok != c.judge || !slices.Equal(got, c.want) || (c.judge && got == nil) {
			t.Errorf("%s: AllowedSet = %q, %v; want %q, %v", c.name, got, ok, c.want, c.judge)
		}
	}
	in := []string{"b", "a"}
	if _, _ = AllowedSet(allow(in...), sub); in[0] != "b" {
		t.Error("AllowedSet sorted its input")
	}
	if got := PolicyKey([]string{"included", "other"}); got != "included,other" {
		t.Errorf("PolicyKey = %q", got)
	}
	if got := PolicyKey(nil); got != "" {
		t.Errorf("PolicyKey(nil) = %q", got)
	}
}

func TestRuntimeUnreported(t *testing.T) {
	blind := adapter.Capabilities{SubscriptionProvider: "included"}
	seeing := adapter.Capabilities{SubscriptionProvider: "included", ReportsRuntime: true}
	cases := []struct {
		name string
		p    format.Providers
		caps adapter.Capabilities
		want string
	}{
		{"subscription, blind", format.Providers{Policy: format.PolicySubscription}, blind,
			"providers: subscription needs the provider each turn ran on, and the harness cannot report which provider ran"},
		{"allow, blind", format.Providers{Policy: format.PolicyAllow, Allow: []string{"included"}}, blind,
			"providers: allow needs the provider each turn ran on, and the harness cannot report which provider ran"},
		{"fleet, blind", format.Providers{Policy: format.PolicyFleet}, blind, ""},
		{"no policy set, blind", format.Providers{}, blind, ""},
		{"subscription, reported", format.Providers{Policy: format.PolicySubscription}, seeing, ""},
		{"allow, reported", format.Providers{Policy: format.PolicyAllow}, seeing, ""},
	}
	for _, c := range cases {
		got, ok := RuntimeUnreported(c.p, c.caps)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("%s: RuntimeUnreported = %q, %v; want %q", c.name, got, ok, c.want)
		}
	}
}

func TestDegradedPolicy(t *testing.T) {
	sub := adapter.Capabilities{SubscriptionProvider: "included"}
	on := func(p string) *adapter.Runtime { return &adapter.Runtime{Provider: p, Model: "m"} }
	subscription := format.Providers{Policy: format.PolicySubscription}
	cases := []struct {
		name string
		p    format.Providers
		rt   *adapter.Runtime
		caps adapter.Capabilities
		want string
		ok   bool
	}{
		{"fleet accepts any provider", format.Providers{Policy: format.PolicyFleet}, on("metered"), sub, "", false},
		{"subscription on the subscription", subscription, on("included"), sub, "", false},
		{"subscription on another provider", subscription, on("metered"), sub, "included", true},
		{"subscription with no provider reported", subscription, on("metered"), adapter.Capabilities{}, "", false},
		{"no runtime", subscription, nil, sub, "", false},
		{"allow, inside", format.Providers{Policy: format.PolicyAllow, Allow: []string{"other", "included"}}, on("other"), sub, "", false},
		{"allow, outside", format.Providers{Policy: format.PolicyAllow, Allow: []string{"other", "included"}}, on("metered"), sub, "included,other", true},
		{"an empty provider name is outside", subscription, on(""), sub, "included", true},
	}
	for _, c := range cases {
		got, ok := DegradedPolicy(c.p, c.rt, c.caps)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: DegradedPolicy = %q, %v; want %q, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

func ms(n int64) time.Time { return time.UnixMilli(n).UTC() }

func limit(scope, key string, until int64) store.Limit {
	return store.Limit{Scope: scope, Key: key, PausedUntil: ms(until), Reason: "test", SetAt: ms(0)}
}

var caps = adapter.Capabilities{TurnCap: 10 * time.Minute, MaxConcurrent: 8, CanAbort: true, SubscriptionProvider: "included"}

// TestPauseReason ports the pause cases of the reference's scheduler tests.
func TestPauseReason(t *testing.T) {
	fleet := format.Providers{Policy: format.PolicyFleet}
	subscription := format.Providers{Policy: format.PolicySubscription}
	allow := format.Providers{Policy: format.PolicyAllow, Allow: []string{"included", "other"}}
	row := store.StageRun{ID: "a", RunID: "r1", Stage: "draft", State: store.StateSubmitted}
	reason := func(sr store.StageRun, p format.Providers, limits []store.Limit, now int64) string {
		got, ok := PauseReason(sr, p, limits, caps, ms(now))
		if ok == (got == "") {
			t.Fatalf("PauseReason = %q, %v", got, ok)
		}
		return got
	}

	t.Run("a paused provider holds until the limit expires", func(t *testing.T) {
		limits := []store.Limit{limit(ProviderScope, "included", 2000)}
		if got := reason(row, fleet, limits, 1999); got != "paused:provider:included" {
			t.Errorf("at 1999: %q", got)
		}
		if got := reason(row, fleet, limits, 2000); got != "" {
			t.Errorf("at 2000: %q", got)
		}
	})

	t.Run("holds by provider policy as usage limits rule", func(t *testing.T) {
		reasons := func(limits ...store.Limit) [3]string {
			return [3]string{
				reason(row, fleet, limits, 1000),
				reason(row, subscription, limits, 1000),
				reason(row, allow, limits, 1000),
			}
		}
		cases := []struct {
			limit store.Limit
			want  [3]string
		}{
			// Fleet is held by any provider limit, never by a policy limit.
			{limit(ProviderScope, "metered", 5000), [3]string{"paused:provider:metered", "", ""}},
			{limit(PolicyScope, "included", 5000), [3]string{"", "paused:policy:included", ""}},
			// A provider in the allowed set holds; the policy key is the set.
			{limit(ProviderScope, "other", 5000), [3]string{"paused:provider:other", "", "paused:provider:other"}},
			{limit(PolicyScope, "included,other", 5000), [3]string{"", "", "paused:policy:included,other"}},
			{limit(ProviderScope, "included", 5000), [3]string{"paused:provider:included", "paused:provider:included", "paused:provider:included"}},
		}
		for _, c := range cases {
			if got := reasons(c.limit); got != c.want {
				t.Errorf("%s:%s holds fleet, subscription, allow as %q, want %q", c.limit.Scope, c.limit.Key, got, c.want)
			}
		}
	})

	t.Run("a row's own refused provider holds it before a policy limit", func(t *testing.T) {
		// Refused on metered, outside its allowed set: only its own wait
		// reason remembers that provider.
		held := row
		held.WaitReason = "paused:provider:metered"
		held.HeldSince = ms(500)
		limits := []store.Limit{limit(PolicyScope, "included", 2000), limit(ProviderScope, "metered", 3000)}
		if got := reason(held, subscription, limits, 1000); got != "paused:provider:metered" {
			t.Errorf("at 1000: %q", got)
		}
		// The policy limit ends first; the row stays held on its own provider.
		if got := reason(held, subscription, limits, 2500); got != "paused:provider:metered" {
			t.Errorf("at 2500: %q", got)
		}
		if got := reason(held, subscription, limits, 3000); got != "" {
			t.Errorf("at 3000: %q", got)
		}
		// Without its own reason the row sees only the policy limit.
		if got := reason(row, subscription, limits, 1000); got != "paused:policy:included" {
			t.Errorf("a row refused elsewhere: %q", got)
		}
		// The same reason on a row no pause holds names no pause.
		unheld := held
		unheld.HeldSince = time.Time{}
		if got := reason(unheld, subscription, limits, 1000); got != "paused:policy:included" {
			t.Errorf("a row no pause holds: %q", got)
		}
	})

	t.Run("the first live provider limit names the pause", func(t *testing.T) {
		limits := []store.Limit{limit(ProviderScope, "a", 500), limit(ProviderScope, "b", 5000), limit(ProviderScope, "c", 5000)}
		if got := reason(row, fleet, limits, 1000); got != "paused:provider:b" {
			t.Errorf("got %q", got)
		}
		// A wait reason naming a provider with no live limit changes nothing.
		gone := row
		gone.WaitReason = "paused:provider:a"
		if got := reason(gone, fleet, limits, 1000); got != "paused:provider:b" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("no limits", func(t *testing.T) {
		if got := reason(row, allow, nil, 1000); got != "" {
			t.Errorf("got %q", got)
		}
	})
}
