package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"private-workspace/internal/db"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func TestPruneKeepsNewestMatchingBackupsOnly(t *testing.T) {
	dir := t.TempDir()
	daily := []string{"2026-01-01.db.gz", "2026-01-02.db.gz", "2026-01-03.db.gz", "2026-01-04.db.gz"}
	others := []string{"notes.txt", "2026-01-01.db", "2025-12.db.gz", "2026-01-05.db.gz.tmp", "2026-01-01T000000Z.db.gz"}
	for _, name := range append(append([]string{}, daily...), others...) {
		touch(t, filepath.Join(dir, "daily", name))
	}
	touch(t, filepath.Join(dir, "hourly", "2026-01-01T000000Z.db.gz"))
	if err := os.MkdirAll(filepath.Join(dir, "daily", "2026-01-00.db.gz"), 0o750); err != nil { // a directory, not a backup
		t.Fatal(err)
	}

	deleted, err := Prune(dir, "daily", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 2 || filepath.Base(deleted[0]) != "2026-01-01.db.gz" || filepath.Base(deleted[1]) != "2026-01-02.db.gz" {
		t.Fatalf("deleted = %v", deleted)
	}
	want := []string{"2025-12.db.gz", "2026-01-00.db.gz", "2026-01-01.db", "2026-01-01T000000Z.db.gz", "2026-01-03.db.gz", "2026-01-04.db.gz", "2026-01-05.db.gz.tmp", "notes.txt"}
	if got := listDir(t, filepath.Join(dir, "daily")); len(got) != len(want) {
		t.Fatalf("remaining = %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("remaining = %v, want %v", got, want)
			}
		}
	}
	if got := listDir(t, filepath.Join(dir, "hourly")); len(got) != 1 {
		t.Fatalf("other tier touched: %v", got)
	}
}

func TestPruneDisabledByDefault(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"2026-01.db.gz", "2026-02.db.gz", "2026-03.db.gz"} {
		touch(t, filepath.Join(dir, "monthly", name))
	}
	for _, keep := range []int{0, -1} {
		deleted, err := Prune(dir, "monthly", keep)
		if err != nil || len(deleted) != 0 {
			t.Fatalf("keep=%d deleted=%v err=%v", keep, deleted, err)
		}
	}
	if deleted, err := Prune(dir, "monthly", 5); err != nil || len(deleted) != 0 {
		t.Fatalf("keep above count deleted=%v err=%v", deleted, err)
	}
	if deleted, err := Prune(filepath.Join(dir, "missing"), "hourly", 1); err != nil || len(deleted) != 0 {
		t.Fatalf("missing dir deleted=%v err=%v", deleted, err)
	}
	if _, err := Prune(dir, "weekly", 1); err == nil {
		t.Fatal("expected invalid tier error")
	}
	if got := listDir(t, filepath.Join(dir, "monthly")); len(got) != 3 {
		t.Fatalf("remaining = %v", got)
	}
}

func TestParseKeep(t *testing.T) {
	for in, want := range map[string]int{"": 0, " ": 0, "0": 0, "7": 7, " 30 ": 30} {
		got, err := ParseKeep(in)
		if err != nil || got != want {
			t.Fatalf("ParseKeep(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"-1", "abc", "1.5"} {
		if _, err := ParseKeep(in); err == nil {
			t.Fatalf("ParseKeep(%q) should fail", in)
		}
	}
}

func TestRunSameDayDailyReturnsErrBackupExists(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "private-workspace.db")
	store, err := db.Open(ctx, db.Config{Path: dbPath, MigrationsDir: filepath.Join("..", "..", "migrations")})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	opts := Options{SQLitePath: dbPath, BackupDir: filepath.Join(tmp, "backups"), Tier: "daily", Now: time.Date(2026, 5, 10, 1, 0, 0, 0, time.UTC)}
	if _, err := Run(ctx, opts); err != nil {
		t.Fatal(err)
	}
	opts.Now = opts.Now.Add(20 * time.Hour)
	report, err := Run(ctx, opts)
	if !errors.Is(err, ErrBackupExists) {
		t.Fatalf("second same-day run err = %v, want ErrBackupExists", err)
	}
	if report != nil {
		t.Fatalf("report = %+v", report)
	}
}
