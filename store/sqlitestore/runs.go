package sqlitestore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/d3vn0mi/sekaisen/store"
)

// PutDefinition records a definition version with its briefs; a (pipeline,
// hash) already stored is left as it is.
func (tx *sqliteTx) PutDefinition(ctx context.Context, d store.Definition) error {
	res, err := tx.exec(ctx, "put definition", `
		INSERT INTO definitions (pipeline_id, hash, version, source, loaded_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (pipeline_id, hash) DO NOTHING`,
		d.PipelineID, d.Hash, d.Version, append([]byte{}, d.Source...), timeArg(d.LoadedAt))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	for name, b := range d.Briefs {
		if _, err := tx.exec(ctx, "put brief", `
			INSERT INTO briefs (pipeline_id, hash, name, bytes) VALUES (?, ?, ?, ?)`,
			d.PipelineID, d.Hash, bytesReq(name), append([]byte{}, b...)); err != nil {
			return err
		}
	}
	return nil
}

// Definition reads a definition version with its briefs.
func (tx *sqliteTx) Definition(ctx context.Context, pipelineID, hash string) (store.Definition, bool, error) {
	d, ok, err := queryOne(ctx, tx, "read definition", `
		SELECT pipeline_id, hash, version, source, loaded_at FROM definitions
		 WHERE pipeline_id = ? AND hash = ?`,
		func(r row) (store.Definition, error) {
			var d store.Definition
			err := r.Scan(&d.PipelineID, &d.Hash, &d.Version, rawBytes{&d.Source}, utc{&d.LoadedAt})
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
		SELECT name, bytes FROM briefs WHERE pipeline_id = ? AND hash = ?`,
		func(r row) (brief, error) {
			var b brief
			err := r.Scan(bytesText{&b.name}, rawBytes{&b.bytes})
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
	err := r.Scan(&x.ID, &x.PipelineID, &x.DefHash, rawBytes{(*[]byte)(&x.Inputs)}, (*string)(&x.Status),
		optText{&x.CurrentStage}, &x.Priority, utc{&x.CreatedAt}, utc{&x.UpdatedAt}, utc{&x.EndedAt}, &x.Version)
	return x, err
}

// InsertRun stores a new run with Version 1. A run id longer than
// store.MaxIDBytes is refused before the statement runs.
func (tx *sqliteTx) InsertRun(ctx context.Context, r store.Run) (store.Run, error) {
	if err := tx.live(); err != nil {
		return store.Run{}, err
	}
	if err := checkLength("run id", r.ID); err != nil {
		return store.Run{}, err
	}
	_, err := tx.exec(ctx, "insert run", `
		INSERT INTO runs (`+runColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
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
func (tx *sqliteTx) Run(ctx context.Context, id string) (store.Run, bool, error) {
	return queryOne(ctx, tx, "read run", `SELECT `+runColumns+` FROM runs WHERE id = ?`, scanRun, id)
}

// ListRuns lists runs in queue order, or in recent order with f.Recent.
func (tx *sqliteTx) ListRuns(ctx context.Context, f store.RunFilter) ([]store.Run, error) {
	if err := tx.live(); err != nil {
		return nil, err
	}
	if f.Limit < 1 {
		return nil, errLimit
	}
	var conds []string
	var args []any
	if len(f.Status) > 0 {
		ph := make([]string, len(f.Status))
		for i, s := range f.Status {
			ph[i] = "?"
			args = append(args, string(s))
		}
		conds = append(conds, "status IN ("+strings.Join(ph, ", ")+")")
	}
	if f.PipelineID != "" {
		conds = append(conds, "pipeline_id = ?")
		args = append(args, f.PipelineID)
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	order := `priority DESC, created_at, id`
	if f.Recent {
		order = `updated_at DESC, created_at DESC, id DESC`
	}
	args = append(args, f.Limit)
	return queryAll(ctx, tx, "list runs",
		`SELECT `+runColumns+` FROM runs`+where+` ORDER BY `+order+` LIMIT ?`,
		scanRun, args...)
}

// UpdateRun writes the whole run when its stored version is r.Version. The
// identity columns are read first, so a change of one is store.ErrImmutable
// whatever the version.
func (tx *sqliteTx) UpdateRun(ctx context.Context, r *store.Run) (bool, error) {
	type identity struct {
		pipelineID, defHash string
		createdAt           time.Time
	}
	old, ok, err := queryOne(ctx, tx, "read run identity", `
		SELECT pipeline_id, def_hash, created_at FROM runs WHERE id = ?`,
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
	res, err := tx.exec(ctx, "update run", `
		UPDATE runs
		   SET inputs = ?, status = ?, current_stage = ?, priority = ?, updated_at = ?, ended_at = ?,
		       version = version + 1
		 WHERE id = ? AND version = ?`,
		jsonArg(r.Inputs), string(r.Status), textArg(r.CurrentStage), r.Priority,
		timeArg(r.UpdatedAt), timeArg(r.EndedAt), r.ID, r.Version)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	r.Version++
	return true, nil
}
