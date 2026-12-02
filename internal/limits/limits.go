// Package limits holds the pure rules of usage limits and provider policy:
// whether a turn was refused for a usage limit, when that limit resets,
// which pause a turn sets, and whether a pause holds a stage run. It reads
// nothing and writes nothing; the engine stores what it decides.
//
// Two kinds of pause share the store's limits:
//
//   - provider:<p>: a turn was refused for a usage limit, so the harness's
//     whole fallback chain failed on p.
//   - policy:<key>: a turn of a subscription or allow pipeline ran on a
//     provider outside its allowed set. <key> is that set, sorted, without
//     duplicates and comma-joined, so subscription and an allow list of just
//     the subscription provider share one.
package limits

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/internal/jstext"
	"github.com/d3vn0mi/sekaisen/store"
)

// DefaultPause is how long a pause lasts when the refusal gives no usable
// reset time, and how long a degraded turn pauses its policy.
const DefaultPause = time.Hour

// ResetGrace is how long a pause lasts when the reset it names passed
// within the last DefaultPause: the reset is about to take effect.
const ResetGrace = 5 * time.Minute

// The scopes of a limit.
const (
	ProviderScope = "provider"
	PolicyScope   = "policy"
)

// DefaultProvider is the provider named when neither the turn nor the
// harness gives one.
const DefaultProvider = "default"

// The ways Classify reads a turn that ended without stage_complete.
const (
	// Continue: the turn ended well and left a fresh progress note.
	Continue = "continue"
	// NoResult: the turn ended well without a result or a fresh note.
	NoResult = string(store.EndingNoResult)
	// TurnError: the turn failed for another reason than a usage limit.
	TurnError = string(store.EndingTurnError)
	// UsageLimited: the turn was refused for a usage limit.
	UsageLimited = string(store.EndingUsageLimited)
)

// refusal is the line a harness prints when a subscription limit refused
// the turn. `[^\n]*` keeps a carriage return or U+2028 inside the line, as
// the reference's pattern does.
var refusal = mustCompile(`You've hit your (session |usage |weekly )?limit[^\n]*`)

// mustCompile compiles one of this package's fixed patterns. They are
// ECMAScript patterns written without flags, every class spelled out, so
// that no difference between regexp2 and JavaScript in `.`, `$`, `\s`, `\d`
// or case folding can change what they match.
func mustCompile(pattern string) *regexp2.Regexp {
	return regexp2.MustCompile(pattern, regexp2.ECMAScript)
}

// group is the text of a match's group n, cut from s itself so that every
// byte survives: regexp2 matches over runes, and rebuilding a string from
// them would turn a lone surrogate or an invalid byte into U+FFFD. ok is
// false when the group did not take part in the match.
func group(s string, m *regexp2.Match, n int) (string, bool) {
	g := m.GroupByNumber(n)
	if g == nil || len(g.Captures) == 0 {
		return "", false
	}
	start := byteOffset(s, 0, 0, g.Index)
	end := byteOffset(s, start, g.Index, g.Index+g.Length)
	return s[start:end], true
}

// byteOffset walks s from byte from, which is rune index at, to rune index
// to, decoding as []rune(s) does (one rune per invalid byte).
func byteOffset(s string, from, at, to int) int {
	for at < to && from < len(s) {
		_, size := utf8.DecodeRuneInString(s[from:])
		from += size
		at++
	}
	return from
}

// find runs re on s from its start, as RegExp.exec does without the g
// flag.
func find(re *regexp2.Regexp, s string) *regexp2.Match {
	m, err := re.FindStringMatch(s)
	if err != nil {
		// The patterns are fixed and set no timeout, so matching cannot
		// fail.
		return nil
	}
	return m
}

// RefusalLine is the refusal line in an error, if the error carries one:
// from "You've hit your" to the end of its line.
func RefusalLine(err string) (string, bool) {
	m := find(refusal, err)
	if m == nil {
		return "", false
	}
	return group(err, m, 0)
}

// errNotEnded is returned by Classify for a turn that is still running or
// unknown.
var errNotEnded = errors.New("the turn has not ended")

// Classify reads a turn that ended without stage_complete. sr is the stage
// run as it stood when the turn's end was read: a progress note counts as
// fresh when it was written during the turn that just ended (its dispatch
// sequence), so a note left by an earlier turn does not earn another turn.
// A turn that has not ended is an error.
func Classify(o adapter.RunOutcome, sr store.StageRun) (string, error) {
	if o.State != adapter.StateEnded {
		return "", fmt.Errorf("%w (%s)", errNotEnded, o.State)
	}
	if o.Ending == adapter.EndingOK {
		// ProgressSeq is 0 when no note was ever written.
		if sr.ProgressSeq != 0 && sr.ProgressSeq == sr.DispatchSeq {
			return Continue, nil
		}
		return NoResult, nil
	}
	if _, refused := RefusalLine(o.Error); refused {
		return UsageLimited, nil
	}
	return TurnError, nil
}

// PausedReason is the wait reason of a stage run held by a limit of scope
// and key.
func PausedReason(scope, key string) string {
	return "paused:" + scope + ":" + key
}

// IsPause reports whether a wait reason is that of a stage run a pause
// holds.
func IsPause(reason string) bool {
	return strings.HasPrefix(reason, "paused:")
}

// RefusedProvider is the provider a refused turn ran on, as the turn says,
// else as the harness says, else DefaultProvider. rt is nil when the turn
// named no runtime.
func RefusedProvider(rt *adapter.Runtime, caps adapter.Capabilities) string {
	switch {
	case rt != nil:
		return rt.Provider
	case caps.SubscriptionProvider != "":
		return caps.SubscriptionProvider
	default:
		return DefaultProvider
	}
}

// AllowedSet is the providers a pipeline accepts, sorted as JavaScript
// sorts strings (by UTF-16 code units) and without duplicates. ok is false
// under fleet, which accepts every provider; a policy the loader did not set
// counts as fleet. Under subscription with no subscription provider reported
// the set is empty: nothing can be judged outside it.
func AllowedSet(p format.Providers, caps adapter.Capabilities) (allowed []string, ok bool) {
	var list []string
	switch p.Policy {
	case format.PolicySubscription:
		if caps.SubscriptionProvider != "" {
			list = []string{caps.SubscriptionProvider}
		}
	case format.PolicyAllow:
		list = p.Allow
	default:
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, s := range list {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, compareUnits)
	return out, true
}

// compareUnits orders two strings by their UTF-16 code units, as
// JavaScript's default sort does. Go's byte order differs for characters
// outside the Basic Multilingual Plane against those from U+E000 up.
func compareUnits(a, b string) int {
	return slices.Compare(jstext.Units(a), jstext.Units(b))
}

// RuntimeUnreported is why a pipeline under p cannot run on a harness with
// caps, with ok false when it can: a policy other than fleet is judged on
// the provider each turn ran on, and without a runtime the harness can be
// trusted to report, a turn outside the policy would pass unseen.
func RuntimeUnreported(p format.Providers, caps adapter.Capabilities) (reason string, ok bool) {
	if caps.ReportsRuntime || (p.Policy != format.PolicySubscription && p.Policy != format.PolicyAllow) {
		return "", false
	}
	return "providers: " + string(p.Policy) + " needs the provider each turn ran on, " +
		"and the harness cannot report which provider ran", true
}

// PolicyKey is the policy limit key of a pipeline's allowed set.
func PolicyKey(allowed []string) string {
	return strings.Join(allowed, ",")
}

// DegradedPolicy is the policy key to pause when a turn ran on the provider
// rt names, with ok false when the turn was within the pipeline's policy or
// named no runtime.
func DegradedPolicy(p format.Providers, rt *adapter.Runtime, caps adapter.Capabilities) (key string, ok bool) {
	allowed, judged := AllowedSet(p, caps)
	if rt == nil || !judged {
		return "", false
	}
	if len(allowed) == 0 || slices.Contains(allowed, rt.Provider) {
		return "", false
	}
	return PolicyKey(allowed), true
}

// pausedProvider prefixes the wait reason of a row a provider limit holds.
var pausedProvider = PausedReason(ProviderScope, "")

// PauseReason is why sr must not be dispatched yet because of a pause, with
// ok false when no live limit holds it. A limit is live while its
// PausedUntil is after now; limits are read in the order given.
//
//   - The provider its own refused turn named (its wait reason) holds it
//     first, whatever else is live, so no other limit hides it. That is
//     a row a pause already holds (HeldSince is set); the wait reason of
//     any other row, a scheduler's say, never names a pause.
//   - A fleet row is held by any provider limit (a refusal means the whole
//     fallback chain failed) and never by a policy limit.
//   - A subscription or allow row is held by a provider limit on any
//     provider in its allowed set and by the limit of its own policy key.
func PauseReason(sr store.StageRun, p format.Providers, limits []store.Limit, caps adapter.Capabilities, now time.Time) (string, bool) {
	live := make([]store.Limit, 0, len(limits))
	for _, l := range limits {
		if l.PausedUntil.After(now) {
			live = append(live, l)
		}
	}
	if own, ok := strings.CutPrefix(sr.WaitReason, pausedProvider); ok && !sr.HeldSince.IsZero() {
		for _, l := range live {
			if l.Scope == ProviderScope && l.Key == own {
				return PausedReason(ProviderScope, own), true
			}
		}
	}
	allowed, judged := AllowedSet(p, caps)
	for _, l := range live {
		if l.Scope != ProviderScope {
			continue
		}
		if !judged || slices.Contains(allowed, l.Key) {
			return PausedReason(ProviderScope, l.Key), true
		}
	}
	if !judged {
		return "", false
	}
	key := PolicyKey(allowed)
	for _, l := range live {
		if l.Scope == PolicyScope && l.Key == key {
			return PausedReason(PolicyScope, key), true
		}
	}
	return "", false
}
