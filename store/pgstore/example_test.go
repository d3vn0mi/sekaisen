// Opening the PostgreSQL store for a dispatching engine. It needs a
// database, so it is compiled but not run.
package pgstore_test

import (
	"context"
	"log"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

func ExampleOpen() {
	if err := openForEngine(context.Background()); err != nil {
		log.Fatal(err)
	}
}

// openForEngine opens the store a dispatching engine runs on, as the role
// that owns the schema.
func openForEngine(ctx context.Context) error {
	// No password in the connection string: peer authentication over the
	// local socket, or a passfile only the host's user can read.
	pool, err := pgxpool.New(ctx, "host=/run/postgresql dbname=demo user=demo_owner")
	if err != nil {
		return err
	}
	defer pool.Close() // the pool stays the host's: Store.Close leaves it open

	// Open waits for a lock any role on the database can hold, so bound it.
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	st, err := pgstore.Open(octx, pool, pgstore.Options{
		Schema:  "demo",         // one schema per program; "sekaisen" when empty
		Harness: "demo-harness", // the harness instance this schema is bound to
	})
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }() // Close only marks the store closed; it cannot fail

	// st is the engine's Options.Store. Each transition sends a NOTIFY on
	// this channel, a wake-up hint for a host that listens.
	log.Println("transitions notify", st.Channel())
	return nil
}
