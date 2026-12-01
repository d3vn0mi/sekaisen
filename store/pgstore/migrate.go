package pgstore

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// migration is one embedded SQL file, applied in the order of its version.
type migration struct {
	version int
	name    string
	sql     string
}

// loadMigrations reads the embedded files, named NNNN_name.sql, in version
// order. The versions run 1, 2, 3 without a gap, so a missing file is a
// build error found by the first test, not a half-migrated schema.
func loadMigrations() ([]migration, error) {
	return parseMigrations(migrationFiles)
}

// parseMigrations reads the files of fsys's migrations folder.
func parseMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, "migrations")
	if err != nil {
		return nil, fmt.Errorf("pgstore: read migrations: %w", err)
	}
	var out []migration
	for _, e := range entries {
		name := e.Name()
		num, _, ok := strings.Cut(name, "_")
		v, convErr := strconv.Atoi(num)
		if !ok || convErr != nil || v < 1 || !strings.HasSuffix(name, ".sql") {
			return nil, fmt.Errorf("pgstore: migration file %q is not named NNNN_name.sql", name)
		}
		body, err := fs.ReadFile(fsys, "migrations/"+name)
		if err != nil {
			return nil, fmt.Errorf("pgstore: read migration %s: %w", name, err)
		}
		out = append(out, migration{version: v, name: name, sql: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i, m := range out {
		if m.version != i+1 {
			return nil, fmt.Errorf("pgstore: migration versions are not consecutive at %s", m.name)
		}
	}
	return out, nil
}

// render puts the quoted schema identifier where the file says {{schema}}.
func (m migration) render(schema string) string {
	return strings.ReplaceAll(m.sql, "{{schema}}", pgx.Identifier{schema}.Sanitize())
}
