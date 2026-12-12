package storedsn

import (
	"errors"
	"testing"
)

func TestParseSQLite(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantPath string
		wantSQL  bool
		wantErr  error
	}{
		{"relative", "sqlite:state.db", "state.db", true, nil},
		{"dot relative", "sqlite:./data/state.db", "./data/state.db", true, nil},
		{"absolute", "sqlite:/var/lib/sekaisen/state.db", "/var/lib/sekaisen/state.db", true, nil},
		{"triple slash", "sqlite:///var/lib/sekaisen/state.db", "/var/lib/sekaisen/state.db", true, nil},
		{"spaces and special", "sqlite:./my dir/state #1?.db", "./my dir/state #1?.db", true, nil},
		{"empty colon", "sqlite:", "", true, ErrEmptyPath},
		{"empty url", "sqlite://", "", true, ErrEmptyPath},
		{"memory colon", "sqlite::memory:", "", true, ErrMemory},
		{"memory url", "sqlite://:memory:", "", true, ErrMemory},
		{"postgres url", "postgres://user@localhost/db", "", false, nil},
		{"postgresql url", "postgresql://localhost/db", "", false, nil},
		{"libpq kv", "host=localhost dbname=sekaisen", "", false, nil},
		{"empty string", "", "", false, nil},
		{"bare path", "/tmp/state.db", "", false, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path, isSQLite, err := ParseSQLite(tc.raw)
			if isSQLite != tc.wantSQL {
				t.Fatalf("isSQLite = %v, want %v", isSQLite, tc.wantSQL)
			}
			if path != tc.wantPath {
				t.Fatalf("path = %q, want %q", path, tc.wantPath)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
