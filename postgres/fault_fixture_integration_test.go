//go:build integration

package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/faustbrian/go-migrations/v5/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

// disposableDatabase creates an isolated database for the fault-injection
// tests. They use the backend's unexported pool seam, so they stay in the
// migrations module, which must not require testcontainers. They therefore
// take an explicitly provided disposable PostgreSQL server instead of starting
// one: MIGRATION_FAULT_POSTGRES_PORT names its 127.0.0.1 port and
// MIGRATION_FAULT_PASSWORD_FILE holds the postgres superuser password. Both
// are required; a missing or partial configuration fails the test rather than
// selecting another server. `make -f verification/package.mk fault-integration`
// starts such a server. The live behavior suite is the postgres/integration
// module.
func disposableDatabase(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	portText, passwordFile := os.Getenv("MIGRATION_FAULT_POSTGRES_PORT"), os.Getenv("MIGRATION_FAULT_PASSWORD_FILE")
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		t.Fatal("MIGRATION_FAULT_POSTGRES_PORT must name the disposable PostgreSQL port")
	}
	password, err := os.ReadFile(passwordFile)
	if err != nil || len(password) < 32 || len(password) > 128 {
		t.Fatal("MIGRATION_FAULT_PASSWORD_FILE must hold the disposable PostgreSQL credential")
	}
	u := url.URL{Scheme: "postgres", Host: net.JoinHostPort("127.0.0.1", portText), Path: "/postgres", User: url.UserPassword("postgres", strings.TrimSpace(string(password)))}
	clear(password)
	q := u.Query()
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	root, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal("cannot open fixture owner")
	}
	t.Cleanup(root.Close)
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal("cannot name isolated database")
	}
	name := "fault_" + hex.EncodeToString(nonce[:])
	if _, err := root.Exec(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		t.Fatal("cannot create isolated fixture database")
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := root.Exec(cleanup, `DROP DATABASE "`+name+`" WITH (FORCE)`); err != nil {
			t.Error("isolated fixture database cleanup failed")
		}
	})
	u.Path = "/" + name
	admin, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal("cannot open disposable fixture")
	}
	t.Cleanup(admin.Close)
	if err := admin.Ping(ctx); err != nil {
		t.Fatal("disposable fixture unavailable")
	}

	return admin
}

// clonePool opens another pool on the same disposable fixture so contenders
// and fault clients use exactly that database. A positive maxConns caps it.
func clonePool(t *testing.T, ctx context.Context, db *pgxpool.Pool, maxConns int32) *pgxpool.Pool {
	t.Helper()
	config := db.Config()
	if maxConns > 0 {
		config.MaxConns = maxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal("cannot clone disposable fixture pool")
	}
	t.Cleanup(pool.Close)
	return pool
}

func releaseCommandFixture(owner *postgres.CommandSession) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = owner.Release(ctx)
}
