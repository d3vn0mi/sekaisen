package pgstore

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

// The stage_runs columns a write sets, after the identity columns (id,
// run_id, stage, attempt, visit, retry_index, idempotency_key, created_at),
// in the order of stageRunValues.
var stageRunMutable = []string{
	"state", "outcome", "ending", "fields", "token_hash", "adapter_run_id", "session_key", "turns_used",
	"dispatch_seq", "dispatched_at", "observed_at", "start_error", "runtime_provider", "runtime_model",
	"started_at", "ended_at", "deadline_at", "held_since", "wake_at", "progress_note", "progress_at",
	"progress_seq", "wait_reason", "abort_run_id", "abort_attempts", "abort_next_at", "reserved_until",
}

// stageRunValues is the values of stageRunMutable for sr.
func stageRunValues(sr *store.StageRun) []any {
	var provider, model any
	if sr.Runtime != nil {
		provider, model = bytesReq(sr.Runtime.Provider), bytesReq(sr.Runtime.Model)
	}
	return []any{
		string(sr.State), textArg(sr.Outcome), textArg(string(sr.Ending)), jsonArg(sr.Fields), textArg(sr.TokenHash),
		bytesArg(sr.AdapterRunID), bytesArg(sr.SessionKey), sr.TurnsUsed,
		sr.DispatchSeq, timeArg(sr.DispatchedAt), timeArg(sr.ObservedAt), bytesArg(sr.StartError), provider, model,
		timeArg(sr.StartedAt), timeArg(sr.EndedAt), timeArg(sr.DeadlineAt), timeArg(sr.HeldSince), timeArg(sr.WakeAt),
		bytesArg(sr.ProgressNote), timeArg(sr.ProgressAt),
		intArg(sr.ProgressSeq), bytesArg(sr.WaitReason), bytesArg(sr.AbortRunID), sr.AbortAttempts, timeArg(sr.AbortNextAt),
		timeArg(sr.ReservedUntil),
	}
}

var (
	// insertStageRunSQL inserts the identity columns ($1 to $8), the
	// mutable ones from $9, and version 1.
	insertStageRunSQL = func() string {
		cols := append([]string{"id", "run_id", "stage", "attempt", "visit", "retry_index", "idempotency_key", "created_at"}, stageRunMutable...)
		params := make([]string, len(cols))
		for i := range cols {
			params[i] = "$" + strconv.Itoa(i+1)
		}
		return `INSERT INTO {{schema}}.stage_runs (` + strings.Join(cols, ", ") + `, version)
			VALUES (` + strings.Join(params, ", ") + `, 1) RETURNING insert_seq`
	}()
	// updateStageRunSQL writes the mutable columns from $3 to the row with
	// id $1 and version $2.
	updateStageRunSQL = func() string {
		sets := make([]string, len(stageRunMutable))
		for i, c := range stageRunMutable {
			sets[i] = c + " = $" + strconv.Itoa(i+3)
		}
		return `UPDATE {{schema}}.stage_runs SET ` + strings.Join(sets, ", ") + `, version = version + 1
			WHERE id = $1 AND version = $2`
	}()
)

// stageRunColumns lists every stage_runs column in the order scanStageRun
// reads them, each prefixed with the table alias sr.
const stageRunColumns = `sr.id, sr.run_id, sr.stage, sr.attempt, sr.visit, sr.retry_index, sr.idempotency_key, sr.insert_seq,
	sr.state, sr.outcome, sr.ending, sr.fields, sr.token_hash, sr.adapter_run_id, sr.session_key, sr.turns_used,
	sr.dispatch_seq, sr.dispatched_at, sr.observed_at, sr.start_error, sr.runtime_provider, sr.runtime_model,
	sr.created_at, sr.started_at, sr.ended_at, sr.deadline_at, sr.held_since, sr.wake_at,
	sr.progress_note, sr.progress_at, sr.progress_seq, sr.wait_reason, sr.abort_run_id, sr.abort_attempts,
	sr.abort_next_at, sr.reserved_until, sr.version`

func scanStageRun(r row) (store.StageRun, error) {
	var x store.StageRun
	var provider, model []byte
	err := r.Scan(&x.ID, &x.RunID, &x.Stage, &x.Attempt, &x.Visit, &x.RetryIndex, &x.IdempotencyKey, &x.InsertSeq,
		(*string)(&x.State), optText{&x.Outcome}, optText{(*string)(&x.Ending)}, (*[]byte)(&x.Fields), optText{&x.TokenHash},
		bytesText{&x.AdapterRunID}, bytesText{&x.SessionKey}, &x.TurnsUsed,
		&x.DispatchSeq, utc{&x.DispatchedAt}, utc{&x.ObservedAt}, bytesText{&x.StartError}, &provider, &model,
		utc{&x.CreatedAt}, utc{&x.StartedAt}, utc{&x.EndedAt}, utc{&x.DeadlineAt}, utc{&x.HeldSince}, utc{&x.WakeAt},
		bytesText{&x.ProgressNote}, utc{&x.ProgressAt}, optInt{&x.ProgressSeq}, bytesText{&x.WaitReason}, bytesText{&x.AbortRunID},
		&x.AbortAttempts, utc{&x.AbortNextAt}, utc{&x.ReservedUntil}, &x.Version)
	// A stage run without a runtime has both columns NULL; one with a
	// runtime has both set, even to empty text.
	if provider != nil || model != nil {
		x.Runtime = &store.Runtime{Provider: string(provider), Model: string(model)}
	}
	return x, err
}

// stageRunOne reads at most one stage run with the statement, which selects
// stageRunColumns from stage_runs as sr.
func (tx *pgTx) stageRunOne(ctx context.Context, op, q string, args ...any) (store.StageRun, bool, error) {
	return queryOne(ctx, tx, op, q, scanStageRun, args...)
}

// InsertStageRun stores a new stage run, keyed by attempt or as the run's
// cancel action, with Version 1 and the next InsertSeq. An id or a key
// already used is store.ErrDuplicate. An id or a run id longer than
// store.MaxIDBytes is refused before the statement runs.
func (tx *pgTx) InsertStageRun(ctx context.Context, sr store.StageRun, o store.InsertOptions) (store.StageRun, error) {
	if err := tx.live(); err != nil {
		return store.StageRun{}, err
	}
	if err := checkLength("stage-run id", sr.ID); err != nil {
		return store.StageRun{}, err
	}
	if err := checkLength("run id", sr.RunID); err != nil {
		return store.StageRun{}, err
	}
	key := sr.RunID + ":cancel"
	if !o.CancelAction {
		key = sr.RunID + ":" + sr.Stage + ":" + strconv.Itoa(sr.Attempt)
	}
	args := append([]any{sr.ID, sr.RunID, sr.Stage, sr.Attempt, sr.Visit, sr.RetryIndex, key, timeArg(sr.CreatedAt)},
		stageRunValues(&sr)...)
	var seq int64
	if err := tx.tx.QueryRow(ctx, tx.sql(insertStageRunSQL), args...).Scan(&seq); err != nil {
		return store.StageRun{}, tx.fail(ctx, "insert stage run", err)
	}
	sr.Fields = append([]byte(nil), sr.Fields...)
	if sr.Runtime != nil {
		rt := *sr.Runtime
		sr.Runtime = &rt
	}
	sr.IdempotencyKey = key
	sr.InsertSeq = seq
	sr.Version = 1
	return sr, nil
}

// StageRun reads a stage run.
func (tx *pgTx) StageRun(ctx context.Context, id string) (store.StageRun, bool, error) {
	return tx.stageRunOne(ctx, "read stage run", `SELECT `+stageRunColumns+` FROM {{schema}}.stage_runs sr WHERE sr.id = $1`, id)
}

// ClaimStageRun reads a stage run and locks it to the end of the
// transaction. A row another transaction holds is skipped, not waited for,
// so it reads as not found.
func (tx *pgTx) ClaimStageRun(ctx context.Context, id string) (store.StageRun, bool, error) {
	return tx.stageRunOne(ctx, "claim stage run", `
		SELECT `+stageRunColumns+` FROM {{schema}}.stage_runs sr WHERE sr.id = $1 FOR UPDATE SKIP LOCKED`, id)
}

// LiveStageRun is the run's newest stage run that is submitted, working or
// input_required.
func (tx *pgTx) LiveStageRun(ctx context.Context, runID string) (store.StageRun, bool, error) {
	return tx.stageRunOne(ctx, "read live stage run", `
		SELECT `+stageRunColumns+` FROM {{schema}}.stage_runs sr
		 WHERE sr.run_id = $1 AND sr.state IN ('submitted', 'working', 'input_required')
		 ORDER BY sr.created_at DESC, sr.insert_seq DESC LIMIT 1`, runID)
}

// FindStageRun is the newest stage run of one visit's retry index.
func (tx *pgTx) FindStageRun(ctx context.Context, k store.AttemptKey) (store.StageRun, bool, error) {
	return tx.stageRunOne(ctx, "find stage run", `
		SELECT `+stageRunColumns+` FROM {{schema}}.stage_runs sr
		 WHERE sr.run_id = $1 AND sr.stage = $2 AND sr.visit = $3 AND sr.retry_index = $4
		 ORDER BY sr.created_at DESC, sr.insert_seq DESC LIMIT 1`, k.RunID, k.Stage, k.Visit, k.RetryIndex)
}

// StageRunByTokenHash is the first inserted stage run with the hash.
func (tx *pgTx) StageRunByTokenHash(ctx context.Context, hash string) (store.StageRun, bool, error) {
	if err := tx.live(); err != nil {
		return store.StageRun{}, false, err
	}
	if hash == "" {
		return store.StageRun{}, false, nil
	}
	return tx.stageRunOne(ctx, "read stage run by token", `
		SELECT `+stageRunColumns+` FROM {{schema}}.stage_runs sr
		 WHERE sr.token_hash = $1 ORDER BY sr.insert_seq LIMIT 1`, hash)
}

// UpdateStageRun writes the whole stage run when its stored version is
// sr.Version. The identity columns are read first, so a change of one is
// store.ErrImmutable whatever the version.
func (tx *pgTx) UpdateStageRun(ctx context.Context, sr *store.StageRun) (bool, error) {
	type identity struct {
		runID, stage, key          string
		attempt, visit, retryIndex int
		createdAt                  time.Time
		insertSeq                  int64
	}
	old, ok, err := queryOne(ctx, tx, "read stage run identity", `
		SELECT run_id, stage, attempt, visit, retry_index, idempotency_key, created_at, insert_seq
		  FROM {{schema}}.stage_runs WHERE id = $1`,
		func(r row) (identity, error) {
			var id identity
			err := r.Scan(&id.runID, &id.stage, &id.attempt, &id.visit, &id.retryIndex, &id.key, utc{&id.createdAt}, &id.insertSeq)
			return id, err
		}, sr.ID)
	if err != nil || !ok {
		return false, err
	}
	if sr.RunID != old.runID || sr.Stage != old.stage || sr.Attempt != old.attempt || sr.Visit != old.visit ||
		sr.RetryIndex != old.retryIndex || sr.IdempotencyKey != old.key ||
		!sr.CreatedAt.Equal(old.createdAt) || sr.InsertSeq != old.insertSeq {
		return false, fmt.Errorf("%w: stage run %q", store.ErrImmutable, sr.ID)
	}
	tag, err := tx.exec(ctx, "update stage run", updateStageRunSQL, append([]any{sr.ID, sr.Version}, stageRunValues(sr)...)...)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	sr.Version++
	return true, nil
}

// LatestCompleted is the completed stage run of the stage with the highest
// attempt, then the last inserted.
func (tx *pgTx) LatestCompleted(ctx context.Context, runID, stage string) (store.StageRun, bool, error) {
	return tx.stageRunOne(ctx, "read latest completed", `
		SELECT `+stageRunColumns+` FROM {{schema}}.stage_runs sr
		 WHERE sr.run_id = $1 AND sr.stage = $2 AND sr.state = 'completed'
		 ORDER BY sr.attempt DESC, sr.insert_seq DESC LIMIT 1`, runID, stage)
}

// MaxAttempt is the highest attempt of the stage in the run; 0 when none.
func (tx *pgTx) MaxAttempt(ctx context.Context, runID, stage string) (int, error) {
	return count(ctx, tx, "max attempt", `
		SELECT coalesce(max(attempt), 0) FROM {{schema}}.stage_runs WHERE run_id = $1 AND stage = $2`, runID, stage)
}

// MaxVisit is the highest visit of the stage in the run; 0 when none.
func (tx *pgTx) MaxVisit(ctx context.Context, runID, stage string) (int, error) {
	return count(ctx, tx, "max visit", `
		SELECT coalesce(max(visit), 0) FROM {{schema}}.stage_runs WHERE run_id = $1 AND stage = $2`, runID, stage)
}

// CountOutcome counts the completed stage runs of the stage that ended with
// the outcome.
func (tx *pgTx) CountOutcome(ctx context.Context, runID, stage, outcome string) (int, error) {
	return count(ctx, tx, "count outcome", `
		SELECT count(*) FROM {{schema}}.stage_runs
		 WHERE run_id = $1 AND stage = $2 AND state = 'completed' AND outcome = $3`, runID, stage, outcome)
}

// CountAttempts counts every stage run of the stage in the run.
func (tx *pgTx) CountAttempts(ctx context.Context, runID, stage string) (int, error) {
	return count(ctx, tx, "count attempts", `
		SELECT count(*) FROM {{schema}}.stage_runs WHERE run_id = $1 AND stage = $2`, runID, stage)
}
