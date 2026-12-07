// A host that runs the engine as its own service beside an OpenClaw gateway:
// it opens the store, builds the adapter and the engine, reconciles, runs
// both, and settles the turns again each time the adapter reconnects. It
// needs a gateway and a database, so it is compiled but not run.
package openclaw_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/d3vn0mi/sekaisen/adapter/openclaw"
	"github.com/d3vn0mi/sekaisen/engine"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
	"github.com/d3vn0mi/sekaisen/store/pgstore"
)

const (
	// hostStateDir holds the host's credential files, each mode 0600 and
	// readable only by the host's user: the gateway token, and the device
	// identity and device token the adapter writes there itself.
	hostStateDir = "/var/lib/demo-pipelines"
	// hostPipelineFile is the one pipeline this host runs.
	hostPipelineFile = "/etc/demo-pipelines/review/pipeline.yaml"
)

// onePipeline is the engine's definition source for a single pipeline.
type onePipeline struct{ loaded *format.Loaded }

func (d onePipeline) Current(pipelineID string) (*format.Loaded, bool) {
	return d.loaded, pipelineID == d.loaded.Def.ID
}

func Example() {
	if err := runHost(context.Background()); err != nil {
		log.Fatal(err)
	}
}

// runHost serves until it is told to stop, or the adapter meets what it
// cannot mend.
func runHost(ctx context.Context) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The store, as the role that owns the schema: peer authentication over
	// the local socket, with the host's operating-system user mapped to
	// demo_owner, and no password. Open creates or migrates the schema and
	// binds it to this harness.
	pool, err := pgxpool.New(ctx, "host=/run/postgresql dbname=demo user=demo_owner")
	if err != nil {
		return err
	}
	defer pool.Close()
	st, err := pgstore.Open(ctx, pool, pgstore.Options{Schema: "demo", Harness: "openclaw@demo"})
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }() // Close only marks the store closed; it cannot fail

	// The adapter: credentials are paths, never values. The gateway token is
	// sent only until the owner approves the pairing once; the device token
	// the gateway then issues is used from there on.
	gateway, err := openclaw.New(openclaw.Options{
		URL:            "ws://127.0.0.1:18789",
		Identity:       hostStateDir + "/identity.json",
		DeviceToken:    hostStateDir + "/device-token.json",
		BootstrapToken: hostStateDir + "/gateway-token",
		Agents:         []string{"drafter", "checker"},
	})
	if err != nil {
		return err
	}

	// The engine: the token secret is kept out of the store, in a file only
	// this host reads.
	secret, err := os.ReadFile(hostStateDir + "/token-secret")
	if err != nil {
		return err
	}
	loaded, err := format.Load(hostPipelineFile)
	if err != nil {
		return err
	}
	if len(loaded.Problems) > 0 {
		return fmt.Errorf("%s: %v", hostPipelineFile, loaded.Problems)
	}
	registry := host.NewRegistry() // register the pipeline's checks, actions and facts here
	eng, err := engine.New(engine.Options{
		Store:       st,
		Harness:     gateway,
		Registry:    registry,
		Definitions: onePipeline{loaded},
		TokenSecret: secret,
	})
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	var gatewayErr error
	wg.Go(func() {
		// Run returns early only for what reconnecting cannot mend: an
		// unusable credential file or another protocol version.
		if err := gateway.Run(ctx); err != nil {
			gatewayErr = err
			cancel()
		}
	})
	wg.Go(func() {
		// A gateway restart cuts the turns in flight. On each reconnect,
		// Resettle reads them again: a turn the gateway cut or no longer
		// knows ends lost, and its stage's retry policy applies. Wire this
		// only once a live turn has shown its ledger row on this gateway's
		// version: where the row does not show, every read is unknown and a
		// reconnect ends every turn in flight lost.
		for {
			select {
			case <-ctx.Done():
				return
			case <-gateway.Reconnected():
				if err := eng.Resettle(ctx); err != nil && ctx.Err() == nil {
					log.Print(err)
				}
			}
		}
	})

	// Settle what was in flight when the engine last stopped, then tick
	// until ctx ends. Run reconciles too; calling Reconcile first stops the
	// host on a failure before any tick.
	err = eng.Reconcile(ctx)
	if err == nil {
		err = eng.Run(ctx)
	}
	cancel()
	wg.Wait()
	if errors.Is(err, context.Canceled) {
		err = nil
	}
	return errors.Join(gatewayErr, err)
}
