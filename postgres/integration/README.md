# PostgreSQL integration tests

This non-releasable module runs the PostgreSQL backend of
`github.com/faustbrian/go-migrations/v5` against a live server started with
testcontainers. It is a separate module so consumers of the migrations module
do not inherit testcontainers and its Docker client in their module graph.

The tests carry the `integration` build tag and need Docker. Set
`POSTGRES_VERSION` to pick the server major. From the repository root,
`go.work` builds this module against the local source:

```sh
GOWORK="$PWD/go.work" go test -tags integration ./postgres/integration/...
```

Tests that need the backend's unexported pool seam stay in the root
`postgres` package; run them with
`make -f verification/package.mk fault-integration`.
