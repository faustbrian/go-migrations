//go:build integration

package postgres_test

import (
	"os"
	"testing"
)

// liveServerURL returns the disposable PostgreSQL server the integration tests
// use. POSTGRES_URL names a role that may create and drop databases on a
// server no other work uses. golib's declared postgresql service exports it
// for `make check`, and `make -f verification/package.mk live-integration`
// starts a server of POSTGRES_VERSION in Docker and sets it. The module
// deliberately does not start servers itself, so consumers do not inherit
// testcontainers and its Docker client in their module graph. A missing URL
// fails the test rather than selecting another server.
func liveServerURL(t *testing.T) string {
	t.Helper()
	server := os.Getenv("POSTGRES_URL")
	if server == "" {
		t.Fatal("POSTGRES_URL must name the disposable PostgreSQL server")
	}

	return server
}
