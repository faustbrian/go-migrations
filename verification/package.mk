.PHONY: engine-boundary

engine-boundary:
	./scripts/check-engine-boundary.sh

.PHONY: interop

# The v4/v5 harness is a separate testdata module so v4 and its Goose and
# database/sql graph never enter the root module.
interop:
	cd testdata/interop && GOWORK=off go test -tags integration -count=1 -timeout 15m ./...

.PHONY: live-integration

# The postgres integration tests take their server from POSTGRES_URL. golib's
# PostgreSQL service provides it in make check; this target starts a server of
# POSTGRES_VERSION in Docker instead, for the CI matrix and local runs.
live-integration:
	./scripts/live-integration.sh
