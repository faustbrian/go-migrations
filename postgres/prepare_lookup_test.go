package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	migrations "github.com/faustbrian/go-migrations/v5"
	"github.com/faustbrian/go-migrations/v5/postgres"
)

func TestSessionPrepareUsesOnlySelectedExistingTable(t *testing.T) {
	t.Parallel()
	for _, namespace := range []string{"", "restricted"} {
		for _, kind := range []string{"r", "p", "v", "m", "S"} {
			t.Run(namespace+"/"+kind, func(t *testing.T) {
				t.Parallel()
				database, mock := newMockDatabase(t)
				backend, err := postgres.NewMockBackend(database)
				if err != nil {
					t.Fatal(err)
				}
				name := "migrations"
				if namespace != "" {
					backend, err = backend.ForNamespace(namespace)
					if err != nil {
						t.Fatal(err)
					}
					name = "golib_migrations_" + namespace
				}
				mock.ExpectQuery("pg_try_advisory_lock").WillReturnRows(postgres.NewMockRows([]string{"locked"}).AddRow(true))
				session, err := backend.Acquire(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				mock.ExpectQuery("pg_catalog.pg_class").WithArgs(name).
					WillReturnRows(postgres.NewMockRows([]string{"relkind"}).AddRow(kind))
				err = session.Prepare(context.Background())
				if kind == "r" || kind == "p" {
					if err != nil {
						t.Fatal("existing selected table requires no schema creation", err)
					}
				} else if !errors.Is(err, postgres.ErrLedgerConflict) {
					t.Fatal("non-table selected ledger must conflict", err)
				}
				mock.ExpectQuery("pg_advisory_unlock").WillReturnRows(postgres.NewMockRows([]string{"unlocked"}).AddRow(true))
				if err := session.Release(context.Background()); err != nil {
					t.Fatal(err)
				}
				assertExpectations(t, mock)
			})
		}
	}
}

func TestSessionPreparationLookupHasOperationDeadline(t *testing.T) {
	t.Parallel()
	database, mock := newMockDatabase(t)
	backend, err := postgres.NewMockBackend(database, postgres.WithOperationTimeout(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("pg_try_advisory_lock").WillReturnRows(postgres.NewMockRows([]string{"locked"}).AddRow(true))
	session, err := backend.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("pg_catalog.pg_class").WithArgs("migrations").WillDelayFor(time.Second).
		WillReturnRows(postgres.NewMockRows([]string{"relkind"}).AddRow("r"))
	if err := session.Prepare(context.Background()); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, postgres.ErrDatabaseOperationFailed) {
		t.Fatal("catalog lookup lost operation deadline or database failure", err)
	}
	mock.ExpectQuery("pg_advisory_unlock").WillReturnRows(postgres.NewMockRows([]string{"unlocked"}).AddRow(true))
	if err := session.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertExpectations(t, mock)
}

func TestRunnerPreparationRetainsCatalogAndCleanupFailures(t *testing.T) {
	t.Parallel()
	independent := errors.New("private catalog failure")
	cleanup := errors.New("private unlock failure")
	for name, test := range map[string]struct {
		cause   error
		cancel  bool
		cleanup error
	}{
		"database failure":        {cause: independent},
		"caller cancellation":     {cause: context.Canceled, cancel: true},
		"dependency deadline":     {cause: context.DeadlineExceeded},
		"coincident cancellation": {cause: independent, cancel: true},
		"joined cancellation":     {cause: errors.Join(context.Canceled, independent), cancel: true},
		"independent cleanup":     {cause: independent, cancel: true, cleanup: cleanup},
		"mixed missing result":    {cause: errors.Join(pgx.ErrNoRows, independent)},
		"mixed missing cleanup":   {cause: errors.Join(pgx.ErrNoRows, independent), cleanup: cleanup},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			database, mock := newMockDatabase(t)
			lookups := 0
			database.OnQuery = func(query string) {
				if strings.Contains(query, "pg_catalog.pg_class") {
					lookups++
					if test.cancel {
						cancel()
					}
				}
			}
			mock.ExpectQuery("pg_try_advisory_lock").WillReturnRows(postgres.NewMockRows([]string{"locked"}).AddRow(true))
			mock.ExpectQuery("pg_catalog.pg_class").WillReturnError(test.cause)
			unlock := mock.ExpectQuery("pg_advisory_unlock")
			if test.cleanup != nil {
				unlock.WillReturnError(test.cleanup)
				mock.ExpectClose()
			} else {
				unlock.WillReturnRows(postgres.NewMockRows([]string{"unlocked"}).AddRow(true))
			}
			backend, err := postgres.NewMockBackend(database)
			if err != nil {
				t.Fatal(err)
			}
			runner, err := migrations.NewRunner(prepareFailureSource{newMigration(t, migrations.TransactionModeDefault)}, backend)
			if err != nil {
				t.Fatal(err)
			}
			_, err = runner.Up(ctx)
			if !errors.Is(err, test.cause) || !errors.Is(err, postgres.ErrDatabaseOperationFailed) ||
				errors.Is(err, cleanup) != (test.cleanup != nil) || (test.cancel && !errors.Is(err, context.Canceled)) {
				t.Fatal("runner lost catalog, cancellation or cleanup cause", err)
			}
			// The scripted connection rejects any statement after the lookup other
			// than unlock, so no ledger creation or migration SQL ran.
			if lookups != 1 || database.Discarded != boolCount(test.cleanup != nil) || database.Released != boolCount(test.cleanup == nil) {
				t.Fatalf("lookup failure retained uncertain ownership: lookups=%d discarded=%d released=%d", lookups, database.Discarded, database.Released)
			}
			assertExpectations(t, mock)
			assertPrivateFailureRedacted(t, err)
		})
	}
}

func TestReadLedgerPreservesMixedCatalogFailure(t *testing.T) {
	t.Parallel()
	independent := errors.New("private catalog failure")
	cleanup := errors.New("private rollback failure")
	for _, rollbackFailure := range []error{nil, cleanup} {
		t.Run("rollback="+fmt.Sprint(rollbackFailure != nil), func(t *testing.T) {
			t.Parallel()
			database, mock := newMockDatabase(t)
			backend, err := postgres.NewMockBackend(database)
			if err != nil {
				t.Fatal(err)
			}
			mock.ExpectBegin()
			mock.ExpectQuery("pg_catalog.pg_class").WillReturnError(errors.Join(pgx.ErrNoRows, independent))
			rollback := mock.ExpectRollback()
			if rollbackFailure != nil {
				rollback.WillReturnError(rollbackFailure)
			}
			records, err := backend.ReadLedger(context.Background())
			if records != nil || !errors.Is(err, independent) || !errors.Is(err, postgres.ErrDatabaseOperationFailed) ||
				errors.Is(err, cleanup) != (rollbackFailure != nil) {
				t.Fatal("discovery hid catalog failure or cleanup failure as empty history", err)
			}
			assertPrivateFailureRedacted(t, err)
			assertExpectations(t, mock)
		})
	}
}

type prepareFailureSource []migrations.Migration

func (source prepareFailureSource) Load(context.Context) ([]migrations.Migration, error) {
	return source, nil
}

func boolCount(value bool) int {
	if value {
		return 1
	}
	return 0
}
