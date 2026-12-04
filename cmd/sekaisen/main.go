// Command sekaisen checks, draws and simulates pipeline definitions, and
// lists and shows the runs a PostgreSQL store holds:
//
//	sekaisen check <file...> [--json]
//	sekaisen render <file> [--current <stage>]
//	sekaisen simulate <file> --script <yaml> [--json]
//	sekaisen simulate <file> --explore [--max-depth N] [--max-paths N] [--max-steps N] [--json]
//	sekaisen runs --store <dsn> [--schema <name>] [--owner <role>] [--status <s>[,<s>…]]… [--limit N] [--json]
//	sekaisen status <run_id> --store <dsn> [--schema <name>] [--owner <role>] [--json] [--mermaid]
//
// runs and status read the schema in a read-only transaction, as a role that
// needs only USAGE on the schema and SELECT on its tables. --store is a
// PostgreSQL connection string without a password: the password comes from
// PGPASSWORD, a passfile (PGPASSFILE) or peer authentication, since a command
// line is readable by every user of the machine. No output repeats the
// connection string; a connection error may name the host, the user and the
// database.
//
// It exits 0 on success, 1 for a finding, a failed run, a problem or a
// failure, and 2 for a usage error.
package main

import (
	"context"
	"os"

	"github.com/d3vn0mi/sekaisen/cli"
)

func main() {
	os.Exit(cli.Main(context.Background(), os.Args[1:], cli.IO{Out: os.Stdout, Err: os.Stderr}, cli.Options{}))
}
