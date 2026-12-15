# postgres integration

[Documentation index](README.md) · [Repository entry](../README.md)

`migrations` and `postgres` must remain sibling dependencies. The service
composition root obtains the underlying `*sql.DB` from its `postgres`
connection component and passes that standard-library handle to this package.
Neither library imports the other.

A go-postgres `*postgres.Pool` (go-postgres v3.3.0 and later) exposes
`SQLDB()`, a `*sql.DB` owned by the pool, so a migration job needs no
service-local adapter. `SQLDB()` shares the pool's connections, so session
state a migration changes stays on them for later users; give the migration job
its own small pool rather than the application's serving pool.

```go
//go:embed migrations/*.sql
var migrationFiles embed.FS

func migrate(ctx context.Context, pool *gopostgres.Pool) error {
	source, err := migrations.NewEmbedSource(migrationFiles, "migrations")
	if err != nil {
		return err
	}
	backend, err := postgres.New(pool.SQLDB())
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
ownership of the `*sql.DB`; shutting down the pool closes it after the runner
completes. Any other connection wrapper works the same way by passing its
`*sql.DB`.

Do not pass an application transaction to the runner. The PostgreSQL backend
owns transaction boundaries so schema SQL and ledger state remain atomic. Keep
`sqlc` generation in the consuming service's build and CI; generated queries,
models, and schema inputs are not migration runtime state.

Choose the next guide in the [documentation index](README.md)
or return to the [repository entry](../README.md) for installation and ownership.
