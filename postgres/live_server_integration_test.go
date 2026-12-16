//go:build integration

package postgres_test

import (
	"net"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// liveServerURL returns the disposable PostgreSQL server the integration tests
// use. POSTGRES_URL names a role that may create and drop databases on a
// server no other work uses. golib's declared postgresql service exports it
// for `make check`, and `make -f verification/package.mk live-integration`
// starts a server of POSTGRES_VERSION in Docker and sets it. The module
// deliberately does not start servers itself, so consumers do not inherit
// testcontainers and its Docker client in their module graph.
//
// The tests create, terminate and drop databases, so the server must be on
// the loopback interface, where both of those providers put it; any other
// host is refused so a URL meant for a shared server cannot be used by
// accident. A missing or invalid URL fails the test rather than selecting
// another server.
func liveServerURL(t *testing.T) string {
	t.Helper()
	server := os.Getenv("POSTGRES_URL")
	if server == "" {
		t.Fatal("POSTGRES_URL must name the disposable PostgreSQL server")
	}
	config, err := pgconn.ParseConfig(server)
	if err != nil {
		t.Fatal("POSTGRES_URL is not a valid PostgreSQL connection string")
	}
	if !loopbackHost(config.Host) {
		t.Fatal("POSTGRES_URL must name a disposable server on the loopback interface")
	}
	for _, fallback := range config.Fallbacks {
		if !loopbackHost(fallback.Host) {
			t.Fatal("POSTGRES_URL must name a disposable server on the loopback interface")
		}
	}

	return server
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}
