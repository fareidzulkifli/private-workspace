package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestOpenAppliesMigrationsAndReady(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, Config{
		Path:          filepath.Join(t.TempDir(), "private-workspace.db"),
		MigrationsDir: migrationsDir(t),
		AppEnv:        "development",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.Ready(ctx); err != nil {
		t.Fatalf("Ready: %v", err)
	}

	var count int
	if err := store.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE version = ?", "001_initial_sqlite_schema").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("migration count = %d", count)
	}
}

func TestTxRollsBackOnError(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, Config{
		Path:          filepath.Join(t.TempDir(), "private-workspace.db"),
		MigrationsDir: migrationsDir(t),
		AppEnv:        "development",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	rollbackErr := errors.New("rollback")
	err = store.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO organizations (id, name, slug, created_at) VALUES (?, ?, ?, ?)", "org_1", "Org", "org", "2026-01-01T00:00:00Z")
		if err != nil {
			return err
		}
		return rollbackErr
	})
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("expected rollback error, got %v", err)
	}

	var count int
	if err := store.QueryRowContext(ctx, "SELECT COUNT(*) FROM organizations WHERE id = ?", "org_1").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("row should have rolled back, count=%d", count)
	}
}

func migrationsDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "migrations"))
}

func TestPragmasSurviveInterruptedQuery(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, Config{
		Path:          filepath.Join(t.TempDir(), "private-workspace.db"),
		MigrationsDir: migrationsDir(t),
		AppEnv:        "development",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	assertConnPragmas(t, store)

	// Run a query that never finishes on its own and cancel it mid-flight.
	// modernc.org/sqlite discards the interrupted connection and
	// database/sql opens a new one for the next query.
	queryCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	var n int
	err = store.QueryRowContext(queryCtx, `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) SELECT COUNT(*) FROM c`).Scan(&n)
	if err == nil {
		t.Fatal("expected the long-running query to be interrupted")
	}

	assertConnPragmas(t, store)

	// Foreign keys must still be enforced on the replacement connection.
	_, err = store.ExecContext(ctx, `INSERT INTO projects (id, org_id, name, created_at) VALUES ('p1', 'missing-org', 'P', '2026-01-01T00:00:00Z')`)
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("expected foreign key violation after reconnect, got %v", err)
	}
}

func assertConnPragmas(t *testing.T, store *DB) {
	t.Helper()
	ctx := context.Background()
	var foreignKeys, busyTimeout, synchronous int
	var journalMode string
	if err := store.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if err := store.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatal(err)
	}
	if err := store.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if err := store.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if foreignKeys != 1 {
		t.Errorf("foreign_keys = %d, want 1", foreignKeys)
	}
	if busyTimeout != 5000 {
		t.Errorf("busy_timeout = %d, want 5000", busyTimeout)
	}
	if synchronous != 1 { // NORMAL
		t.Errorf("synchronous = %d, want 1 (NORMAL)", synchronous)
	}
	if journalMode != "wal" {
		t.Errorf("journal_mode = %q, want wal", journalMode)
	}
}

func TestOpenPathWithSpecialCharacters(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "dir with space #1 %20 ?x")
	path := filepath.Join(dir, "work?space#.db")
	store, err := Open(ctx, Config{Path: path, MigrationsDir: migrationsDir(t), AppEnv: "development"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	assertConnPragmas(t, store)

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database file not created at the literal path: %v", err)
	}
}

func TestOpenMemoryDatabase(t *testing.T) {
	store, err := Open(context.Background(), Config{Path: ":memory:", MigrationsDir: migrationsDir(t), AppEnv: "development"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var foreignKeys int
	if err := store.QueryRowContext(context.Background(), "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}
	if _, err := os.Stat(":memory:"); err == nil {
		t.Fatal("a file named :memory: was created")
	}
}
