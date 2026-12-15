.PHONY: engine-boundary

engine-boundary:
	./scripts/check-engine-boundary.sh

.PHONY: interop

# The v4/v5 harness is a separate testdata module so v4 and its Goose and
# database/sql graph never enter the root module.
interop:
	cd testdata/interop && GOWORK=off go test -tags integration -count=1 -timeout 15m ./...

.PHONY: fault-integration

# The root postgres package keeps its fault-injection integration tests, which
# use the unexported pool seam, and takes a disposable server from this script
# instead of testcontainers. The live suite is the postgres/integration module.
fault-integration:
	./scripts/fault-integration.sh
