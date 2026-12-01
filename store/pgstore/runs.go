package pgstore

import (
	"context"
	"fmt"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

// PutDefinition records a definition version with its briefs; a (pipeline,
// hash) already stored is left as it is. A brief's name is kept as bytes, as
// its content is: a file name need not be UTF-8.
func (tx *pgTx) PutDefinition(ctx context.Context, d store.Definition) error {
	tag, err := tx.exec(ctx, "put definition", `
		INSERT INTO {{schema}}.definitions (pipeline_id, hash, version, source, loaded_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (pipeline_id, hash) DO NOTHING`,
		d.PipelineID, d.Hash, d.Version, append([]byte{}, d.Source...), timeArg(d.LoadedAt))
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	for name, b := range d.Briefs {
		if _, err := tx.exec(ctx, "put brief", `
			INSERT INTO {{schema}}.briefs (pipeline_id, hash, name, bytes) VALUES ($1, $2, $3, $4)`,
			d.PipelineID, d.Hash, bytesReq(name), append([]byte{}, b...)); err != nil {
			return err
		}
	}
	return nil
}

// Definition reads a definition version with its briefs.
func (tx *pgTx) Definition(ctx context.Context, pipelineID, hash string) (store.Definition, bool, error) {
	d, ok, err := queryOne(ctx, tx, "read definition", `
		SELECT pipeline_id, hash, version, source, loaded_at FROM {{schema}}.definitions
		 WHERE pipeline_id = $1 AND hash = $2`,
		func(r row) (store.Definition, error) {
			var d store.Definition
			err := r.Scan(&d.PipelineID, &d.Hash, &d.Version, &d.Source, utc{&d.LoadedAt})
			return d, err
		}, pipelineID, hash)
	if err != nil || !ok {
		return d, ok, err
	}
	type brief struct {
		name  string
		bytes []byte
	}
	briefs, err := queryAll(ctx, tx, "read briefs", `
		SELECT name, bytes FROM {{schema}}.briefs WHERE pipeline_id = $1 AND hash = $2`,
		func(r row) (brief, error) {
			var b brief
			err := r.Scan(bytesText{&b.name}, &b.bytes)
			return b, err
		}, pipelineID, hash)
	if err != nil {
		return store.Definition{}, false, err
	}
	if len(briefs) > 0 {
		d.Briefs = make(map[string][]byte, len(briefs))
		for _, b := range briefs {
			d.Briefs[b.name] = b.bytes
		}
	}
	return d, true, nil
}

const runColumns = `id, pipeline_id, def_hash, inputs, status, current_stage, priority, created_at, updated_at, ended_at, version`

func scanRun(r row) (store.Run, error) {
	var x store.Run
	err := r.Scan(&x.ID, &x.PipelineID, &x.DefHash, (*[]byte)(&x.Inputs), (*string)(&x.Status),
		optText{&x.CurrentStage}, &x.Priority, utc{&x.CreatedAt}, utc{&x.UpdatedAt}, utc{&x.EndedAt}, &x.Version)
	return x, err
}

// InsertRun stores a new run with Version 1. A run id longer than
// store.MaxIDBytes is refused before the statement runs.
func (tx *pgTx) InsertRun(ctx context.Context, r store.Run) (store.Run, error) {
	if err := tx.live(); err != nil {
		return store.Run{}, err
	}
	if err := checkLength("run id", r.ID); err != nil {
		return store.Run{}, err
	}
	_, err := tx.exec(ctx, "insert run", `
		INSERT INTO {{schema}}.runs (`+runColumns+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 1)`,
		r.ID, r.PipelineID, r.DefHash, jsonArg(r.Inputs), string(r.Status), textArg(r.CurrentStage),
		r.Priority, timeArg(r.CreatedAt), timeArg(r.UpdatedAt), timeArg(r.EndedAt))
	if err != nil {
		return store.Run{}, err
	}
	r.Inputs = append([]byte(nil), r.Inputs...)
	r.Version = 1
	return r, nil
}

// Run reads a run.
func (tx *pgTx) Run(ctx context.Context, id string) (store.Run, bool, error) {
	return queryOne(ctx, tx, "read run", `SELECT `+runColumns+` FROM {{schema}}.runs WHERE id = $1`, scanRun, id)
}

// ListRuns lists runs in queue order, or in recent order with f.Recent.
func (tx *pgTx) ListRuns(ctx context.Context, f store.RunFilter) ([]store.Run, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	if f.Limit < 1 {
		return nil, errLimit
	}
	order := `priority DESC, created_at, id`
	if f.Recent {
		order = `updated_at DESC, created_at DESC, id DESC`
	}
	return queryAll(ctx, tx, "list runs", `
		SELECT `+runColumns+` FROM {{schema}}.runs
		 WHERE (cardinality($1::text[]) = 0 OR status = ANY($1))
		   AND ($2 = '' OR pipeline_id = $2)
		 ORDER BY `+order+` LIMIT $3`,
		scanRun, statuses(f.Status), f.PipelineID, f.Limit)
}

func statuses(s []store.RunStatus) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = string(v)
	}
	return out
}

// UpdateRun writes the whole run when its stored version is r.Version. The
// identity columns are read first, so a change of one is store.ErrImmutable
// whatever the version.
func (tx *pgTx) UpdateRun(ctx context.Context, r *store.Run) (bool, error) {
	type identity struct {
		pipelineID, defHash string
		createdAt           time.Time
	}
	old, ok, err := queryOne(ctx, tx, "read run identity", `
		SELECT pipeline_id, def_hash, created_at FROM {{schema}}.runs WHERE id = $1`,
		func(rw row) (identity, error) {
			var id identity
			err := rw.Scan(&id.pipelineID, &id.defHash, utc{&id.createdAt})
			return id, err
		}, r.ID)
	if err != nil || !ok {
		return false, err
	}
	if r.PipelineID != old.pipelineID || r.DefHash != old.defHash || !r.CreatedAt.Equal(old.createdAt) {
		return false, fmt.Errorf("%w: run %q", store.ErrImmutable, r.ID)
	}
	tag, err := tx.exec(ctx, "update run", `
		UPDATE {{schema}}.runs
		   SET inputs = $3, status = $4, current_stage = $5, priority = $6, updated_at = $7, ended_at = $8,
		       version = version + 1
		 WHERE id = $1 AND version = $2`,
		r.ID, r.Version, jsonArg(r.Inputs), string(r.Status), textArg(r.CurrentStage), r.Priority,
		timeArg(r.UpdatedAt), timeArg(r.EndedAt))
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	r.Version++
	return true, nil
}
