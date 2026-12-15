//go:build integration

package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/faustbrian/go-migrations/postgres/integration/internal/livedb"
	migrations "github.com/faustbrian/go-migrations/v5"
	"github.com/faustbrian/go-migrations/v5/postgres"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/pgxpool"
)

// cancelRequestPool returns a one-connection pool whose context watcher sends
// a PostgreSQL cancel request instead of closing the connection, so a
// cancelled statement fails with SQLSTATE 57014 and the session survives.
func cancelRequestPool(t *testing.T, ctx context.Context, fixture *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	config := fixture.Config()
	config.MaxConns = 1
	config.ConnConfig.BuildContextWatcherHandler = func(conn *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{Conn: conn, DeadlineDelay: 5 * time.Second}
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	return pool
}

// onlyContextErrors reports whether every leaf cause is the caller's context
// error, so no driver diagnostic or independent failure remains.
func onlyContextErrors(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !onlyContextErrors(cause) {
				return false
			}
		}
		return true
	}
	if cause := errors.Unwrap(err); cause != nil {
		return onlyContextErrors(cause)
	}

	return err == context.Canceled || err == context.DeadlineExceeded
}

// sessionPID reports the server process ID of the pool's only connection.
func sessionPID(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int32 {
	t.Helper()
	var pid int32
	if err := pool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}

	return pid
}

// assertSessionReturnedClean requires the pool's next lease to be the same
// server session that was cancelled, with no advisory lock and the default
// statement_timeout, proving cleanup restored it instead of replacing it.
func assertSessionReturnedClean(t *testing.T, ctx context.Context, pool *pgxpool.Pool, owner int32) {
	t.Helper()
	var pid int32
	var timeout string
	var locks int
	if err := pool.QueryRow(ctx, "SELECT pg_backend_pid(), current_setting('statement_timeout'), (SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid())").Scan(&pid, &timeout, &locks); err != nil {
		t.Fatal(err)
	}
	if pid != owner || timeout != "0" || locks != 0 {
		t.Fatalf("returned session pid=%d (cancelled %d) statement_timeout=%s advisory locks=%d; want the same session restored and unlocked", pid, owner, timeout, locks)
	}
}

func TestPgxCancelRequestTransactionalApplyIsPureCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fixture, _ := livedb.IsolatedDatabase(t, ctx)
	pool := cancelRequestPool(t, ctx, fixture)
	backend, err := postgres.New(pool, postgres.WithLockTimeout(5*time.Second), postgres.WithStatementTimeout(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	migration, err := migrations.NewMigration(1, "cancel_transactional", migrations.TransactionModeDefault, "SELECT pg_sleep(10);", "")
	if err != nil {
		t.Fatal(err)
	}
	owner := sessionPID(t, ctx, pool)
	session, err := backend.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// pgxpool.Close waits for leased sessions; release before it on failure.
	t.Cleanup(func() { _ = session.Release(context.Background()) })
	if err := session.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	_, err = session.Apply(short, migration)
	stop()
	if !errors.Is(err, context.DeadlineExceeded) || !onlyContextErrors(err) || errors.Is(err, postgres.ErrDatabaseOperationFailed) {
		t.Fatalf("Apply() error = %v, want only the caller deadline", err)
	}
	records, err := session.Records(ctx)
	if err != nil || len(records) != 0 {
		t.Fatalf("history after cancelled transactional apply = %v, %v; want empty", records, err)
	}
	if err := session.Release(context.Background()); err != nil {
		t.Fatalf("Release() after cancel request error = %v, want nil", err)
	}
	assertSessionReturnedClean(t, ctx, pool, owner)
}

func TestPgxCancelRequestFreshPreflightIsPureCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fixture, _ := livedb.IsolatedDatabase(t, ctx)
	pool := cancelRequestPool(t, ctx, fixture)
	backend, err := postgres.New(pool, postgres.WithLockTimeout(5*time.Second), postgres.WithOperationTimeout(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	first, err := migrations.NewMigration(1, "fresh_after_preflight", migrations.TransactionModeDefault, "CREATE TABLE public.fresh_after_preflight(id bigint)", "")
	if err != nil {
		t.Fatal(err)
	}
	owner := sessionPID(t, ctx, pool)
	short, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	records, err := backend.InstallFresh(short, []migrations.Migration{first}, "SELECT pg_sleep(10)")
	stop()
	if records != nil || !errors.Is(err, context.DeadlineExceeded) || !onlyContextErrors(err) {
		t.Fatalf("InstallFresh() = %v, %v; want only the caller deadline", records, err)
	}
	var absent bool
	if err := fixture.QueryRow(ctx, "SELECT to_regclass('public.migrations') IS NULL AND to_regclass('public.fresh_after_preflight') IS NULL").Scan(&absent); err != nil || !absent {
		t.Fatal("cancelled preflight left ledger or schema behind", err)
	}
	assertSessionReturnedClean(t, ctx, pool, owner)
}

func TestPgxCancelRequestLedgerReadIsPureCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fixture, _ := livedb.IsolatedDatabase(t, ctx)
	pool := cancelRequestPool(t, ctx, fixture)
	backend, err := postgres.New(pool, postgres.WithLockTimeout(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	owner := sessionPID(t, ctx, pool)
	session, err := backend.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// pgxpool.Close waits for leased sessions; release before it on failure.
	t.Cleanup(func() { _ = session.Release(context.Background()) })
	if err := session.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	// Hold the ledger exclusively from another session so the read blocks.
	blocker, err := fixture.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocker.Rollback(context.Background()) })
	if _, err := blocker.Exec(ctx, "LOCK TABLE public.migrations IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	records, err := session.Records(short)
	stop()
	if records != nil || !errors.Is(err, context.DeadlineExceeded) || !onlyContextErrors(err) {
		t.Fatalf("Records() = %v, %v; want only the caller deadline", records, err)
	}
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := session.Release(context.Background()); err != nil {
		t.Fatalf("Release() after cancel request error = %v, want nil", err)
	}
	assertSessionReturnedClean(t, ctx, pool, owner)
}
