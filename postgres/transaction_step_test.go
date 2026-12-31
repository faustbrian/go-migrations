package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	migrations "github.com/faustbrian/go-migrations/v5"
	"github.com/faustbrian/go-migrations/v5/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Only Exec belongs to the borrowed step. Any other pgx.Tx operation panics
// through the deliberately absent implementation, including Begin and Commit.
type borrowedStepTx struct {
	pgx.Tx
	calls     int
	gotCtx    context.Context
	statement string
	arguments int
	failure   error
}

func (tx *borrowedStepTx) Exec(ctx context.Context, statement string, args ...any) (pgconn.CommandTag, error) {
	tx.calls++
	tx.gotCtx = ctx
	tx.statement = statement
	tx.arguments = len(args)
	return pgconn.CommandTag{}, tx.failure
}

func TestExecuteTransactionalUpOwnership(t *testing.T) {
	t.Parallel()
	const up = "-- unchanged bytes\r\nCREATE TABLE before_move(id int);\nALTER TABLE before_move RENAME TO after_move;\n"
	step, err := migrations.NewMigration(8, "move_history", migrations.TransactionModeDefault, up, "DROP TABLE after_move;")
	if err != nil {
		t.Fatal(err)
	}
	before := step.Checksum()
	tx := &borrowedStepTx{}
	if err := postgres.ExecuteTransactionalUp(t.Context(), tx, step); err != nil {
		t.Fatal(err)
	}
	if tx.gotCtx != t.Context() || tx.calls != 1 || tx.statement != up || tx.arguments != 0 || step.Checksum() != before {
		t.Fatal("transaction, identity, or historical SQL changed")
	}
}

func TestExecuteTransactionalUpRejectsBeforeIO(t *testing.T) {
	t.Parallel()
	step := newMigration(t, migrations.TransactionModeDefault)
	outside := newMigration(t, migrations.TransactionModeNone)
	tx := &borrowedStepTx{}
	var absent *borrowedStepTx
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		tx   pgx.Tx
		step migrations.Migration
		want error
	}{
		{"missing context", nil, tx, step, postgres.ErrInvalidConfig},
		{"nil transaction", t.Context(), nil, step, postgres.ErrInvalidConfig},
		{"absent transaction", t.Context(), absent, step, postgres.ErrInvalidConfig},
		{"uninitialized", t.Context(), tx, migrations.Migration{}, migrations.ErrInvalidVersion},
		{"external operation", t.Context(), tx, outside, migrations.ErrInvalidTransactionMode},
		{"canceled", canceled, tx, step, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := postgres.ExecuteTransactionalUp(tc.ctx, tc.tx, tc.step); !errors.Is(err, tc.want) || tx.calls != 0 {
				t.Fatal("invalid operation reached the transaction or lost its error")
			}
		})
	}
}

func TestExecuteTransactionalUpRedactsFailure(t *testing.T) {
	t.Parallel()
	step := newMigration(t, migrations.TransactionModeDefault)
	diagnostic := &pgconn.PgError{Code: "23505", Message: "private migration diagnostic"}
	for _, cause := range []error{diagnostic, errors.Join(context.Canceled, diagnostic), context.DeadlineExceeded, pgx.ErrTxClosed} {
		tx := &borrowedStepTx{failure: cause}
		err := postgres.ExecuteTransactionalUp(t.Context(), tx, step)
		var leaked *pgconn.PgError
		if tx.calls != 1 || !errors.Is(err, migrations.ErrExecutionFailed) || errors.As(err, &leaked) || strings.Contains(fmt.Sprintf("%+v %#v", err, err), diagnostic.Message) {
			t.Fatal("driver state escaped or execution retried")
		}
		for _, target := range []error{context.Canceled, context.DeadlineExceeded} {
			if errors.Is(err, target) != errors.Is(cause, target) {
				t.Fatal("lost cancellation distinction")
			}
		}
	}
}
