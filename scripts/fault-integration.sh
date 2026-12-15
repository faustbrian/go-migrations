#!/bin/sh
# Run the root postgres package's fault-injection integration tests against a
# disposable PostgreSQL container. Those tests use the backend's unexported
# pool seam, so they stay in the migrations module, which does not require
# testcontainers; this script starts the server they need instead.
set -eu

root="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
cd "$root"

version="${POSTGRES_VERSION:-18}"
work="$(mktemp -d)"
container=""
cleanup() {
    if [ -n "$container" ]; then
        docker rm -f "$container" >/dev/null 2>&1 || true
    fi
    rm -rf "$work"
}
trap cleanup EXIT INT TERM

umask 077
od -An -tx1 -N32 /dev/urandom | tr -d ' \n' > "$work/password"
container="$(docker run -d --rm \
    -e POSTGRES_PASSWORD_FILE=/run/password \
    -v "$work/password:/run/password:ro" \
    -p 127.0.0.1::5432 \
    "postgres:${version}-alpine")"
port="$(docker port "$container" 5432/tcp | head -n 1 | sed 's/.*://')"

attempt=0
until docker exec "$container" pg_isready -U postgres -h 127.0.0.1 >/dev/null 2>&1; do
    attempt=$((attempt + 1))
    if [ "$attempt" -ge 60 ]; then
        echo "PostgreSQL ${version} did not become ready" >&2
        exit 1
    fi
    sleep 1
done

MIGRATION_FAULT_POSTGRES_PORT="$port" \
MIGRATION_FAULT_PASSWORD_FILE="$work/password" \
GOWORK=off \
    go test -tags integration -count=1 -timeout 10m ./postgres
