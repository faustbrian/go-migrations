//go:build integration

package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	migrations "github.com/faustbrian/go-migrations/v5"
	"github.com/faustbrian/go-migrations/v5/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ledgerDiscoverySource struct{ step migrations.Migration }

func (s ledgerDiscoverySource) Load(ctx context.Context) ([]migrations.Migration, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return []migrations.Migration{s.step}, nil
}

// MIG-04 uses an isolated database on the disposable loopback server that
// liveServerURL requires. PostgreSQL rejects DDL on the read-only pool,
// including the legacy Status preparation path.
func TestReadLedgerAgainstReadOnlyPostgreSQL(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	admin, readonly := isolatedMigrationDatabase(t, ctx)
	reader, err := postgres.New(readonly, postgres.WithOperationTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	assertReadOnlyDiscovery(t, ctx, admin, readonly, reader)
}

// Each caller owns a unique database on the disposable server named by
// POSTGRES_URL; no test can install schema into another test's ledger.
func isolatedMigrationDatabase(t *testing.T, ctx context.Context) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	config, err := pgxpool.ParseConfig(liveServerURL(t))
	if err != nil {
		t.Fatal("POSTGRES_URL is not a valid PostgreSQL connection string")
	}
	root, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal("cannot open fixture owner")
	}
	t.Cleanup(root.Close)
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal("cannot name isolated database")
	}
	name := "discovery_" + hex.EncodeToString(nonce[:])
	if _, err := root.Exec(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		t.Fatal("cannot create isolated fixture database")
	}
	t.Cleanup(func() {
		// The drop runs after the test's context may have ended.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := root.Exec(cleanup, `DROP DATABASE "`+name+`" WITH (FORCE)`); err != nil {
			t.Error("isolated fixture database cleanup failed")
		}
	})
	isolated := config.Copy()
	isolated.ConnConfig.Database = name
	admin, err := pgxpool.NewWithConfig(ctx, isolated)
	if err != nil {
		t.Fatal("cannot open disposable fixture")
	}
	t.Cleanup(admin.Close)
	if err := admin.Ping(ctx); err != nil {
		t.Fatal("disposable fixture unavailable")
	}
	readonlyConfig := isolated.Copy()
	readonlyConfig.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	readonly, err := pgxpool.NewWithConfig(ctx, readonlyConfig)
	if err != nil {
		t.Fatal("cannot open read-only fixture")
	}
	t.Cleanup(readonly.Close)
	return admin, readonly
}

// clonePool opens another pool on the same disposable fixture so contenders
// and fault clients use exactly that database. A positive maxConns caps it.
func clonePool(t *testing.T, ctx context.Context, db *pgxpool.Pool, maxConns int32) *pgxpool.Pool {
	t.Helper()
	config := db.Config()
	if maxConns > 0 {
		config.MaxConns = maxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal("cannot clone disposable fixture pool")
	}
	t.Cleanup(pool.Close)
	return pool
}

func assertReadOnlyDiscovery(t *testing.T, ctx context.Context, admin, readonly *pgxpool.Pool, reader *postgres.Backend) {
	t.Helper()
	records, err := reader.ReadLedger(ctx)
	if err != nil || len(records) != 0 {
		t.Fatal("fresh read-only discovery attempted preparation", err)
	}
	var exists bool
	if err := admin.QueryRow(ctx, "SELECT to_regclass('public.migrations') IS NOT NULL").Scan(&exists); err != nil || exists {
		t.Fatal("discovery created a ledger")
	}
	step, err := migrations.NewMigration(1, "discovery_consumer", migrations.TransactionModeDefault, "CREATE TABLE public.discovery_consumer(id bigint PRIMARY KEY)", "")
	if err != nil {
		t.Fatal(err)
	}
	source := ledgerDiscoverySource{step}
	plan, err := migrations.PlanUp([]migrations.Migration{step}, records)
	if err != nil || len(plan.Steps()) != 1 {
		t.Fatal("empty authority could not plan native source", err)
	}
	legacy, err := migrations.NewRunner(source, reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Status(ctx); !errors.Is(err, postgres.ErrDatabaseOperationFailed) {
		t.Fatal("fixture did not enforce read-only DDL denial")
	}
	writer, err := postgres.New(admin)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(source, writer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Up(ctx); err != nil {
		t.Fatal("native migration install failed", err)
	}
	records, err = reader.ReadLedger(ctx)
	if err != nil || len(records) != 1 || records[0].Version() != 1 || records[0].Checksum() != step.Checksum() || records[0].Dirty() {
		t.Fatal("installed native identity changed", err)
	}
	// Waiting on a real exclusive DDL lock must honor the discovery budget and
	// release its borrowed transaction/connection after cancellation.
	lock, err := admin.Begin(ctx)
	if err != nil {
		t.Fatal("cannot establish fixture lock")
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, "LOCK TABLE public.migrations IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal("cannot hold fixture lock")
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	_, err = reader.ReadLedger(short)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("blocked discovery ignored deadline", err)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal("cannot release fixture lock")
	}
	if _, err := admin.Exec(ctx, "UPDATE public.migrations SET dirty=true, finished_at=NULL WHERE version=1"); err != nil {
		t.Fatal("cannot establish dirty history")
	}
	records, err = reader.ReadLedger(ctx)
	if err != nil || len(records) != 1 || !records[0].Dirty() {
		t.Fatal("dirty history hidden", err)
	}
	if _, err := migrations.PlanUp([]migrations.Migration{step}, records); !errors.Is(err, migrations.ErrDirty) {
		t.Fatal("dirty history planned as healthy")
	}
	if _, err := admin.Exec(ctx, "DROP TABLE public.migrations; CREATE VIEW public.migrations AS SELECT 1 AS version"); err != nil {
		t.Fatal("cannot establish foreign relation fixture")
	}
	if records, err := reader.ReadLedger(ctx); !errors.Is(err, postgres.ErrLedgerConflict) || len(records) != 0 {
		t.Fatal("foreign relation admitted", err)
	}
	if err := readonly.Ping(ctx); err != nil {
		t.Fatal("borrowed pool was closed")
	}
}
