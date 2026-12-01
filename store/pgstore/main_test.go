package pgstore_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

// The images the tests run against, pinned by tag and digest and raised by
// pull request. The default is the newest PostgreSQL release; the second is
// the oldest supported one, which CI runs through SEKAISEN_PG_IMAGE.
//
//	postgres:19-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f
//	postgres:15-alpine@sha256:71280c83ff4f237f613c69f706729310e1ab65f70f6c06824bc53ba6b7480875
const defaultImage = "postgres:19-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f"

var (
	// skipReason is why the PostgreSQL tests cannot run; empty when they can.
	skipReason string
	// adminConfig connects to the container's own database as its superuser.
	adminConfig *pgxpool.Config
	// adminPool is the pool of adminConfig.
	adminPool *pgxpool.Pool
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()
	if os.Getenv(childPointEnv) != "" {
		// A child engine of the restart test runs on the parent's server and
		// starts or stops no container of its own.
		if reason := connect(ctx, os.Getenv(childDSNEnv)); reason != "" {
			fmt.Fprintln(os.Stderr, "restart child:", reason)
			return 1
		}
		code := m.Run()
		adminPool.Close()
		return code
	}
	reason := startContainer(ctx)
	if reason != "" {
		if os.Getenv("SEKAISEN_PG_REQUIRED") == "1" {
			fmt.Fprintln(os.Stderr, "SEKAISEN_PG_REQUIRED=1 and PostgreSQL is not available:", reason)
			// A start that failed while waiting may still have left a
			// container behind, which the reaper would not remove when it
			// is disabled.
			stopContainer(ctx)
			return 1
		}
		skipReason = reason
	}
	code := m.Run()
	stopContainer(ctx)
	return code
}

var container *postgres.PostgresContainer

// startContainer starts the throwaway server and returns why it could not.
func startContainer(ctx context.Context) string {
	provider, err := testcontainers.NewDockerProvider()
	if err != nil {
		return "no Docker: " + err.Error()
	}
	defer func() { _ = provider.Close() }() // only the probe client; the container is unaffected
	if err := provider.Health(ctx); err != nil {
		return "Docker is not healthy: " + err.Error()
	}
	image := os.Getenv("SEKAISEN_PG_IMAGE")
	if image == "" {
		image = defaultImage
	}
	container, err = postgres.Run(ctx, image, postgres.BasicWaitStrategies())
	if err != nil {
		return "start " + image + ": " + err.Error()
	}
	conn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "connection string: " + err.Error()
	}
	return connect(ctx, conn)
}

// connect sets adminConfig and adminPool from the connection string and
// returns why it could not.
func connect(ctx context.Context, conn string) string {
	var err error
	adminConfig, err = pgxpool.ParseConfig(conn)
	if err != nil {
		return "parse connection string: " + err.Error()
	}
	adminPool, err = pgxpool.NewWithConfig(ctx, adminConfig)
	if err != nil {
		return "connect: " + err.Error()
	}
	return ""
}

func stopContainer(ctx context.Context) {
	if adminPool != nil {
		adminPool.Close()
	}
	if container != nil {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := testcontainers.TerminateContainer(container, testcontainers.StopContext(stopCtx)); err != nil {
			fmt.Fprintln(os.Stderr, "terminate container:", err)
		}
	}
}

// execModes are the query modes a host may give its pool, by the names a
// connection string uses for them.
var execModes = []struct {
	name string
	mode pgx.QueryExecMode
}{
	{"cache_statement", pgx.QueryExecModeCacheStatement},
	{"cache_describe", pgx.QueryExecModeCacheDescribe},
	{"describe_exec", pgx.QueryExecModeDescribeExec},
	{"exec", pgx.QueryExecModeExec},
	{"simple_protocol", pgx.QueryExecModeSimpleProtocol},
}

// poolInMode returns a pool on the container's database whose statements run
// in the mode, closed when the test ends.
func poolInMode(t *testing.T, mode pgx.QueryExecMode) *pgxpool.Pool {
	t.Helper()
	cfg := pgPool(t).Config()
	cfg.ConnConfig.DefaultQueryExecMode = mode
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// pgPool returns the pool on the container's database, or skips the test.
func pgPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if skipReason != "" {
		t.Skip(skipReason)
	}
	return adminPool
}

// randomName returns prefix plus 16 hex digits.
func randomName(t *testing.T, prefix string) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return prefix + hex.EncodeToString(b)
}

// newSchema returns a fresh schema name and drops the schema, with
// everything in it, when the test ends.
func newSchema(t *testing.T) string {
	t.Helper()
	pool := pgPool(t)
	name := randomName(t, "t_")
	dropSchemaAtEnd(t, pool, name)
	return name
}

func dropSchemaAtEnd(t *testing.T, pool *pgxpool.Pool, name string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{name}.Sanitize()+" CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", name, err)
		}
	})
}

// newDatabase creates a database with the given encoding, returns a pool on
// it, and drops both when the test ends.
func newDatabase(t *testing.T, encoding string) *pgxpool.Pool {
	t.Helper()
	admin := pgPool(t)
	ctx := context.Background()
	name := randomName(t, "db_")
	create := fmt.Sprintf("CREATE DATABASE %s ENCODING '%s' TEMPLATE template0", pgx.Identifier{name}.Sanitize(), encoding)
	if encoding != "UTF8" {
		create += " LC_COLLATE 'C' LC_CTYPE 'C'"
	}
	if _, err := admin.Exec(ctx, create); err != nil {
		t.Fatalf("create database: %v", err)
	}
	cfg := adminConfig.Copy()
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect to %s: %v", name, err)
	}
	t.Cleanup(func() {
		pool.Close()
		if _, err := admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("drop database %s: %v", name, err)
		}
	})
	return pool
}
