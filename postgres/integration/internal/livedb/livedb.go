// Package livedb provides disposable PostgreSQL databases for the live
// integration tests. By default it starts a PostgreSQL container with
// testcontainers; POSTGRES_VERSION selects the major. Setting both
// MIGRATION_DISCOVERY_POSTGRES_PORT and MIGRATION_DISCOVERY_PASSWORD_FILE
// selects an explicitly provided local server instead.
package livedb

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

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// IsolatedDatabase returns an admin pool and a read-only pool on a new
// database that is dropped after the test. Each caller owns a unique database
// on the disposable cluster, so no test can install schema into another
// test's ledger.
func IsolatedDatabase(t *testing.T, ctx context.Context) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	portText, passwordFile := os.Getenv("MIGRATION_DISCOVERY_POSTGRES_PORT"), os.Getenv("MIGRATION_DISCOVERY_PASSWORD_FILE")
	var u url.URL
	if portText == "" && passwordFile == "" {
		// Standard native/CI runs use the existing container boundary. Explicit
		// local fixture inputs remain an all-or-nothing opt-in, never fallback
		// from an invalid or partially configured external connection.
		var credential [32]byte
		if _, err := rand.Read(credential[:]); err != nil {
			t.Fatal("cannot create disposable credential")
		}
		version := os.Getenv("POSTGRES_VERSION")
		if version == "" {
			version = "18"
		}
		container, err := tcpostgres.Run(ctx, "postgres:"+version+"-alpine",
			tcpostgres.WithDatabase("migrations_test"), tcpostgres.WithUsername("postgres"),
			tcpostgres.WithPassword(hex.EncodeToString(credential[:])), tcpostgres.BasicWaitStrategies())
		clear(credential[:])
		if container != nil {
			testcontainers.CleanupContainer(t, container)
		}
		if err != nil {
			t.Fatal("cannot start disposable migration container")
		}
		dsn, err := container.ConnectionString(ctx, "sslmode=disable")
		if err != nil {
			t.Fatal("disposable migration connection unavailable")
		}
		parsed, err := url.Parse(dsn)
		if err != nil {
			t.Fatal("disposable migration connection rejected")
		}
		u = *parsed
	} else {
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			t.Fatal("explicit disposable PostgreSQL port required")
		}
		// #nosec G304,G703 -- the test operator names this credential file through
		// MIGRATION_DISCOVERY_PASSWORD_FILE to select a disposable local server.
		password, err := os.ReadFile(passwordFile)
		if err != nil || len(password) < 32 || len(password) > 128 {
			t.Fatal("disposable PostgreSQL credential required")
		}
		u = url.URL{Scheme: "postgres", Host: net.JoinHostPort("127.0.0.1", portText), Path: "/migrations_test", User: url.UserPassword("postgres", strings.TrimSpace(string(password)))}
		clear(password)
	}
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
	name := "discovery_" + hex.EncodeToString(nonce[:])
	if _, err := root.Exec(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		t.Fatal("cannot create isolated fixture database")
	}
	// The drop runs after the test's context may have ended, so detach it
	// from cancellation and give it its own bound.
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := root.Exec(cleanup, `DROP DATABASE "`+name+`"`); err != nil {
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
	// Pass the startup setting directly: libpq-style URL parsing preserves
	// literal '+' characters instead of form-decoding option-string spaces.
	q.Set("default_transaction_read_only", "on")
	u.RawQuery = q.Encode()
	readonly, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal("cannot open read-only fixture")
	}
	t.Cleanup(readonly.Close)
	return admin, readonly
}

// ClonePool opens another pool on the same disposable fixture so contenders
// and fault clients use exactly that database. A positive maxConns caps it.
func ClonePool(t *testing.T, ctx context.Context, db *pgxpool.Pool, maxConns int32) *pgxpool.Pool {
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
