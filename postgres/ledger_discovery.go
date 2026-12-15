package postgres

import (
	"context"
	"errors"

	migrations "github.com/faustbrian/go-migrations/v5"
	"github.com/jackc/pgx/v5"
)

const ledgerRecordsSQL = "SELECT kind, version, name, checksum, started_at, finished_at, execution_time_ms, dirty FROM public.migrations ORDER BY version ASC"

// ReadLedger discovers the existing selected ledger history without
// preparing schema or acquiring the migration advisory lock. A missing ledger
// yields empty history; a non-table relation at that name returns
// ErrLedgerConflict. It never discovers or adopts another ledger name.
//
// Discovery uses one bounded repeatable-read, read-only transaction and the
// same row validation and resource limits as Session.Records. Returned records
// are caller-owned; dirty records remain dirty. The borrowed pool stays
// open. Error formatting is redacted; errors.Is preserves classification and
// error traversal may expose driver causes. Do not log unwrapped diagnostics.
// Concurrent calls are safe. Nil/canceled contexts deny before database IO.
//
// The result is a snapshot, not migration ownership or permission to apply.
// Compose BuildStatus or PlanUp with the exact source to inspect compatibility;
// execution must rediscover and validate history under acquired ownership.
// Runner.Status/Plan retain their existing locked preparation behavior.
func (backend *Backend) ReadLedger(ctx context.Context) (records []migrations.Record, err error) {
	if backend == nil || backend.pool == nil || ctx == nil {
		return nil, ErrInvalidConfig
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bounded, cancel := boundedOperationContext(ctx, backend.operationTimeout)
	defer cancel()
	return readOwnedLedger(bounded, backend.pool, backend.namespace, nil)
}

func readOwnedLedger(bounded context.Context, database transactionBeginner, namespace string, rollbackFailed func()) (records []migrations.Record, err error) {
	tx, err := database.begin(bounded, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, databaseContextFailure(bounded, "begin ledger discovery", err)
	}
	defer func() {
		if cleanupErr := rollbackTransaction(bounded, tx); cleanupErr != nil {
			if rollbackFailed != nil {
				rollbackFailed()
			}
			records = nil
			err = errors.Join(err, databaseFailure("release ledger discovery", cleanupErr))
		}
	}()
	var kind string
	err = tx.QueryRow(bounded, `SELECT c.relkind::text FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relname='`+ledgerName(namespace)+`'`).Scan(&kind)
	// A joined driver failure is not an empty result, even if one cause is
	// ErrNoRows. Keep those failures visible instead of reporting empty history.
	if err == pgx.ErrNoRows { //nolint:errorlint // a joined driver failure is not an empty result, so only the plain sentinel matches
		return nil, nil
	}
	if err != nil {
		return nil, databaseContextFailure(bounded, "discover migration ledger", err)
	}
	if kind != "r" && kind != "p" {
		return nil, ErrLedgerConflict
	}
	rows, err := tx.Query(bounded, ledgerSQL(ledgerRecordsSQL, namespace))
	if err != nil {
		return nil, databaseContextFailure(bounded, "query migration ledger", err)
	}
	defer rows.Close()
	return decodeLedgerRows(bounded, rows)
}
