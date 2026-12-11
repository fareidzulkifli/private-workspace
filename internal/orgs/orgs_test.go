package orgs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/go-chi/chi/v5"

	"private-workspace/internal/db"
)

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	database, err := db.Open(context.Background(), db.Config{
		Path:          filepath.Join(t.TempDir(), "test.db"),
		MigrationsDir: filepath.Join(filepath.Dir(file), "..", "..", "migrations"),
		AppEnv:        "development",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

type fakeDeleter struct{ deleted []string }

func (f *fakeDeleter) DeleteObject(ctx context.Context, key string) error {
	f.deleted = append(f.deleted, key)
	return nil
}

func TestDeleteOrgDeletesAttachmentObjects(t *testing.T) {
	database := openTestDB(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const ts = "2026-01-01T00:00:00Z"
	exec(`INSERT INTO organizations (id, name, slug, created_at) VALUES ('o1', 'O1', 'o1', ?), ('o2', 'O2', 'o2', ?)`, ts, ts)
	exec(`INSERT INTO projects (id, org_id, name, created_at) VALUES ('p1', 'o1', 'P1', ?), ('p2', 'o1', 'P2', ?), ('p3', 'o2', 'P3', ?)`, ts, ts, ts)
	exec(`INSERT INTO tasks (id, project_id, summary, status, created_at, updated_at) VALUES ('t1', 'p1', 'A', 'In Progress', ?, ?), ('t2', 'p2', 'B', 'Done', ?, ?), ('t3', 'p3', 'C', 'In Progress', ?, ?)`, ts, ts, ts, ts, ts, ts)
	exec(`INSERT INTO task_attachments (id, task_id, filename, r2_key, mime_type, size_bytes, uploaded_at) VALUES
		('a1', 't1', 'a', 'uploads/a', 'text/plain', 1, ?),
		('a2', 't2', 'b', 'uploads/b', 'text/plain', 1, ?),
		('a3', 't3', 'c', 'uploads/c', 'text/plain', 1, ?)`, ts, ts, ts)

	store := &fakeDeleter{}
	router := chi.NewRouter()
	NewHandler(database, store).RegisterRoutes(router)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/orgs/o1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	got := map[string]bool{}
	for _, key := range store.deleted {
		got[key] = true
	}
	if len(store.deleted) != 2 || !got["uploads/a"] || !got["uploads/b"] {
		t.Fatalf("deleted = %v", store.deleted)
	}
	var remaining int
	if err := database.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_attachments").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("remaining attachment rows = %d, want 1", remaining)
	}
}
