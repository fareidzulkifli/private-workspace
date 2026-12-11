package projects

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"sort"
	"testing"

	"github.com/go-chi/chi/v5"

	"private-workspace/internal/db"
)

type fakeDeleter struct{ deleted []string }

func (f *fakeDeleter) DeleteObject(ctx context.Context, key string) error {
	f.deleted = append(f.deleted, key)
	return nil
}

func TestDeleteProjectDeletesAttachmentObjects(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	database, err := db.Open(context.Background(), db.Config{
		Path:          filepath.Join(t.TempDir(), "test.db"),
		MigrationsDir: filepath.Join(filepath.Dir(file), "..", "..", "migrations"),
		AppEnv:        "development",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const ts = "2026-01-01T00:00:00Z"
	exec(`INSERT INTO organizations (id, name, slug, created_at) VALUES ('o1', 'O', 'o', ?)`, ts)
	exec(`INSERT INTO projects (id, org_id, name, created_at) VALUES ('p1', 'o1', 'P1', ?), ('p2', 'o1', 'P2', ?)`, ts, ts)
	exec(`INSERT INTO tasks (id, project_id, summary, status, created_at, updated_at) VALUES ('t1', 'p1', 'A', 'In Progress', ?, ?), ('t2', 'p1', 'B', 'In Progress', ?, ?), ('t3', 'p2', 'C', 'In Progress', ?, ?)`, ts, ts, ts, ts, ts, ts)
	exec(`INSERT INTO task_attachments (id, task_id, filename, r2_key, mime_type, size_bytes, uploaded_at) VALUES
		('a1', 't1', 'a', 'uploads/a', 'text/plain', 1, ?),
		('a2', 't2', 'b', 'uploads/b', 'text/plain', 1, ?),
		('a3', 't3', 'c', 'uploads/c', 'text/plain', 1, ?)`, ts, ts, ts)

	store := &fakeDeleter{}
	router := chi.NewRouter()
	NewHandler(database, store).RegisterRoutes(router)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/projects/p1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	sort.Strings(store.deleted)
	if len(store.deleted) != 2 || store.deleted[0] != "uploads/a" || store.deleted[1] != "uploads/b" {
		t.Fatalf("deleted = %v", store.deleted)
	}

	// Unknown project: 404 and nothing deleted.
	store.deleted = nil
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/projects/missing", nil))
	if rec.Code != http.StatusNotFound || len(store.deleted) != 0 {
		t.Fatalf("missing project: status=%d deleted=%v", rec.Code, store.deleted)
	}

	// Nil store (R2 not configured) still deletes the project.
	nilRouter := chi.NewRouter()
	NewHandler(database, nil).RegisterRoutes(nilRouter)
	rec = httptest.NewRecorder()
	nilRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/projects/p2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("nil store: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
