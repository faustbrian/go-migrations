# postgres integration

[Documentation index](README.md) · [Repository entry](../README.md)

`migrations` and `postgres` must remain sibling dependencies. The service
composition root obtains the underlying `*pgxpool.Pool` from its `postgres`
connection component and passes that pgx pool to this package. Neither library
imports the other; both depend only on `github.com/jackc/pgx/v5`.

A go-postgres `*postgres.Pool` exposes `Raw()`, the native `*pgxpool.Pool` it
owns, so a migration job needs no service-local adapter. A migration session
changes session state such as `statement_timeout` on its leased connection and
discards a connection whose state is uncertain, so give the migration job its
own small pool rather than the application's serving pool.

```go
//go:embed migrations/*.sql
var migrationFiles embed.FS

func migrate(ctx context.Context, pool *gopostgres.Pool) error {
	source, err := migrations.NewEmbedSource(migrationFiles, "migrations")
	if err != nil {
		return err
	}
	backend, err := postgres.New(pool.Raw())
	if err != nil {
		return err
	}
	runner, err := migrations.NewRunner(source, backend)
	if err != nil {
		return err
	}
	_, err = runner.Up(ctx)
	return err
}
```

Here `postgres` is this module's backend package and `gopostgres` is
`github.com/faustbrian/go-postgres/v3`. The migration backend does not take
ownership of the `*pgxpool.Pool`; shutting down the go-postgres pool closes it
after the runner completes. `Raw()` bypasses the wrapper's acquisition bounds
and observations. Each migration session holds one pooled connection until
release, and pgxpool waits for leased connections when it closes, so release
every session before shutdown and size the pool for the sessions the job runs
at the same time. Any other connection wrapper works the same way by passing
its `*pgxpool.Pool`.

Do not pass an application transaction to the runner. The PostgreSQL backend
owns transaction boundaries so schema SQL and ledger state remain atomic. Keep
`sqlc` generation in the consuming service's build and CI; generated queries,
models, and schema inputs are not migration runtime state.

Choose the next guide in the [documentation index](README.md)
or return to the [repository entry](../README.md) for installation and ownership.
