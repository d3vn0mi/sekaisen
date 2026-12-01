package storetest

import (
	"context"
	"testing"

	"github.com/d3vn0mi/sekaisen/store"
)

// testCallerTextBytes checks that text a harness, an agent, a host or a
// caller supplies comes back byte for byte, even when it holds a NUL byte or
// the WTF-8 form of a lone surrogate, which a JavaScript-compatible decoder
// keeps in a Go string. An empty prompt stays apart from an absent one.
func testCallerTextBytes(t *testing.T, s store.Store) {
	text := func(field string) string { return field + "\x00\xed\xa0\x80" + field }
	prompt := text("prompt")
	empty := ""
	sr := newStageRun("s1", func(sr *store.StageRun) {
		sr.State = store.StateWorking
		sr.AdapterRunID = text("adapter")
		sr.SessionKey = text("session")
		sr.StartError = text("start")
		sr.ProgressNote = text("progress")
		sr.WaitReason = text("wait")
		sr.AbortRunID = text("abort")
		sr.Runtime = &store.Runtime{Provider: text("provider"), Model: text("model")}
	})
	tr := transition("r1", "s1", "stage_started", 1)
	tr.Actor = text("actor")
	g := store.Gate{
		StageRunID: "s1",
		Kind:       "poll",
		WaitingOn:  text("waiting"),
		ResolvedBy: text("resolved"),
		Prompt:     &prompt,
		PollError:  text("poll"),
	}
	g2 := store.Gate{StageRunID: "s2", Kind: "operator", WaitingOn: "operator", Prompt: &empty}
	l := store.Limit{Scope: "provider", Key: text("key"), PausedUntil: ms(100), Reason: text("reason"), SetAt: ms(1)}
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		seed(ctx, t, tx)
		sr = insert(ctx, t, tx, sr)
		insert(ctx, t, tx, newStageRun("s2", func(x *store.StageRun) { x.Stage = "other" }))
		tr.ID = val(tx.AppendTransition(ctx, tr)).must(t)
		noErr(t, tx.PutGate(ctx, g))
		noErr(t, tx.PutGate(ctx, g2))
		noErr(t, tx.PutLimit(ctx, l))
	})
	inTx(t, s, func(ctx context.Context, tx store.Tx) {
		equal(t, "stage run", look(tx.StageRun(ctx, "s1")).found(t), sr)
		equal(t, "transitions", val(tx.Transitions(ctx, "r1", 0)).must(t), []store.Transition{tr})
		equal(t, "gate", look(tx.Gate(ctx, "s1")).found(t), g)
		equal(t, "gate with an empty prompt", look(tx.Gate(ctx, "s2")).found(t), g2)
		equal(t, "limits", val(tx.Limits(ctx, ms(0))).must(t), []store.Limit{l})
		equal(t, "turns in flight", val(tx.InFlightTurnIDs(ctx)).must(t), []string{})

		// The text works as a key, too.
		sr.DispatchedAt = ms(5)
		equal(t, "dispatch", val(tx.UpdateStageRun(ctx, &sr)).must(t), true)
		equal(t, "turns in flight", val(tx.InFlightTurnIDs(ctx)).must(t), []string{"s1"})
		noErr(t, tx.ClearLimit(ctx, l.Scope, l.Key))
		equal(t, "limits after clearing", val(tx.Limits(ctx, ms(0))).must(t), []store.Limit{})
	})
}
