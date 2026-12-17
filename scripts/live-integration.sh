#!/bin/sh
# Run the postgres package's integration tests against a disposable
# PostgreSQL container of POSTGRES_VERSION (default 18), passed to them as
# POSTGRES_URL, as the CI service container does for scripts/check.sh. The
# module does not start servers itself, so consumers do not inherit
# testcontainers in their module graph.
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
trap cleanup EXIT
trap 'cleanup; exit 130' INT TERM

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

POSTGRES_URL="postgres://postgres:$(cat "$work/password")@127.0.0.1:${port}/postgres?sslmode=disable" \
GOWORK=off \
    go test -tags integration -count=1 -timeout 25m ./postgres
