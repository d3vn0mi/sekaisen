package pgdsn

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestHasPasswordReadsConnectionStrings(t *testing.T) {
	for _, dsn := range []string{
		"postgres://agent:s3cr3t@db.example.test/app",
		"postgres://agent@db.example.test/app?sslmode=disable&password=s3cr3t",
		"postgres://agent@db.example.test/app?pass%77ord=s3cr3t",
		"host=db.example.test password=s3cr3t",
		"host=db.example.test password = 's3cr3t x'",
		"host='a b' dbname=app\tpassword=s3cr3t",
		"user=agent password=",
		"host=db.example.test sslkey=/k sslcert=/c sslpassword=s3cr3t",
		"host=db.example.test sslpassword = 's3cr3t x'",
		"user=agent sslpassword=",
		"postgres://agent@db.example.test/app?sslkey=/k&sslcert=/c&sslpassword=s3cr3t",
		"postgres://agent@db.example.test/app?ssl%70assword=s3cr3t",
	} {
		if has, err := HasPassword(dsn); !has || err != nil {
			t.Errorf("%q: HasPassword = %v, %v, want true", dsn, has, err)
		}
	}
	for _, dsn := range []string{"host=a port=x", "postgres://u@h:notaport/d", "unterminated='quote"} {
		if has, err := HasPassword(dsn); has || !errors.Is(err, ErrUnreadable) {
			t.Errorf("%q: HasPassword = %v, %v, want ErrUnreadable", dsn, has, err)
		}
	}
	// The error never carries the string.
	if _, err := HasPassword("postgres://u:s3cr3t@[::1"); !errors.Is(err, ErrUnreadable) {
		t.Errorf("unreadable string with a password: %v", err)
	}
}

func TestHasPasswordAllowsOtherStrings(t *testing.T) {
	for _, dsn := range []string{
		"postgres://agent@db.example.test/app?passfile=/run/agent/pgpass",
		"host=/run/postgresql user=agent dbname='password is not a key' passfile=/x",
		`host=a dbname='it\'s password=no'`,
		"application_name=a\\ password=b",
		"host=x options='-c password=y'",
		"dbname='postgres://u:p@h/d'",
		// An empty password in a URL is no password to pgx (or libpq).
		"postgresql://agent:@db.example.test/app",
		"host=x port=5432 sslmode=disable application_name=a search_path=b",
		"postgres://agent@h1:1,h2:2/app?sslmode=disable&ssl=true&application_name=x",
	} {
		if has, err := HasPassword(dsn); has || err != nil {
			t.Errorf("%q read as carrying a password (%v) or unreadable (%v)", dsn, has, err)
		}
	}
}

// A passfile, named by PGPASSFILE or in the string, is where the password
// belongs: pgx reads one from it, and the string is still accepted.
func TestPassfileAllowed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pgpass")
	if err := os.WriteFile(path, []byte("*:*:*:agent:from-the-passfile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGPASSWORD", "")
	for _, c := range []struct{ env, dsn string }{
		{path, "host=db.example.test user=agent dbname=app"},
		{"", "host=db.example.test user=agent dbname=app passfile=" + path},
		{"", "postgres://agent@db.example.test/app?passfile=" + path},
	} {
		t.Setenv("PGPASSFILE", c.env)
		cfg, err := pgxpool.ParseConfig(c.dsn)
		if err != nil || cfg.ConnConfig.Password != "from-the-passfile" {
			t.Fatalf("%q: pgx did not read the passfile: %v", c.dsn, err)
		}
		if has, err := HasPassword(c.dsn); has || err != nil {
			t.Errorf("%q (PGPASSFILE %q) read as carrying a password", c.dsn, c.env)
		}
	}
}
