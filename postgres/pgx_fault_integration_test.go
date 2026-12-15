//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	migrations "github.com/faustbrian/go-migrations/v5"
	"github.com/faustbrian/go-migrations/v5/postgres"
)

func TestPgxDiscardRemovesSessionFromPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := disposableDatabase(t, ctx)
	pool := clonePool(t, ctx, fixture, 1)

	released, err := postgres.LeasedBackendPID(ctx, pool, false)
	if err != nil {
		t.Fatal(err)
	}
	discarded, err := postgres.LeasedBackendPID(ctx, pool, true)
	if err != nil {
		t.Fatal(err)
	}
	if discarded != released {
		t.Fatalf("released session %d was not reused (got %d)", released, discarded)
	}
	next, err := postgres.LeasedBackendPID(ctx, pool, false)
	if err != nil {
		t.Fatal(err)
	}
	if next == discarded {
		t.Fatalf("discarded session %d reached the next borrower", discarded)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var alive bool
		if err := fixture.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE pid=$1)", discarded).Scan(&alive); err != nil {
			t.Fatal(err)
		}
		if !alive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("discarded server session %d is still running", discarded)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// A tainted session can be idle and live: here RESET statement_timeout fails
// after the migration, so the session still carries the migration timeout
// while unlock succeeds. pgxpool would reuse such a session on release, so
// discard must destroy it: the server process ends and the next borrower gets
// a new session with the default timeout.
func TestPgxTaintedIdleSessionIsDestroyedNotReused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	db := disposableDatabase(t, ctx)
	pool := clonePool(t, ctx, db, 1)
	fault := &postgres.CommandFault{ResetTimeout: true}
	backend, err := postgres.NewFaultBackend(pool, fault, postgres.WithStatementTimeout(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	migration, err := migrations.NewMigration(1, "tainted_idle", migrations.TransactionModeNone, "CREATE TABLE public.tainted_idle(id int);", "")
	if err != nil {
		t.Fatal(err)
	}
	session, err := backend.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	var pid int32
	var state, timeout string
	if err := db.QueryRow(ctx, "SELECT pid FROM pg_locks WHERE locktype='advisory' AND granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database())").Scan(&pid); err != nil {
		t.Fatalf("lock owner: %v", err)
	}
	if _, err := session.Apply(ctx, migration); !errors.Is(err, postgres.ErrDatabaseOperationFailed) {
		t.Fatalf("Apply() error = %v, want timeout restoration failure", err)
	}
	if err := db.QueryRow(ctx, "SELECT state FROM pg_stat_activity WHERE pid=$1", pid).Scan(&state); err != nil || state != "idle" {
		t.Fatalf("tainted session %d state = %q, %v; want a live idle session", pid, state, err)
	}
	if err := session.Release(ctx); err != nil {
		t.Fatalf("Release() error = %v", err)
	}
	if fault.Discarded.Load() != 1 {
		t.Fatalf("tainted session discarded %d times, want 1", fault.Discarded.Load())
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var alive bool
		if err := db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE pid=$1)", pid).Scan(&alive); err != nil {
			t.Fatal(err)
		}
		if !alive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("tainted session %d is still running after discard", pid)
		}
		time.Sleep(25 * time.Millisecond)
	}
	var next int32
	if err := pool.QueryRow(ctx, "SELECT pg_backend_pid(), current_setting('statement_timeout')").Scan(&next, &timeout); err != nil {
		t.Fatal(err)
	}
	if next == pid || timeout != "0" {
		t.Fatalf("next borrower got session %d with statement_timeout %q; want a new session with the default", next, timeout)
	}
}
