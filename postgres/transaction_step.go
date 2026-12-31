package postgres

import (
	"context"
	"reflect"

	migrations "github.com/faustbrian/go-migrations/v5"
	"github.com/jackc/pgx/v5"
)

// ExecuteTransactionalUp runs the forward SQL of one reviewed migration in
// the supplied transaction. It is for offline adoption of existing histories
// that cannot use a normal migration session. Use the runner for normal Up.
//
// The caller must supply a live, exclusively borrowed transaction and a bounded
// context. The caller verifies the exact historical step, owns all locking
// and records its history in that transaction. This function never starts,
// retries, commits or rolls back a transaction. The caller must stop on error
// and handle rollback, including a connection lost during cancellation.
//
// SQL is trusted deployment input. It must not include transaction control or
// nontransactional effects. The mode is checked, not the grammar or provenance
// of the SQL. A nil context or missing transaction returns ErrInvalidConfig.
// A zero step returns migrations.ErrInvalidVersion. A nontransactional one
// returns migrations.ErrInvalidTransactionMode. Cancellation before execution
// returns the context error without touching the transaction. Statement errors match migrations.ErrExecutionFailed
// and preserve context classification without returning driver diagnostics.
func ExecuteTransactionalUp(ctx context.Context, tx pgx.Tx, step migrations.Migration) error {
	if ctx == nil || missingTx(tx) {
		return ErrInvalidConfig
	}
	if err := validMigration(step); err != nil {
		return err
	}
	if step.TransactionMode() != migrations.TransactionModeDefault {
		return migrations.ErrInvalidTransactionMode
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return executeMigrationSQL(ctx, tx, step.UpSQL())
}

func missingTx(tx pgx.Tx) bool {
	if tx == nil {
		return true
	}
	value := reflect.ValueOf(tx)
	kind := value.Kind()
	if kind == reflect.Pointer || kind == reflect.Map || kind == reflect.Func || kind == reflect.Slice || kind == reflect.Chan {
		return value.IsNil()
	}
	return false
}
