//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	migrations "github.com/faustbrian/go-migrations/v5"
	"github.com/faustbrian/go-migrations/v5/postgres"
	"github.com/jackc/pgx/v5"
)

func TestExecuteTransactionalUpBorrowsPostgresTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db, _ := isolatedMigrationDatabase(t, ctx)
	if _, err := db.Exec(ctx, `CREATE TABLE public.borrowed_steps(value integer PRIMARY KEY);
 CREATE TABLE public.migrations(legacy integer PRIMARY KEY);
 INSERT INTO public.migrations VALUES (7)`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		finish func(pgx.Tx, context.Context) error
		last   string
		want   int
	}{
		{"rollback", pgx.Tx.Rollback, "SELECT 1;", 0},
		{"failure", pgx.Tx.Rollback, "INSERT INTO public.borrowed_steps VALUES (2);", 0},
		{"commit", pgx.Tx.Commit, "SELECT 1;", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
					t.Error(err)
				}
			}()
			if _, err := tx.Exec(ctx, `CREATE TEMP TABLE seed(value integer) ON COMMIT DROP;
 INSERT INTO seed VALUES (1);`); err != nil {
				t.Fatal(err)
			}
			up := "INSERT INTO public.borrowed_steps SELECT value FROM seed; INSERT INTO public.borrowed_steps VALUES (2); " + tc.last
			migration, err := migrations.NewMigration(9, "relocation", migrations.TransactionModeDefault, up, "")
			if err != nil {
				t.Fatal(err)
			}
			runErr := postgres.ExecuteTransactionalUp(ctx, tx, migration)
			if tc.name == "failure" {
				if !errors.Is(runErr, migrations.ErrExecutionFailed) {
					t.Fatal("failed step was not reported")
				}
			} else {
				if runErr != nil {
					t.Fatal(runErr)
				}
				if _, err := tx.Exec(ctx, "INSERT INTO public.borrowed_steps VALUES (3)"); err != nil {
					t.Fatal(err)
				}
			}
			if err := tc.finish(tx, ctx); err != nil {
				t.Fatal(err)
			}
			var count, legacy int
			if err := db.QueryRow(ctx, `SELECT (SELECT count(*) FROM public.borrowed_steps), (SELECT legacy FROM public.migrations)`).Scan(&count, &legacy); err != nil {
				t.Fatal(err)
			}
			if count != tc.want || legacy != 7 {
				t.Fatalf("rows %d, old version %d", count, legacy)
			}
			if err := postgres.ExecuteTransactionalUp(ctx, tx, migration); !errors.Is(err, migrations.ErrExecutionFailed) {
				t.Fatal("closed transaction accepted")
			}
		})
	}
}
