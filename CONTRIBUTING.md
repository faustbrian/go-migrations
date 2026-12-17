# Contributing

## Before Editing

1. Read [`AGENTS.md`](AGENTS.md) and the affected package's docs.
2. Run the affected package's deterministic tests as described below.
3. Inspect direct consumers when changing a public or composition contract.
4. Preserve unrelated work and generated/corpus provenance.

## Changes

Keep commits focused and conventional. Update every affected changelog with
the behavior and migration impact. Public API changes require compatibility
evidence and documentation. Specification behavior requires a decision record,
fixture coverage, and interoperability evidence.

New direct dependencies and dependency updates must follow the
[dependency governance policy](AGENTS.md#dependencies-and-supply-chain). Package-local
update bots are forbidden; the root policy owns every module and action update.

Specification-backed changes must follow the
[specification governance contract](AGENTS.md#design), update
the affected stable decision entries, and complete the Specification Decisions
section of the pull request template. An unresolved interpretation or stale
source pin is release-blocking; peer behavior cannot silently select policy.

Mutation testing is optional and local, not a pull-request prerequisite.

Do not add package-local workflows, permanent replacements, machine-specific
paths, bypass flags, broad mutation exclusions, or aggregate quality metrics
that hide a failing package.

## Verification

Use Go 1.27.3 for verification; the module/API minimum remains Go 1.27.0.
An isolated checkout needs no sibling repositories or coordination goal files.
Begin with deterministic tests and one active target when its ledger-decoding
boundary changes, using a disposable cache for each bounded session:

```bash
(
  set -eu
  GOCACHE="$(mktemp -d)"
  export GOCACHE
  trap 'rm -rf "${GOCACHE}"' EXIT
  GOWORK=off go test ./...
  GOWORK=off go test ./postgres -run '^$' -fuzz '^FuzzDecodeLedgerRecord$' -fuzztime=2s -timeout=2m
)
```

The deterministic command executes fuzz seeds/corpus, not active fuzzing.
It omits `integration` tests and does not qualify live PostgreSQL semantics.

`scripts/check.sh` runs the same checks as CI: `go vet`, `go test -race` with
the `integration` tag, the glippy lint configured in `.glippy.toml`,
govulncheck and gosec. Tool versions are pinned in `tools/go.mod`, so the Go
toolchain is the only prerequisite. Run one step with `scripts/check.sh test`
(or `vet`, `lint`, `vuln`, `gosec`). `API_BASE=<commit> scripts/check.sh api`
fails on incompatible API changes since that commit; CI runs it against the
pull request's base.

The integration tests do not start a server themselves, so the module does not
require testcontainers: they use the disposable server named by
`POSTGRES_URL`, which CI provides as a service container. To run them alone,
start one in Docker with `scripts/live-integration.sh`. CI also runs the cheap
engine-boundary script, `scripts/check-engine-boundary.sh`, which rejects
`database/sql`, its driver adapters, other database drivers and the retired
Goose engine in Go imports, `go.mod`, the public API snapshot and the owned
ledger, the `testdata/interop` v4/v5 harness, and a 10000x fuzz smoke for each
of the four fuzz targets. A separate CI job runs the PostgreSQL integration
suite and the `testdata/interop` harness on PostgreSQL 14 through 18; set
`POSTGRES_VERSION` to reproduce one major locally. Report unavailable or
failing commands.

glippy accepts the existing findings recorded in `.glippy-baseline.json`; new
findings fail. Fix a finding, or suppress it inline with
`//glippy:ignore <rule> <reason>`. Regenerate the baseline after fixing
findings with:

```bash
GOWORK=off go tool -modfile=tools/go.mod glippy lint --config=.glippy.toml --generate-baseline=.glippy-baseline.json ./...
```

Secret scanning runs gitleaks with `.gitleaks.toml`. Reviewed false positives
go in `.gitleaksignore` as exact finding fingerprints.

## Adding A Module

Follow [repository structure policy](AGENTS.md#repository-structure). New modules
require an explicit purpose, ownership boundary, dependency review, full
quality gates, documentation, changelog, license, security policy and
compatibility plan.
