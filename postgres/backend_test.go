package postgres_test

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	migrations "github.com/faustbrian/go-migrations/v5"
	"github.com/faustbrian/go-migrations/v5/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSessionPrepareCreatesOnlyOwnedLedgerOnLockConnection(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	backend, err := postgres.NewMockBackend(database)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pg_try_advisory_lock($1)")).
		WithArgs(postgres.MockAnyArg()).
		WillReturnRows(postgres.NewMockRows([]string{"pg_try_advisory_lock"}).AddRow(true))
	session, err := backend.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	mock.ExpectQuery("pg_catalog.pg_class").WithArgs("migrations").
		WillReturnRows(postgres.NewMockRows([]string{"relkind"}))
	mock.ExpectExec("^" + regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS public.migrations")).
		WillReturnResult(postgres.MockResult("SELECT", 0))

	if err := session.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	assertExpectations(t, mock)
}

func TestSessionOperationTimeoutCancelsLedgerPreparation(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	backend, err := postgres.NewMockBackend(database, postgres.WithOperationTimeout(time.Millisecond))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pg_try_advisory_lock($1)")).
		WithArgs(postgres.MockAnyArg()).
		WillReturnRows(postgres.NewMockRows([]string{"pg_try_advisory_lock"}).AddRow(true))
	session, err := backend.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	mock.ExpectQuery("pg_catalog.pg_class").WithArgs("migrations").
		WillReturnRows(postgres.NewMockRows([]string{"relkind"}))
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS public.migrations")).
		WillReturnResult(postgres.MockResult("CREATE TABLE", 0)).
		WillDelayFor(time.Second)

	startedAt := time.Now()
	if err := session.Prepare(context.Background()); !errors.Is(err, postgres.ErrDatabaseOperationFailed) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Prepare() error = %v, want database failure and context deadline", err)
	}
	if elapsed := time.Since(startedAt); elapsed >= 100*time.Millisecond {
		t.Fatalf("Prepare() elapsed = %v, want bounded cancellation", elapsed)
	}
	assertExpectations(t, mock)
}

func TestBackendSessionSerializesWorkWithAdvisoryLock(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	backend, err := postgres.NewMockBackend(
		database,
		postgres.WithLockRetryInterval(time.Microsecond),
	)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pg_try_advisory_lock($1)")).
		WithArgs(publishedLockKey).
		WillReturnRows(postgres.NewMockRows([]string{"pg_try_advisory_lock"}).AddRow(false))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pg_try_advisory_lock($1)")).
		WithArgs(publishedLockKey).
		WillReturnRows(postgres.NewMockRows([]string{"pg_try_advisory_lock"}).AddRow(true))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pg_advisory_unlock($1)")).
		WithArgs(publishedLockKey).
		WillReturnRows(postgres.NewMockRows([]string{"pg_advisory_unlock"}).AddRow(true))

	session, err := backend.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	if err := session.Release(context.Background()); err != nil {
		t.Fatalf("Release() error = %v", err)
	}
	assertExpectations(t, mock)
}

func TestBackendLockTimeoutCancelsPollingWithoutAcquiring(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	backend, err := postgres.NewMockBackend(
		database,
		postgres.WithLockRetryInterval(time.Second),
		postgres.WithLockTimeout(time.Millisecond),
	)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pg_try_advisory_lock($1)")).
		WithArgs(postgres.MockAnyArg()).
		WillReturnRows(postgres.NewMockRows([]string{"pg_try_advisory_lock"}).AddRow(false))

	_, err = backend.Acquire(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire() error = %v, want context deadline", err)
	}
	assertExpectations(t, mock)
}

func TestSessionAppliesTransactionalMigrationAtomically(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	session := acquireSession(t, database, mock)
	migration := newMigration(t, migrations.TransactionModeDefault)

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config('statement_timeout', $1, true)")).
		WithArgs("300000ms").
		WillReturnResult(postgres.MockResult("SELECT", 0))
	mock.ExpectExec("INSERT INTO public.migrations.*'postgres'.*'v1'").
		WithArgs(
			int64(1),
			"migration",
			"create_users",
			migration.Checksum().String(),
			postgres.MockAnyArg(),
		).
		WillReturnResult(postgres.MockResult("SELECT", 1))
	mock.ExpectExec(regexp.QuoteMeta(migration.UpSQL())).
		WillReturnResult(postgres.MockResult("SELECT", 0))
	mock.ExpectExec("UPDATE public.migrations").
		WithArgs(postgres.MockAnyArg(), postgres.MockAnyArg(), int64(1), migration.Checksum().String()).
		WillReturnResult(postgres.MockResult("SELECT", 1))
	mock.ExpectCommit()

	record, err := session.Apply(context.Background(), migration)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if record.Version() != 1 || record.Dirty() {
		t.Fatalf("Apply() record = %#v", record)
	}
	assertExpectations(t, mock)
}

func TestSessionSetsTransactionLocalStatementTimeout(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	backend, err := postgres.NewMockBackend(database, postgres.WithStatementTimeout(250*time.Millisecond))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pg_try_advisory_lock($1)")).
		WithArgs(postgres.MockAnyArg()).
		WillReturnRows(postgres.NewMockRows([]string{"pg_try_advisory_lock"}).AddRow(true))
	session, err := backend.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	migration := newMigration(t, migrations.TransactionModeDefault)
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config('statement_timeout', $1, true)")).
		WithArgs("250ms").
		WillReturnResult(postgres.MockResult("SELECT", 0))
	mock.ExpectExec("INSERT INTO public.migrations").WillReturnResult(postgres.MockResult("SELECT", 1))
	mock.ExpectExec(regexp.QuoteMeta(migration.UpSQL())).WillReturnResult(postgres.MockResult("SELECT", 0))
	mock.ExpectExec("UPDATE public.migrations").WillReturnResult(postgres.MockResult("SELECT", 1))
	mock.ExpectCommit()

	if _, err := session.Apply(context.Background(), migration); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	assertExpectations(t, mock)
}

func TestSessionAppliesDefaultStatementTimeout(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	backend, err := postgres.NewMockBackend(database)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pg_try_advisory_lock($1)")).
		WithArgs(postgres.MockAnyArg()).
		WillReturnRows(postgres.NewMockRows([]string{"pg_try_advisory_lock"}).AddRow(true))
	session, err := backend.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	migration := newMigration(t, migrations.TransactionModeDefault)
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config('statement_timeout', $1, true)")).
		WithArgs("300000ms").
		WillReturnResult(postgres.MockResult("SELECT", 0))
	mock.ExpectExec("INSERT INTO public.migrations").WillReturnResult(postgres.MockResult("SELECT", 1))
	mock.ExpectExec(regexp.QuoteMeta(migration.UpSQL())).WillReturnResult(postgres.MockResult("SELECT", 0))
	mock.ExpectExec("UPDATE public.migrations").WillReturnResult(postgres.MockResult("SELECT", 1))
	mock.ExpectCommit()

	if _, err := session.Apply(context.Background(), migration); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	assertExpectations(t, mock)
}

func TestSessionLeavesNoTransactionMigrationDirtyAfterFailure(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	session := acquireSession(t, database, mock)
	migration := newMigration(t, migrations.TransactionModeNone)
	executionError := errors.New("index build lost connection")

	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config('statement_timeout', $1, false)")).
		WithArgs("300000ms").
		WillReturnResult(postgres.MockResult("SELECT", 0))
	mock.ExpectExec("INSERT INTO public.migrations").
		WithArgs(
			int64(1),
			"migration",
			"create_users",
			migration.Checksum().String(),
			postgres.MockAnyArg(),
		).
		WillReturnResult(postgres.MockResult("SELECT", 1))
	mock.ExpectExec(regexp.QuoteMeta(migration.UpSQL())).WillReturnError(executionError)
	mock.ExpectExec(regexp.QuoteMeta("RESET statement_timeout")).
		WillReturnResult(postgres.MockResult("SELECT", 0))

	_, err := session.Apply(context.Background(), migration)
	if !errors.Is(err, migrations.ErrExecutionFailed) || errors.Is(err, executionError) {
		t.Fatalf("Apply() error = %v, want redacted execution error", err)
	}
	if strings.Contains(err.Error(), executionError.Error()) {
		t.Fatalf("Apply() disclosed execution detail: %q", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "goose") {
		t.Fatalf("Apply() leaked adapter identity: %v", err)
	}
	assertExpectations(t, mock)
}

func TestNoTransactionStatementTimeoutRestoresDatabasePolicyAfterFailure(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	backend, err := postgres.NewMockBackend(database, postgres.WithStatementTimeout(250*time.Millisecond))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pg_try_advisory_lock($1)")).
		WithArgs(postgres.MockAnyArg()).
		WillReturnRows(postgres.NewMockRows([]string{"pg_try_advisory_lock"}).AddRow(true))
	session, err := backend.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	migration := newMigration(t, migrations.TransactionModeNone)
	executionError := errors.New("statement timeout")
	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config('statement_timeout', $1, false)")).
		WithArgs("250ms").
		WillReturnResult(postgres.MockResult("SELECT", 1))
	mock.ExpectExec("INSERT INTO public.migrations").WillReturnResult(postgres.MockResult("SELECT", 1))
	mock.ExpectExec(regexp.QuoteMeta(migration.UpSQL())).WillReturnError(executionError)
	mock.ExpectExec(regexp.QuoteMeta("RESET statement_timeout")).
		WillReturnResult(postgres.MockResult("SELECT", 1))

	_, err = session.Apply(context.Background(), migration)
	if !errors.Is(err, migrations.ErrExecutionFailed) || errors.Is(err, executionError) {
		t.Fatalf("Apply() error = %v, want redacted execution error", err)
	}
	assertExpectations(t, mock)
}

func TestSessionRollsBackTransactionalMigrationAtomically(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	session := acquireSession(t, database, mock)
	migration := newMigration(t, migrations.TransactionModeDefault)
	finishedAt := time.Unix(1_700_000_000, 0).UTC()

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config('statement_timeout', $1, true)")).
		WithArgs("300000ms").
		WillReturnResult(postgres.MockResult("SELECT", 0))
	mock.ExpectExec(regexp.QuoteMeta(migration.DownSQL())).
		WillReturnResult(postgres.MockResult("SELECT", 0))
	mock.ExpectQuery("DELETE FROM public.migrations").
		WithArgs(int64(1), migration.Checksum().String()).
		WillReturnRows(postgres.NewMockRows([]string{
			"finished_at",
			"execution_time_ms",
		}).AddRow(finishedAt, int64(12)))
	mock.ExpectCommit()

	record, err := session.Rollback(context.Background(), migration)
	if err != nil {
		t.Fatalf("Rollback() error = %v", err)
	}
	if record.Version() != 1 || record.AppliedAt() != finishedAt {
		t.Fatalf("Rollback() record = %#v", record)
	}
	if record.Duration() != 12*time.Millisecond {
		t.Fatalf("Rollback() duration = %v, want 12ms", record.Duration())
	}
	assertExpectations(t, mock)
}

func TestSessionRejectsMalformedLedgerRows(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	session := acquireSession(t, database, mock)
	mock.ExpectQuery("SELECT (.+) FROM public.migrations").WillReturnRows(
		postgres.NewMockRows([]string{
			"kind",
			"version",
			"name",
			"checksum",
			"started_at",
			"finished_at",
			"execution_time_ms",
			"dirty",
		}).AddRow(
			"migration",
			int64(1),
			"create_users",
			"not-a-checksum",
			time.Now().UTC(),
			time.Now().UTC(),
			int64(1),
			false,
		),
	)

	_, err := session.Records(context.Background())
	if !errors.Is(err, migrations.ErrInvalidRecord) {
		t.Fatalf("Records() error = %v, want ErrInvalidRecord", err)
	}
	assertExpectations(t, mock)
}

func TestSessionRejectsLedgerBeyondResourceLimits(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	session := acquireSession(t, database, mock)
	rows := postgres.NewMockRows([]string{
		"kind", "version", "name", "checksum", "started_at", "finished_at", "execution_time_ms", "dirty",
	})
	appliedAt := time.Now().UTC()
	migration := newMigration(t, migrations.TransactionModeDefault)
	for index := 1; index <= postgres.MaxLedgerRecords+1; index++ {
		rows.AddRow("migration", index, "migration", migration.Checksum().String(), appliedAt, appliedAt, 1, false)
	}
	mock.ExpectQuery("SELECT (.+) FROM public.migrations").WillReturnRows(rows)

	if _, err := session.Records(context.Background()); !errors.Is(err, postgres.ErrResourceLimit) {
		t.Fatalf("Records() error = %v, want ErrResourceLimit", err)
	}
	assertExpectations(t, mock)
}

func TestSchemaInspectionRejectsCatalogBeyondResourceLimits(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	backend, err := postgres.NewMockBackend(database)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	rows := postgres.NewMockRows([]string{"object_identity", "definition"})
	for index := 0; index <= postgres.MaxSchemaObjects; index++ {
		rows.AddRow("table:object_"+strconv.Itoa(index), "definition")
	}
	mock.ExpectQuery("SELECT object_identity, definition FROM schema_objects").WillReturnRows(rows)

	if _, err := backend.InspectObjects(context.Background()); !errors.Is(err, postgres.ErrResourceLimit) {
		t.Fatalf("InspectObjects() error = %v, want ErrResourceLimit", err)
	}
	assertExpectations(t, mock)
}

func TestFingerprintRejectsOversizedSchemaObjectBeforeCanonicalization(t *testing.T) {
	t.Parallel()

	objects := []postgres.SchemaObject{{
		Identity:   "table:public.large",
		Definition: strings.Repeat("x", postgres.MaxSchemaObjectDefinitionBytes+1),
	}}
	if _, err := postgres.Fingerprint(objects); !errors.Is(err, postgres.ErrResourceLimit) {
		t.Fatalf("Fingerprint() error = %v, want ErrResourceLimit", err)
	}
}

func TestSessionRejectsInconsistentLedgerCompletionState(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name       string
		finishedAt any
		dirty      bool
	}{
		{name: "finished dirty row", finishedAt: time.Now().UTC(), dirty: true},
		{name: "unfinished clean row", finishedAt: nil, dirty: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			database, mock := newMockDatabase(t)
			session := acquireSession(t, database, mock)
			migration := newMigration(t, migrations.TransactionModeDefault)
			mock.ExpectQuery("SELECT (.+) FROM public.migrations").WillReturnRows(
				postgres.NewMockRows([]string{
					"kind",
					"version",
					"name",
					"checksum",
					"started_at",
					"finished_at",
					"execution_time_ms",
					"dirty",
				}).AddRow(
					"migration",
					int64(1),
					"create_users",
					migration.Checksum().String(),
					time.Now().UTC(),
					test.finishedAt,
					int64(1),
					test.dirty,
				),
			)

			_, err := session.Records(context.Background())
			if !errors.Is(err, migrations.ErrInvalidRecord) {
				t.Fatalf("Records() error = %v, want ErrInvalidRecord", err)
			}
			assertExpectations(t, mock)
		})
	}
}

func TestFingerprintCanonicalizesReviewedSchemaObjects(t *testing.T) {
	t.Parallel()

	fingerprint, err := postgres.Fingerprint([]postgres.SchemaObject{
		{Identity: "table:public.users", Definition: "relkind=r persistence=p"},
		{Identity: "column:public.users.id", Definition: "bigint not null"},
	})
	if err != nil {
		t.Fatalf("Fingerprint() error = %v", err)
	}
	const expected = "sha256:bae3fe316f2f78f8e2d9a2095f08e67ac13e74965081575f1aca1c1d5bb3c04e"
	if fingerprint.String() != expected {
		t.Fatalf("Fingerprint() = %q, want %q", fingerprint, expected)
	}
}

func TestSessionRecordsBaselineOnlyAfterExactSchemaMatch(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	session := acquireSession(t, database, mock)
	objects := []postgres.SchemaObject{
		{Identity: "column:public.users.id", Definition: "bigint not null"},
		{Identity: "table:public.users", Definition: "relkind=r persistence=p"},
	}
	fingerprint, err := postgres.Fingerprint(objects)
	if err != nil {
		t.Fatalf("Fingerprint() error = %v", err)
	}
	baseline, err := migrations.NewBaseline(100, "laravel_production_v1", fingerprint)
	if err != nil {
		t.Fatalf("NewBaseline() error = %v", err)
	}
	capable, ok := session.(interface {
		Baseline(context.Context, migrations.Baseline) (migrations.Record, error)
	})
	if !ok {
		t.Fatal("PostgreSQL session does not implement baseline contract")
	}

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT object_identity, definition FROM schema_objects").
		WillReturnRows(postgres.NewMockRows([]string{"object_identity", "definition"}).
			AddRow(objects[0].Identity, objects[0].Definition).
			AddRow(objects[1].Identity, objects[1].Definition))
	mock.ExpectExec("INSERT INTO public.migrations").
		WithArgs(
			int64(100),
			"baseline",
			"laravel_production_v1",
			fingerprint.String(),
			postgres.MockAnyArg(),
		).
		WillReturnResult(postgres.MockResult("SELECT", 1))
	mock.ExpectCommit()

	record, err := capable.Baseline(context.Background(), baseline)
	if err != nil {
		t.Fatalf("Baseline() error = %v", err)
	}
	if record.Kind() != migrations.RecordKindBaseline || record.Checksum() != fingerprint {
		t.Fatalf("Baseline() record = %#v", record)
	}
	assertExpectations(t, mock)
}

func TestSessionResolvesDirtyMigrationWithoutManualLedgerEdit(t *testing.T) {
	t.Parallel()

	database, mock := newMockDatabase(t)
	session := acquireSession(t, database, mock)
	migration := newMigration(t, migrations.TransactionModeNone)
	capable, ok := session.(interface {
		Recover(context.Context, migrations.Migration, migrations.RecoveryAction) (migrations.Record, error)
	})
	if !ok {
		t.Fatal("PostgreSQL session does not implement recovery contract")
	}
	mock.ExpectQuery("UPDATE public.migrations").
		WithArgs(postgres.MockAnyArg(), int64(1), migration.Checksum().String(), int64(9223372036854)).
		WillReturnRows(postgres.NewMockRows([]string{"execution_time_ms"}).AddRow(int64(1000)))

	record, err := capable.Recover(
		context.Background(),
		migration,
		migrations.RecoveryMarkApplied,
	)
	if err != nil {
		t.Fatalf("Recover() error = %v", err)
	}
	if record.Dirty() || record.Version() != migration.Version() {
		t.Fatalf("Recover() record = %#v", record)
	}
	if record.Duration()%time.Millisecond != 0 {
		t.Fatalf("Recover() duration = %v, want persisted millisecond precision", record.Duration())
	}
	assertExpectations(t, mock)
}

func TestNewRejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()

	if _, err := postgres.New(nil); !errors.Is(err, postgres.ErrInvalidConfig) {
		t.Fatalf("New(nil) error = %v, want ErrInvalidConfig", err)
	}
	if _, err := postgres.New(unconnectedPool(t), postgres.WithLockTimeout(0)); !errors.Is(err, postgres.ErrInvalidConfig) {
		t.Fatalf("New(lock timeout) error = %v, want ErrInvalidConfig", err)
	}
	if _, err := postgres.New(unconnectedPool(t), postgres.WithStatementTimeout(0)); !errors.Is(err, postgres.ErrInvalidConfig) {
		t.Fatalf("New(statement timeout) error = %v, want ErrInvalidConfig", err)
	}
	if _, err := postgres.New(unconnectedPool(t), postgres.WithStatementTimeout(time.Nanosecond)); !errors.Is(err, postgres.ErrInvalidConfig) {
		t.Fatalf("New(sub-millisecond statement timeout) error = %v, want ErrInvalidConfig", err)
	}
	if _, err := postgres.New(unconnectedPool(t), postgres.WithStatementTimeout(time.Millisecond)); err != nil {
		t.Fatalf("New(minimum statement timeout) error = %v", err)
	}
	if _, err := postgres.New(unconnectedPool(t), postgres.WithOperationTimeout(0)); !errors.Is(err, postgres.ErrInvalidConfig) {
		t.Fatalf("New(operation timeout) error = %v, want ErrInvalidConfig", err)
	}
	if _, err := postgres.New(unconnectedPool(t), postgres.WithOperationTimeout(time.Nanosecond)); !errors.Is(err, postgres.ErrInvalidConfig) {
		t.Fatalf("New(sub-millisecond operation timeout) error = %v, want ErrInvalidConfig", err)
	}
	if _, err := postgres.New(unconnectedPool(t), postgres.WithOperationTimeout(time.Millisecond)); err != nil {
		t.Fatalf("New(minimum operation timeout) error = %v", err)
	}
}

func acquireSession(
	t *testing.T,
	database *postgres.MockPool,
	mock *postgres.MockConn,
) migrations.Session {
	t.Helper()

	backend, err := postgres.NewMockBackend(database)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT pg_try_advisory_lock($1)")).
		WithArgs(postgres.MockAnyArg()).
		WillReturnRows(postgres.NewMockRows([]string{"pg_try_advisory_lock"}).AddRow(true))

	session, err := backend.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}

	return session
}

func newMigration(t *testing.T, mode migrations.TransactionMode) migrations.Migration {
	t.Helper()

	migration, err := migrations.NewMigration(
		1,
		"create_users",
		mode,
		"CREATE TABLE users (id bigint PRIMARY KEY);",
		"DROP TABLE users;",
	)
	if err != nil {
		t.Fatalf("NewMigration() error = %v", err)
	}

	return migration
}

func newMockDatabase(t *testing.T) (*postgres.MockPool, *postgres.MockConn) {
	t.Helper()

	mock := postgres.NewMockConn()

	return &postgres.MockPool{Conn: mock}, mock
}

// unconnectedPool is a real lazily connecting pool for construction tests;
// any accidental database work fails against the closed port.
func unconnectedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	pool, err := pgxpool.New(context.Background(), "postgres://unused@127.0.0.1:1/unused?connect_timeout=1")
	if err != nil {
		t.Fatalf("pgxpool.New() error = %v", err)
	}
	t.Cleanup(pool.Close)

	return pool
}

func assertExpectations(t *testing.T, mock *postgres.MockConn) {
	t.Helper()

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("database expectations: %v", err)
	}
}

// publishedLockKey is the advisory lock key every released major has used.
// Runners from different majors must contend for the same key so that a
// consumer migration window never runs two schema owners concurrently.
const publishedLockKey = int64(0x676f6d6967726174)
