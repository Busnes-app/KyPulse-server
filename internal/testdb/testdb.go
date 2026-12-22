// Package testdb hands tests an isolated database configuration.
//
// Default backend is a throwaway SQLite file. Set KYPULSE_TEST_POSTGRES_DSN to run
// the same tests against a real Postgres instance; each caller gets its own
// schema, dropped on cleanup.
package testdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/kypulse-server/internal/config"
	"github.com/google/uuid"
)

// pgSlots bounds concurrent Postgres test schemas per test binary so parallel tests
// across many packages never exhaust Postgres's default max_connections or lock table
// (max_locks_per_transaction) during simultaneous DDL migrations and DROP SCHEMA CASCADE.
var (
	pgSlots = make(chan struct{}, 4)
	pgHeld  sync.Map // *testing.T -> struct{}
)

func acquirePGSlot(t *testing.T) {
	if _, loaded := pgHeld.LoadOrStore(t, struct{}{}); loaded {
		return
	}
	pgSlots <- struct{}{}
	t.Cleanup(func() {
		<-pgSlots
		pgHeld.Delete(t)
	})
}

// auditKey mints a per-test chain key; the store refuses to open without one.
func auditKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("testdb: audit key: %v", err)
	}
	return key
}

// Config returns a database config pointing at an isolated, empty database.
func Config(t *testing.T) config.DatabaseConfig {
	t.Helper()

	dsn := os.Getenv("KYPULSE_TEST_POSTGRES_DSN")
	if dsn == "" {
		return config.DatabaseConfig{
			Driver:   "sqlite",
			DSN:      filepath.Join(t.TempDir(), "test.db"),
			AuditKey: auditKey(t),
		}
	}
	return postgresConfig(t, dsn)
}

func postgresConfig(t *testing.T, dsn string) config.DatabaseConfig {
	t.Helper()
	acquirePGSlot(t)

	// The "pgx" driver is registered by the store package, which every caller imports.
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("testdb: open postgres: %v", err)
	}
	// Release the admin connection immediately after schema setup so parallel tests do not
	// pin idle connections against Postgres max_connections.
	admin.SetMaxOpenConns(1)
	admin.SetMaxIdleConns(0)

	schema := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		_ = admin.Close()
		t.Fatalf("testdb: create schema %s: %v", schema, err)
	}

	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close()
	})

	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}

	return config.DatabaseConfig{
		Driver:       "postgres",
		DSN:          dsn + sep + "search_path=" + schema,
		MaxOpenConns: 5,
		MaxIdleConns: 1,
		AuditKey:     auditKey(t),
	}
}

// RefuseSessionDeletes makes cfg's database refuse every deletion from sessions until the
// returned function is called, so a test can fail that step inside the store's own transaction.
// The caller must already have opened the store on cfg (it registers the drivers and schema).
func RefuseSessionDeletes(t *testing.T, cfg config.DatabaseConfig) (allow func()) {
	t.Helper()
	driver, stmts, drop := "sqlite", []string{
		`CREATE TRIGGER refuse_session_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'session delete refused'); END`,
	}, `DROP TRIGGER refuse_session_delete`
	if cfg.Driver == "postgres" {
		driver, stmts, drop = "pgx", []string{
			`CREATE OR REPLACE FUNCTION refuse_session_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'session delete refused'; END $$`,
			`CREATE TRIGGER refuse_session_delete BEFORE DELETE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse_session_delete()`,
		}, `DROP TRIGGER refuse_session_delete ON sessions`
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatalf("testdb: open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, q := range stmts {
		if _, err := db.ExecContext(context.Background(), q); err != nil {
			t.Fatalf("testdb: refuse session deletes: %v", err)
		}
	}
	return func() {
		t.Helper()
		if _, err := db.ExecContext(context.Background(), drop); err != nil {
			t.Fatalf("testdb: allow session deletes: %v", err)
		}
	}
}
