package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	migrations "github.com/faustbrian/go-migrations/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDatabaseFailureRedactsDriverDiagnosticByDefault(t *testing.T) {
	t.Parallel()

	cause := structuredDatabaseDiagnostic{Password: "private"}
	err := databaseFailure("inspect migration ledger", cause)
	if !errors.Is(err, ErrDatabaseOperationFailed) || !errors.Is(err, cause) {
		t.Fatalf("databaseFailure() error = %v, want stable and driver classifications", err)
	}
	for _, format := range []string{"%s", "%q", "%v", "%+v", "%#v"} {
		rendered := fmt.Sprintf(format, err)
		if strings.Contains(rendered, cause.Error()) || strings.Contains(rendered, "private") {
			t.Fatalf("databaseFailure() format %s disclosed driver diagnostic: %q", format, rendered)
		}
	}
}

type structuredDatabaseDiagnostic struct {
	Password string
}

func TestDatabaseFailureKeepsClassificationOutOfCauseTree(t *testing.T) {
	t.Parallel()
	private := errors.New("private independent failure")
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, fmt.Errorf("wrapped: %w", context.Canceled), errors.Join(context.Canceled, private), private} {
		err := databaseFailure("inspect migration ledger", cause)
		if !errors.Is(err, ErrDatabaseOperationFailed) || !errors.Is(err, cause) {
			t.Fatal("stable or original cause classification was lost")
		}
		if errors.Unwrap(err) != cause { //nolint:errorlint // the single original cause must be exactly the unwrapped error
			t.Error("classification marker obscured the original single cause")
		}
		for _, format := range []string{"%s", "%q", "%v", "%+v", "%#v"} {
			if strings.Contains(fmt.Sprintf(format, err), "private") {
				t.Errorf("format %s exposed driver diagnostics", format)
			}
		}
	}
}

func (structuredDatabaseDiagnostic) Error() string { return "driver operation failed" }

// These ownership checks run before parallel fixtures that can wait on a
// broken session or an unclosed catalog cursor.
func TestPostgresOwnershipBoundaries(t *testing.T) {
	if !t.Run("released session rejects immediately", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if err := (&session{}).Prepare(ctx); !errors.Is(err, ErrSessionReleased) {
			t.Fatalf("Prepare(released) error = %v, want ErrSessionReleased", err)
		}
	}) {
		return
	}
	if !t.Run("canceled contention does not start an operation", func(t *testing.T) {
		gate := newOperationGate()
		release, err := gate.acquire(context.Background())
		if err != nil {
			t.Fatalf("acquire gate: %v", err)
		}
		defer release()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		operationCtx, finish, err := (&session{gate: gate}).beginOperation(ctx)
		if !errors.Is(err, context.Canceled) || operationCtx != nil || finish != nil {
			t.Fatalf("beginOperation(canceled contention) = context %v, finish %t, error %v; want canceled rejection", operationCtx, finish != nil, err)
		}
	}) {
		return
	}
	if !t.Run("release relinquishes connection", func(t *testing.T) {
		owned, mock := faultSession(t, 0)
		mock.ExpectQuery("SELECT pg_advisory_unlock").WillReturnRows(
			NewMockRows([]string{"pg_advisory_unlock"}).AddRow(true),
		)
		if err := owned.Release(context.Background()); err != nil {
			t.Fatalf("Release() error = %v", err)
		}
		if !owned.released || owned.connection != nil {
			t.Fatal("Release() retained the advisory-lock connection")
		}
		assertFaultExpectations(t, mock)
	}) {
		return
	}
	t.Run("catalog rows are returned", func(t *testing.T) {
		_, mock := faultDatabase(t)
		mock.ExpectQuery("SELECT object_identity, definition FROM schema_objects").WillReturnRows(
			NewMockRows([]string{"object_identity", "definition"}).AddRow("table:public.users", "table definition"),
		)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		objects, err := inspectObjects(ctx, mock, "")
		if err != nil || len(objects) != 1 || objects[0].Identity != "table:public.users" {
			t.Fatalf("inspectObjects() = %#v, %v, want catalog object", objects, err)
		}
		assertFaultExpectations(t, mock)
	})
}

func TestDatabaseContextFailurePreservesNil(t *testing.T) {
	t.Parallel()

	if err := databaseContextFailure(context.Background(), "operation", nil); err != nil {
		t.Fatalf("databaseContextFailure(nil) error = %v", err)
	}
}

func TestTransactionalApplyStopsAtEveryPersistenceBoundary(t *testing.T) {
	t.Parallel()

	fault := errors.New("injected persistence fault")
	tests := []struct {
		name  string
		setup func(*MockConn, migrations.Migration)
	}{
		{
			name: "begin",
			setup: func(mock *MockConn, _ migrations.Migration) {
				mock.ExpectBegin().WillReturnError(fault)
			},
		},
		{
			name: "statement timeout",
			setup: func(mock *MockConn, _ migrations.Migration) {
				mock.ExpectBegin()
				mock.ExpectExec("set_config").WillReturnError(fault)
				mock.ExpectRollback()
			},
		},
		{
			name: "dirty ledger insert",
			setup: func(mock *MockConn, _ migrations.Migration) {
				mock.ExpectBegin()
				mock.ExpectExec("set_config").WillReturnResult(MockResult("SELECT", 1))
				mock.ExpectExec("INSERT INTO public.migrations").WillReturnError(fault)
				mock.ExpectRollback()
			},
		},
		{
			name: "migration statement",
			setup: func(mock *MockConn, migration migrations.Migration) {
				mock.ExpectBegin()
				mock.ExpectExec("set_config").WillReturnResult(MockResult("SELECT", 1))
				mock.ExpectExec("INSERT INTO public.migrations").WillReturnResult(MockResult("SELECT", 1))
				mock.ExpectExec(regexp.QuoteMeta(migration.UpSQL())).WillReturnError(fault)
				mock.ExpectRollback()
			},
		},
		{
			name: "clean ledger update",
			setup: func(mock *MockConn, migration migrations.Migration) {
				mock.ExpectBegin()
				mock.ExpectExec("set_config").WillReturnResult(MockResult("SELECT", 1))
				mock.ExpectExec("INSERT INTO public.migrations").WillReturnResult(MockResult("SELECT", 1))
				mock.ExpectExec(regexp.QuoteMeta(migration.UpSQL())).WillReturnResult(MockResult("SELECT", 0))
				mock.ExpectExec("UPDATE public.migrations").WillReturnError(fault)
				mock.ExpectRollback()
			},
		},
		{
			name: "commit",
			setup: func(mock *MockConn, migration migrations.Migration) {
				mock.ExpectBegin()
				mock.ExpectExec("set_config").WillReturnResult(MockResult("SELECT", 1))
				mock.ExpectExec("INSERT INTO public.migrations").WillReturnResult(MockResult("SELECT", 1))
				mock.ExpectExec(regexp.QuoteMeta(migration.UpSQL())).WillReturnResult(MockResult("SELECT", 0))
				mock.ExpectExec("UPDATE public.migrations").WillReturnResult(MockResult("SELECT", 1))
				mock.ExpectCommit().WillReturnError(fault)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			session, mock := faultSession(t, 100*time.Millisecond)
			migration := faultMigration(t, migrations.TransactionModeDefault)
			test.setup(mock, migration)

			if _, err := session.Apply(context.Background(), migration); err == nil {
				t.Fatal("Apply() error = nil, want injected failure")
			}
			assertFaultExpectations(t, mock)
		})
	}
}

func TestLedgerMutationHelpersFailClosed(t *testing.T) {
	t.Parallel()

	fault := errors.New("injected persistence fault")
	migration := faultMigration(t, migrations.TransactionModeDefault)
	now := time.Now().UTC()

	t.Run("insert", func(t *testing.T) {
		_, mock := faultDatabase(t)
		mock.ExpectExec("INSERT INTO public.migrations").WillReturnError(fault)
		if err := insertDirty(context.Background(), mock, migration, now, ""); !errors.Is(err, fault) {
			t.Fatalf("insertDirty() error = %v", err)
		}
		assertFaultExpectations(t, mock)
	})

	for _, test := range []struct {
		name   string
		result pgconn.CommandTag
		err    error
	}{
		{name: "update", err: fault},
		{name: "conflict", result: MockResult("UPDATE", 0)},
		{name: "duplicate", result: MockResult("UPDATE", 2)},
	} {
		t.Run("complete "+test.name, func(t *testing.T) {
			_, mock := faultDatabase(t)
			expectation := mock.ExpectExec("UPDATE public.migrations")
			if test.err != nil {
				expectation.WillReturnError(test.err)
			} else {
				expectation.WillReturnResult(test.result)
			}
			if err := markClean(context.Background(), mock, migration, now, time.Millisecond, ""); err == nil {
				t.Fatal("markClean() error = nil, want failure")
			}
			assertFaultExpectations(t, mock)
		})
	}

	for _, test := range []struct {
		name string
		rows *MockRows
		err  error
	}{
		{name: "missing", rows: NewMockRows([]string{"finished_at", "execution_time_ms"})},
		{name: "query", err: fault},
		{name: "malformed", rows: NewMockRows([]string{"finished_at", "execution_time_ms"}).AddRow("bad-time", 1)},
	} {
		t.Run("delete "+test.name, func(t *testing.T) {
			_, mock := faultDatabase(t)
			expectation := mock.ExpectQuery("DELETE FROM public.migrations")
			if test.err != nil {
				expectation.WillReturnError(test.err)
			} else {
				expectation.WillReturnRows(test.rows)
			}
			if _, err := deleteRecord(context.Background(), mock, migration, ""); err == nil {
				t.Fatal("deleteRecord() error = nil, want failure")
			}
			assertFaultExpectations(t, mock)
		})
	}
}

func TestNoTransactionRollbackLeavesRecoverableDirtyRecordOnFailure(t *testing.T) {
	t.Parallel()

	fault := errors.New("injected rollback fault")
	session, mock := faultSession(t, 0)
	migration := faultMigration(t, migrations.TransactionModeNone)
	appliedAt := time.Now().UTC()
	mock.ExpectQuery("UPDATE public.migrations").
		WillReturnRows(NewMockRows([]string{"started_at", "execution_time_ms"}).AddRow(appliedAt, 12))
	mock.ExpectExec(regexp.QuoteMeta(migration.DownSQL())).WillReturnError(fault)

	if _, err := session.Rollback(context.Background(), migration); !errors.Is(err, migrations.ErrExecutionFailed) || errors.Is(err, fault) {
		t.Fatalf("Rollback() error = %v, want redacted execution failure", err)
	}
	assertFaultExpectations(t, mock)
}

func TestBackendAndLockFailuresAreExplicit(t *testing.T) {
	t.Parallel()

	fault := errors.New("injected backend fault")
	var nilBackend *Backend
	if _, err := nilBackend.Acquire(context.Background()); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil Acquire() error = %v", err)
	}

	database, mock := faultDatabase(t)
	backend, err := newBackend(database, WithLockTimeout(time.Second))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	prepareSession, prepareMock := faultSession(t, 0)
	prepareMock.ExpectQuery("pg_catalog.pg_class").WithArgs("migrations").
		WillReturnRows(NewMockRows([]string{"relkind"}))
	prepareMock.ExpectExec("CREATE TABLE IF NOT EXISTS public.migrations").WillReturnError(fault)
	if err := prepareSession.Prepare(context.Background()); !errors.Is(err, fault) {
		t.Fatalf("Prepare() error = %v, want injected fault", err)
	}
	assertFaultExpectations(t, prepareMock)
	mock.ExpectQuery("pg_try_advisory_lock").WillReturnError(fault)
	mock.ExpectClose()
	if _, err := backend.Acquire(context.Background()); !errors.Is(err, fault) {
		t.Fatalf("Acquire() error = %v, want injected fault", err)
	}
	if database.Discarded != 1 || database.Released != 0 {
		t.Fatalf("failed lock query discarded=%d released=%d, want one discard", database.Discarded, database.Released)
	}
	assertFaultExpectations(t, mock)

	closedBackend, err := New(closedPool(t))
	if err != nil {
		t.Fatalf("New(closed) error = %v", err)
	}
	if _, err := closedBackend.Acquire(context.Background()); err == nil {
		t.Fatal("Acquire(closed) error = nil")
	}
}

func TestLockQueryCancellationReturnsContextError(t *testing.T) {
	t.Parallel()

	database, mock := faultDatabase(t)
	backend, err := newBackend(database, WithLockTimeout(time.Millisecond))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mock.ExpectQuery("pg_try_advisory_lock").
		WillDelayFor(50 * time.Millisecond).
		WillReturnRows(NewMockRows([]string{"acquired"}).AddRow(true))
	if _, err := backend.Acquire(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire() error = %v, want context deadline", err)
	}
	assertFaultExpectations(t, mock)
}

func TestLockRetryWaitHonorsCancellation(t *testing.T) {
	t.Parallel()

	database, mock := faultDatabase(t)
	backend, err := newBackend(database, WithLockRetryInterval(time.Second))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mock.ExpectQuery("pg_try_advisory_lock").
		WillReturnRows(NewMockRows([]string{"acquired"}).AddRow(false))
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	if _, err := backend.Acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire() error = %v, want context deadline", err)
	}
	assertFaultExpectations(t, mock)
}

func TestStatementTimeoutResetReportsFailure(t *testing.T) {
	t.Parallel()

	fault := errors.New("reset failed")
	session, mock := faultSession(t, time.Second)
	mock.ExpectExec("RESET statement_timeout").WillReturnError(fault)
	if err := session.resetSessionStatementTimeout(context.Background()); !errors.Is(err, fault) {
		t.Fatalf("resetSessionStatementTimeout() error = %v, want reset failure", err)
	}
	assertFaultExpectations(t, mock)
}

func TestSessionReleaseDetectsLostOrRepeatedOwnership(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		rows     *MockRows
		queryErr error
		target   error
	}{
		{name: "query", queryErr: errors.New("unlock failed")},
		{name: "not held", rows: NewMockRows([]string{"unlocked"}).AddRow(false), target: ErrLockNotHeld},
		{name: "success", rows: NewMockRows([]string{"unlocked"}).AddRow(true), target: ErrSessionReleased},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, mock := faultSession(t, 0)
			expectation := mock.ExpectQuery("pg_advisory_unlock")
			if test.queryErr != nil {
				expectation.WillReturnError(test.queryErr)
			} else {
				expectation.WillReturnRows(test.rows)
			}
			err := session.Release(context.Background())
			if test.name == "query" && !errors.Is(err, test.queryErr) {
				t.Fatalf("Release() error = %v", err)
			}
			if test.name == "not held" && !errors.Is(err, test.target) {
				t.Fatalf("Release() error = %v, want %v", err, test.target)
			}
			if test.name == "success" {
				if err != nil {
					t.Fatalf("Release() error = %v", err)
				}
				if err := session.Release(context.Background()); !errors.Is(err, test.target) {
					t.Fatalf("second Release() error = %v, want %v", err, test.target)
				}
			}
			assertFaultExpectations(t, mock)
		})
	}
}

func TestSchemaInspectionFailuresAndSnapshots(t *testing.T) {
	t.Parallel()

	var nilBackend *Backend
	if _, err := nilBackend.Inspect(context.Background()); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil Inspect() error = %v", err)
	}
	if _, err := nilBackend.InspectObjects(context.Background()); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil InspectObjects() error = %v", err)
	}

	t.Run("objects", func(t *testing.T) {
		database, mock := faultDatabase(t)
		backend, err := newBackend(database)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		mock.ExpectQuery("SELECT object_identity, definition FROM schema_objects").
			WillReturnRows(NewMockRows([]string{"object_identity", "definition"}).
				AddRow("table:public.users", "table definition"))
		objects, err := backend.InspectObjects(context.Background())
		if err != nil || len(objects) != 1 || objects[0].Identity != "table:public.users" {
			t.Fatalf("InspectObjects() = %#v, %v", objects, err)
		}
		assertFaultExpectations(t, mock)
	})

	t.Run("fingerprint", func(t *testing.T) {
		database, mock := faultDatabase(t)
		backend, err := newBackend(database)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		mock.ExpectQuery("SELECT object_identity, definition FROM schema_objects").
			WillReturnRows(NewMockRows([]string{"object_identity", "definition"}).
				AddRow("table:public.users", "table definition"))
		fingerprint, err := backend.Inspect(context.Background())
		if err != nil || fingerprint == (migrations.Checksum{}) {
			t.Fatalf("Inspect() = %v, %v", fingerprint, err)
		}
		assertFaultExpectations(t, mock)
	})

	for _, test := range []struct {
		name string
		rows *MockRows
		err  error
	}{
		{name: "query", err: errors.New("catalog unavailable")},
		{name: "scan", rows: NewMockRows([]string{"object_identity", "definition"}).AddRow(nil, "definition")},
		{name: "iteration", rows: NewMockRows([]string{"object_identity", "definition"}).AddRow("table:x", "definition").RowError(0, errors.New("iteration failed"))},
	} {
		t.Run(test.name, func(t *testing.T) {
			database, mock := faultDatabase(t)
			backend, err := newBackend(database)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			expectation := mock.ExpectQuery("SELECT object_identity, definition FROM schema_objects")
			if test.err != nil {
				expectation.WillReturnError(test.err)
			} else {
				expectation.WillReturnRows(test.rows)
			}
			if _, err := backend.InspectObjects(context.Background()); err == nil {
				t.Fatal("InspectObjects() error = nil")
			}
			assertFaultExpectations(t, mock)
		})
	}
}

func TestFingerprintRejectsAmbiguousSchemaObjects(t *testing.T) {
	t.Parallel()

	for _, objects := range [][]SchemaObject{
		{{Identity: "", Definition: "definition"}},
		{{Identity: "table:x", Definition: ""}},
		{{Identity: "table:x", Definition: "one"}, {Identity: "table:x", Definition: "two"}},
	} {
		if _, err := Fingerprint(objects); !errors.Is(err, ErrInvalidSchemaSnapshot) {
			t.Fatalf("Fingerprint(%#v) error = %v", objects, err)
		}
	}
}

func TestFingerprintSortsByIdentityBeforeDefinition(t *testing.T) {
	t.Parallel()

	fingerprint, err := Fingerprint([]SchemaObject{
		{Identity: "z", Definition: "a"},
		{Identity: "a", Definition: "z"},
	})
	if err != nil {
		t.Fatalf("Fingerprint() error = %v", err)
	}
	expected := migrations.ChecksumData([]byte(
		"go-migrations/postgres-schema/v1\n" +
			"identity:1:a\n" +
			"definition:1:z\n" +
			"identity:1:z\n" +
			"definition:1:a\n",
	))
	if fingerprint != expected {
		t.Fatalf("Fingerprint() = %s, want identity-primary ordering %s", fingerprint, expected)
	}
}

func TestConfigurationAndReleasedSessionGuards(t *testing.T) {
	t.Parallel()

	database, _ := faultDatabase(t)
	if _, err := newBackend(database, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("New(nil option) error = %v", err)
	}
	if _, err := newBackend(database, WithLockRetryInterval(0)); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("New(retry interval) error = %v", err)
	}
	if _, err := newBackend(database, WithLockRetryInterval(time.Millisecond)); err != nil {
		t.Fatalf("New(valid retry interval) error = %v", err)
	}

	released := &session{}
	migration := faultMigration(t, migrations.TransactionModeDefault)
	if err := released.Prepare(context.Background()); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("Prepare() error = %v", err)
	}
	if _, err := released.Records(context.Background()); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("Records() error = %v", err)
	}
	if _, err := released.Apply(context.Background(), migration); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("Apply() error = %v", err)
	}
	if _, err := released.Rollback(context.Background(), migration); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("Rollback() error = %v", err)
	}
	if _, err := released.Recover(context.Background(), migration, migrations.RecoveryMarkApplied); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("Recover() error = %v", err)
	}
	fingerprint := migrations.ChecksumData([]byte("schema"))
	baseline, err := migrations.NewBaseline(100, "baseline", fingerprint)
	if err != nil {
		t.Fatalf("NewBaseline() error = %v", err)
	}
	if _, err := released.Baseline(context.Background(), baseline); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("Baseline() error = %v", err)
	}

	guardedReleased := &session{gate: newOperationGate()}
	if err := guardedReleased.Prepare(context.Background()); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("guarded Prepare() error = %v", err)
	}
	if _, err := guardedReleased.Records(context.Background()); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("guarded Records() error = %v", err)
	}
	if _, err := guardedReleased.Apply(context.Background(), migration); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("guarded Apply() error = %v", err)
	}
	if _, err := guardedReleased.Rollback(context.Background(), migration); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("guarded Rollback() error = %v", err)
	}
	if _, err := guardedReleased.Recover(context.Background(), migration, migrations.RecoveryMarkApplied); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("guarded Recover() error = %v", err)
	}
	if _, err := guardedReleased.Baseline(context.Background(), baseline); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("guarded Baseline() error = %v", err)
	}
}

func TestRetainedDatabaseResultsEnforceTextAndObjectBounds(t *testing.T) {
	t.Parallel()

	t.Run("ledger text", func(t *testing.T) {
		session, mock := faultSession(t, 0)
		migration := faultMigration(t, migrations.TransactionModeDefault)
		now := time.Now().UTC()
		mock.ExpectQuery("SELECT (.+) FROM public.migrations").WillReturnRows(
			NewMockRows([]string{"kind", "version", "name", "checksum", "started_at", "finished_at", "execution_time_ms", "dirty"}).
				AddRow("migration", 1, strings.Repeat("x", MaxLedgerBytes+1), migration.Checksum().String(), now, now, 1, false),
		)
		if _, err := session.Records(context.Background()); !errors.Is(err, ErrResourceLimit) {
			t.Fatalf("Records(oversized text) error = %v, want ErrResourceLimit", err)
		}
		assertFaultExpectations(t, mock)
	})

	t.Run("fingerprint object count", func(t *testing.T) {
		if _, err := Fingerprint(make([]SchemaObject, MaxSchemaObjects+1)); !errors.Is(err, ErrResourceLimit) {
			t.Fatalf("Fingerprint(oversized count) error = %v, want ErrResourceLimit", err)
		}
	})

	t.Run("catalog object text", func(t *testing.T) {
		database, mock := faultDatabase(t)
		backend, err := newBackend(database)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		mock.ExpectQuery("SELECT object_identity, definition FROM schema_objects").WillReturnRows(
			NewMockRows([]string{"object_identity", "definition"}).
				AddRow(strings.Repeat("x", MaxSchemaObjectIdentityBytes+1), "definition"),
		)
		if _, err := backend.InspectObjects(context.Background()); !errors.Is(err, ErrResourceLimit) {
			t.Fatalf("InspectObjects(oversized text) error = %v, want ErrResourceLimit", err)
		}
		assertFaultExpectations(t, mock)
	})
}

func TestSessionRecordsCoversSuccessAndDriverFailures(t *testing.T) {
	t.Parallel()

	migration := faultMigration(t, migrations.TransactionModeDefault)
	appliedAt := time.Now().UTC()
	t.Run("success", func(t *testing.T) {
		session, mock := faultSession(t, 0)
		mock.ExpectQuery("SELECT (.+) FROM public.migrations").WillReturnRows(
			NewMockRows([]string{"kind", "version", "name", "checksum", "started_at", "finished_at", "execution_time_ms", "dirty"}).
				AddRow("baseline", 100, "baseline", migration.Checksum().String(), appliedAt, appliedAt, 0, false).
				AddRow("migration", 101, "migration", migration.Checksum().String(), appliedAt, appliedAt, 1, false),
		)
		records, err := session.Records(context.Background())
		if err != nil || len(records) != 2 || records[0].Kind() != migrations.RecordKindBaseline {
			t.Fatalf("Records() = %#v, %v", records, err)
		}
		assertFaultExpectations(t, mock)
	})

	for _, test := range []struct {
		name string
		rows *MockRows
		err  error
	}{
		{name: "query", err: errors.New("query failed")},
		{name: "scan", rows: NewMockRows([]string{"kind"}).AddRow("migration")},
		{name: "iteration", rows: NewMockRows([]string{"kind", "version", "name", "checksum", "started_at", "finished_at", "execution_time_ms", "dirty"}).AddRow("migration", 1, "migration", migration.Checksum().String(), appliedAt, appliedAt, 1, false).RowError(0, errors.New("rows failed"))},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, mock := faultSession(t, 0)
			expectation := mock.ExpectQuery("SELECT (.+) FROM public.migrations")
			if test.err != nil {
				expectation.WillReturnError(test.err)
			} else {
				expectation.WillReturnRows(test.rows)
			}
			if _, err := session.Records(context.Background()); err == nil {
				t.Fatal("Records() error = nil")
			}
			assertFaultExpectations(t, mock)
		})
	}
}

func TestRecoveryPersistenceOutcomes(t *testing.T) {
	t.Parallel()

	migration := faultMigration(t, migrations.TransactionModeNone)
	now := time.Now().UTC()
	tests := []struct {
		name         string
		action       migrations.RecoveryAction
		rows         *MockRows
		err          error
		target       error
		wantDuration time.Duration
	}{
		{name: "applied missing", action: migrations.RecoveryMarkApplied, rows: NewMockRows([]string{"execution_time_ms"}), target: migrations.ErrNoDirtyMigration},
		{name: "applied query", action: migrations.RecoveryMarkApplied, err: errors.New("update failed")},
		{name: "applied future start", action: migrations.RecoveryMarkApplied, rows: NewMockRows([]string{"execution_time_ms"}).AddRow(int64(0))},
		{name: "applied malformed duration", action: migrations.RecoveryMarkApplied, rows: NewMockRows([]string{"execution_time_ms"}).AddRow(int64(-1)), target: migrations.ErrInvalidRecord},
		{name: "rolled back missing", action: migrations.RecoveryMarkRolledBack, rows: NewMockRows([]string{"started_at", "execution_time_ms"}), target: migrations.ErrNoDirtyMigration},
		{name: "rolled back query", action: migrations.RecoveryMarkRolledBack, err: errors.New("delete failed")},
		{name: "rolled back oversized duration", action: migrations.RecoveryMarkRolledBack, rows: NewMockRows([]string{"started_at", "execution_time_ms"}).AddRow(now, math.MaxInt64/int64(time.Millisecond)+1), target: migrations.ErrInvalidRecord},
		{name: "rolled back success", action: migrations.RecoveryMarkRolledBack, rows: NewMockRows([]string{"started_at", "execution_time_ms"}).AddRow(now, 12), wantDuration: 12 * time.Millisecond},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session, mock := faultSession(t, 0)
			query := "UPDATE public.migrations"
			if test.action == migrations.RecoveryMarkRolledBack {
				query = "DELETE FROM public.migrations (.+) execution_time_ms BETWEEN 0 AND \\$3"
			}
			expectation := mock.ExpectQuery(query)
			if test.action == migrations.RecoveryMarkRolledBack {
				expectation.WithArgs(
					migrationLedgerVersion(migration),
					migration.Checksum().String(),
					maximumDurationMilliseconds,
				)
			}
			if test.err != nil {
				expectation.WillReturnError(test.err)
			} else {
				expectation.WillReturnRows(test.rows)
			}
			record, err := session.Recover(context.Background(), migration, test.action)
			if test.err != nil || test.target != nil {
				if err == nil {
					t.Fatal("Recover() error = nil")
				}
				if test.target != nil && !errors.Is(err, test.target) {
					t.Fatalf("Recover() error = %v, want %v", err, test.target)
				}
			} else if err != nil || record.Version() != migration.Version() {
				t.Fatalf("Recover() = %#v, %v", record, err)
			}
			if record.Duration() != test.wantDuration {
				t.Fatalf("Recover() duration = %v, want %v", record.Duration(), test.wantDuration)
			}
			assertFaultExpectations(t, mock)
		})
	}

	session, _ := faultSession(t, 0)
	if _, err := session.Recover(context.Background(), migration, 99); !errors.Is(err, migrations.ErrInvalidRecovery) {
		t.Fatalf("Recover(invalid) error = %v", err)
	}
}

func TestTransactionalRollbackStopsAtEveryPersistenceBoundary(t *testing.T) {
	t.Parallel()

	fault := errors.New("injected rollback boundary fault")
	migration := faultMigration(t, migrations.TransactionModeDefault)
	appliedAt := time.Now().UTC()
	tests := []struct {
		name   string
		setup  func(*MockConn)
		target error
	}{
		{name: "begin", setup: func(mock *MockConn) { mock.ExpectBegin().WillReturnError(fault) }},
		{name: "timeout", setup: func(mock *MockConn) {
			mock.ExpectBegin()
			mock.ExpectExec("set_config").WillReturnError(fault)
			mock.ExpectRollback()
		}},
		{name: "statement", setup: func(mock *MockConn) {
			mock.ExpectBegin()
			mock.ExpectExec("set_config").WillReturnResult(MockResult("SELECT", 1))
			mock.ExpectExec(regexp.QuoteMeta(migration.DownSQL())).WillReturnError(fault)
			mock.ExpectRollback()
		}},
		{name: "ledger delete", setup: func(mock *MockConn) {
			mock.ExpectBegin()
			mock.ExpectExec("set_config").WillReturnResult(MockResult("SELECT", 1))
			mock.ExpectExec(regexp.QuoteMeta(migration.DownSQL())).WillReturnResult(MockResult("SELECT", 0))
			mock.ExpectQuery("DELETE FROM public.migrations").WillReturnError(fault)
			mock.ExpectRollback()
		}},
		{name: "invalid duration", target: migrations.ErrInvalidRecord, setup: func(mock *MockConn) {
			mock.ExpectBegin()
			mock.ExpectExec("set_config").WillReturnResult(MockResult("SELECT", 1))
			mock.ExpectExec(regexp.QuoteMeta(migration.DownSQL())).WillReturnResult(MockResult("SELECT", 0))
			mock.ExpectQuery("DELETE FROM public.migrations").WillReturnRows(
				NewMockRows([]string{"finished_at", "execution_time_ms"}).AddRow(appliedAt, math.MaxInt64/int64(time.Millisecond)+1),
			)
			mock.ExpectRollback()
		}},
		{name: "commit", setup: func(mock *MockConn) {
			mock.ExpectBegin()
			mock.ExpectExec("set_config").WillReturnResult(MockResult("SELECT", 1))
			mock.ExpectExec(regexp.QuoteMeta(migration.DownSQL())).WillReturnResult(MockResult("SELECT", 0))
			mock.ExpectQuery("DELETE FROM public.migrations").WillReturnRows(
				NewMockRows([]string{"finished_at", "execution_time_ms"}).AddRow(appliedAt, 1),
			)
			mock.ExpectCommit().WillReturnError(fault)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session, mock := faultSession(t, time.Second)
			test.setup(mock)
			if _, err := session.Rollback(context.Background(), migration); err == nil {
				t.Fatal("Rollback() error = nil")
			} else if test.target != nil && !errors.Is(err, test.target) {
				t.Fatalf("Rollback() error = %v, want %v", err, test.target)
			}
			assertFaultExpectations(t, mock)
		})
	}
}

func TestNoTransactionApplyPersistenceOutcomes(t *testing.T) {
	t.Parallel()

	migration := faultMigration(t, migrations.TransactionModeNone)
	fault := errors.New("injected no-transaction fault")

	t.Run("timeout setup", func(t *testing.T) {
		session, mock := faultSession(t, time.Second)
		mock.ExpectExec("set_config").WillReturnError(fault)
		if _, err := session.Apply(context.Background(), migration); !errors.Is(err, ErrDatabaseOperationFailed) || !errors.Is(err, fault) {
			t.Fatalf("Apply() error = %v, want redacted database failure", err)
		}
		assertFaultExpectations(t, mock)
	})

	t.Run("dirty insert", func(t *testing.T) {
		session, mock := faultSession(t, 0)
		mock.ExpectExec("INSERT INTO public.migrations").WillReturnError(fault)
		if _, err := session.Apply(context.Background(), migration); !errors.Is(err, ErrDatabaseOperationFailed) || !errors.Is(err, fault) {
			t.Fatalf("Apply() error = %v, want redacted database failure", err)
		}
		assertFaultExpectations(t, mock)
	})

	t.Run("clean update", func(t *testing.T) {
		session, mock := faultSession(t, 0)
		mock.ExpectExec("INSERT INTO public.migrations").WillReturnResult(MockResult("SELECT", 1))
		mock.ExpectExec(regexp.QuoteMeta(migration.UpSQL())).WillReturnResult(MockResult("SELECT", 0))
		mock.ExpectExec("UPDATE public.migrations").WillReturnError(fault)
		if _, err := session.Apply(context.Background(), migration); !errors.Is(err, fault) {
			t.Fatalf("Apply() error = %v", err)
		}
		assertFaultExpectations(t, mock)
	})

	t.Run("success", func(t *testing.T) {
		session, mock := faultSession(t, 0)
		mock.ExpectExec("INSERT INTO public.migrations").WillReturnResult(MockResult("SELECT", 1))
		mock.ExpectExec(regexp.QuoteMeta(migration.UpSQL())).WillReturnResult(MockResult("SELECT", 0))
		mock.ExpectExec("UPDATE public.migrations").WillReturnResult(MockResult("SELECT", 1))
		record, err := session.Apply(context.Background(), migration)
		if err != nil || record.Version() != migration.Version() {
			t.Fatalf("Apply() = %#v, %v", record, err)
		}
		assertFaultExpectations(t, mock)
	})

	t.Run("timeout reset", func(t *testing.T) {
		session, mock := faultSession(t, time.Second)
		mock.ExpectExec("set_config").WillReturnResult(MockResult("SELECT", 1))
		mock.ExpectExec("INSERT INTO public.migrations").WillReturnResult(MockResult("SELECT", 1))
		mock.ExpectExec(regexp.QuoteMeta(migration.UpSQL())).WillReturnError(fault)
		mock.ExpectExec("RESET statement_timeout").WillReturnError(errors.New("reset failed"))
		if _, err := session.Apply(context.Background(), migration); !errors.Is(err, migrations.ErrExecutionFailed) ||
			errors.Is(err, fault) ||
			!errors.Is(err, ErrDatabaseOperationFailed) {
			t.Fatalf("Apply() error = %v, want redacted execution and reset failures", err)
		}
		assertFaultExpectations(t, mock)
	})
}

func TestNoTransactionRollbackPersistenceOutcomes(t *testing.T) {
	t.Parallel()

	migration := faultMigration(t, migrations.TransactionModeNone)
	fault := errors.New("injected no-transaction rollback fault")
	appliedAt := time.Now().UTC()
	tests := []struct {
		name   string
		setup  func(*MockConn)
		target error
		ok     bool
	}{
		{name: "timeout", setup: func(mock *MockConn) { mock.ExpectExec("set_config").WillReturnError(fault) }},
		{name: "missing", setup: func(mock *MockConn) {
			mock.ExpectQuery("UPDATE public.migrations").WillReturnRows(NewMockRows([]string{"started_at", "execution_time_ms"}))
		}},
		{name: "mark dirty", setup: func(mock *MockConn) {
			mock.ExpectQuery("UPDATE public.migrations").WillReturnError(fault)
		}},
		{name: "invalid duration", target: migrations.ErrInvalidRecord, setup: func(mock *MockConn) {
			mock.ExpectQuery("UPDATE public.migrations").WillReturnRows(NewMockRows([]string{"started_at", "execution_time_ms"}).AddRow(appliedAt, math.MaxInt64/int64(time.Millisecond)+1))
		}},
		{name: "delete", setup: func(mock *MockConn) {
			mock.ExpectQuery("UPDATE public.migrations").WillReturnRows(NewMockRows([]string{"started_at", "execution_time_ms"}).AddRow(appliedAt, 1))
			mock.ExpectExec(regexp.QuoteMeta(migration.DownSQL())).WillReturnResult(MockResult("SELECT", 0))
			mock.ExpectExec("DELETE FROM public.migrations").WillReturnError(fault)
		}},
		{name: "conflict", setup: func(mock *MockConn) {
			mock.ExpectQuery("UPDATE public.migrations").WillReturnRows(NewMockRows([]string{"started_at", "execution_time_ms"}).AddRow(appliedAt, 1))
			mock.ExpectExec(regexp.QuoteMeta(migration.DownSQL())).WillReturnResult(MockResult("SELECT", 0))
			mock.ExpectExec("DELETE FROM public.migrations").WillReturnResult(MockResult("SELECT", 0))
		}},
		{name: "success", ok: true, setup: func(mock *MockConn) {
			mock.ExpectQuery("UPDATE public.migrations").WillReturnRows(NewMockRows([]string{"started_at", "execution_time_ms"}).AddRow(appliedAt, 1))
			mock.ExpectExec(regexp.QuoteMeta(migration.DownSQL())).WillReturnResult(MockResult("SELECT", 0))
			mock.ExpectExec("DELETE FROM public.migrations").WillReturnResult(MockResult("SELECT", 1))
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			timeout := time.Duration(0)
			if test.name == "timeout" {
				timeout = time.Second
			}
			session, mock := faultSession(t, timeout)
			test.setup(mock)
			record, err := session.Rollback(context.Background(), migration)
			if test.ok {
				if err != nil || record.Version() != migration.Version() {
					t.Fatalf("Rollback() = %#v, %v", record, err)
				}
				if record.Duration() != time.Millisecond {
					t.Fatalf("Rollback() duration = %v, want 1ms", record.Duration())
				}
			} else if err == nil {
				t.Fatal("Rollback() error = nil")
			} else if test.target != nil && !errors.Is(err, test.target) {
				t.Fatalf("Rollback() error = %v, want %v", err, test.target)
			}
			assertFaultExpectations(t, mock)
		})
	}
}

func TestSessionRejectsInvalidAndIrreversibleMigrations(t *testing.T) {
	t.Parallel()

	session, _ := faultSession(t, 0)
	if _, err := session.Apply(context.Background(), migrations.Migration{}); err == nil {
		t.Fatal("Apply(invalid) error = nil")
	}
	if _, err := session.Rollback(context.Background(), migrations.Migration{}); err == nil {
		t.Fatal("Rollback(invalid) error = nil")
	}

	irreversible, err := migrations.NewMigration(1, "irreversible", migrations.TransactionModeDefault, "SELECT 1;", "")
	if err != nil {
		t.Fatalf("NewMigration() error = %v", err)
	}
	if _, err := session.Rollback(context.Background(), irreversible); !errors.Is(err, migrations.ErrIrreversible) {
		t.Fatalf("Rollback(irreversible) error = %v", err)
	}
}

func TestDecodeRecordRejectsMalformedPersistedValues(t *testing.T) {
	t.Parallel()

	checksum := migrations.ChecksumData([]byte("migration")).String()
	now := time.Now().UTC()
	for _, test := range []struct {
		name       string
		version    int64
		recordName string
		finishedAt time.Time
		durationMS int64
	}{
		{name: "zero version", recordName: "valid", finishedAt: now},
		{name: "negative version", version: -1, recordName: "valid", finishedAt: now},
		{name: "negative duration", version: 1, recordName: "valid", finishedAt: now, durationMS: -1},
		{name: "oversized duration", version: 1, recordName: "valid", finishedAt: now, durationMS: math.MaxInt64/int64(time.Millisecond) + 1},
		{name: "invalid name", version: 1, recordName: "Not Valid", finishedAt: now},
		{name: "zero time", version: 1, recordName: "valid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := decodeRecord("migration", test.version, test.recordName, checksum, test.finishedAt, test.durationMS, false); !errors.Is(err, migrations.ErrInvalidRecord) {
				t.Fatalf("decodeRecord() error = %v", err)
			}
		})
	}

	maximumDurationMS := int64(math.MaxInt64 / int64(time.Millisecond))
	for name, durationMS := range map[string]int64{
		"zero duration":    0,
		"maximum duration": maximumDurationMS,
	} {
		t.Run(name, func(t *testing.T) {
			record, err := decodeRecord("migration", 1, "valid", checksum, now, durationMS, false)
			if err != nil {
				t.Fatalf("decodeRecord() error = %v", err)
			}
			if record.Duration() != time.Duration(durationMS)*time.Millisecond {
				t.Fatalf("decodeRecord() duration = %v, want %v", record.Duration(), time.Duration(durationMS)*time.Millisecond)
			}
		})
	}
}

func TestReleaseRejectsEachInvalidSessionState(t *testing.T) {
	t.Parallel()

	if err := (&session{}).Release(context.Background()); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("Release(nil connection) error = %v, want ErrSessionReleased", err)
	}
	released, _ := faultSession(t, 0)
	released.released = true
	if err := released.Release(context.Background()); !errors.Is(err, ErrSessionReleased) {
		t.Fatalf("Release(released) error = %v, want ErrSessionReleased", err)
	}
}

func TestBaselineStopsAtEveryPersistenceBoundary(t *testing.T) {
	t.Parallel()

	objects := []SchemaObject{{Identity: "table:public.users", Definition: "table definition"}}
	fingerprint, err := Fingerprint(objects)
	if err != nil {
		t.Fatalf("Fingerprint() error = %v", err)
	}
	baseline, err := migrations.NewBaseline(100, "baseline", fingerprint)
	if err != nil {
		t.Fatalf("NewBaseline() error = %v", err)
	}
	fault := errors.New("injected baseline fault")
	tests := []struct {
		name  string
		setup func(*MockConn)
	}{
		{name: "begin", setup: func(mock *MockConn) { mock.ExpectBegin().WillReturnError(fault) }},
		{name: "inspect", setup: func(mock *MockConn) {
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT object_identity, definition FROM schema_objects").WillReturnError(fault)
			mock.ExpectRollback()
		}},
		{name: "drift", setup: func(mock *MockConn) {
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT object_identity, definition FROM schema_objects").WillReturnRows(
				NewMockRows([]string{"object_identity", "definition"}).AddRow("table:public.other", "other definition"),
			)
			mock.ExpectRollback()
		}},
		{name: "insert", setup: func(mock *MockConn) {
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT object_identity, definition FROM schema_objects").WillReturnRows(
				NewMockRows([]string{"object_identity", "definition"}).AddRow(objects[0].Identity, objects[0].Definition),
			)
			mock.ExpectExec("INSERT INTO public.migrations").WillReturnError(fault)
			mock.ExpectRollback()
		}},
		{name: "commit", setup: func(mock *MockConn) {
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT object_identity, definition FROM schema_objects").WillReturnRows(
				NewMockRows([]string{"object_identity", "definition"}).AddRow(objects[0].Identity, objects[0].Definition),
			)
			mock.ExpectExec("INSERT INTO public.migrations").WillReturnResult(MockResult("SELECT", 1))
			mock.ExpectCommit().WillReturnError(fault)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session, mock := faultSession(t, 0)
			test.setup(mock)
			if _, err := session.Baseline(context.Background(), baseline); err == nil {
				t.Fatal("Baseline() error = nil")
			}
			assertFaultExpectations(t, mock)
		})
	}
}

func TestSchemaInspectionRejectsClosedDatabase(t *testing.T) {
	t.Parallel()

	backend, err := New(closedPool(t))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := backend.Inspect(context.Background()); err == nil {
		t.Fatal("Inspect(closed) error = nil")
	}
	if _, err := backend.InspectObjects(context.Background()); err == nil {
		t.Fatal("InspectObjects(closed) error = nil")
	}
}

func faultSession(t *testing.T, timeout time.Duration) (*session, *MockConn) {
	t.Helper()

	database, mock := faultDatabase(t)

	return &session{
		connection:       &mockConnection{MockConn: mock, pool: database},
		statementTimeout: timeout,
		gate:             newOperationGate(),
	}, mock
}

func faultDatabase(t *testing.T) (*MockPool, *MockConn) {
	t.Helper()

	mock := NewMockConn()

	return &MockPool{Conn: mock}, mock
}

// closedPool is a real pool after Close: every acquisition fails without IO.
func closedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	pool, err := pgxpool.New(context.Background(), "postgres://unused@127.0.0.1:1/unused?connect_timeout=1")
	if err != nil {
		t.Fatalf("pgxpool.New() error = %v", err)
	}
	pool.Close()

	return pool
}

func faultMigration(t *testing.T, mode migrations.TransactionMode) migrations.Migration {
	t.Helper()

	migration, err := migrations.NewMigration(
		1,
		"fault_boundary",
		mode,
		"CREATE TABLE fault_boundary (id bigint);",
		"DROP TABLE fault_boundary;",
	)
	if err != nil {
		t.Fatalf("NewMigration() error = %v", err)
	}

	return migration
}

func assertFaultExpectations(t *testing.T, mock *MockConn) {
	t.Helper()

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("database expectations: %v", err)
	}
}

func TestRecordsRejectsInfiniteCompletionTime(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"infinity", "-infinity"} {
		t.Run(value, func(t *testing.T) {
			session, mock := faultSession(t, 0)
			migration := faultMigration(t, migrations.TransactionModeDefault)
			mock.ExpectQuery("SELECT (.+) FROM public.migrations").WillReturnRows(
				NewMockRows([]string{"kind", "version", "name", "checksum", "started_at", "finished_at", "execution_time_ms", "dirty"}).
					AddRow("migration", 1, "fault_boundary", migration.Checksum().String(), time.Now().UTC(), value, 1, false),
			)
			if _, err := session.Records(context.Background()); !errors.Is(err, migrations.ErrInvalidRecord) {
				t.Fatalf("Records(%s finished_at) error = %v, want ErrInvalidRecord", value, err)
			}
			assertFaultExpectations(t, mock)
		})
	}
}
