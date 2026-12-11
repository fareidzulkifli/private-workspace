package orgs

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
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

func createOrg(t *testing.T, router http.Handler, name string) Organization {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"name": name})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/orgs", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create %q status=%d body=%s", name, rec.Code, rec.Body.String())
	}
	var org Organization
	if err := json.Unmarshal(rec.Body.Bytes(), &org); err != nil {
		t.Fatal(err)
	}
	return org
}

func TestCreateOrgSlugFallbackAndUniqueness(t *testing.T) {
	database := openTestDB(t)
	router := chi.NewRouter()
	NewHandler(database, nil).RegisterRoutes(router)

	fallbackRE := regexp.MustCompile(`^org-[a-z0-9]{8}$`)
	first := createOrg(t, router, "日本")
	second := createOrg(t, router, "!!!")
	if !fallbackRE.MatchString(first.Slug) || !fallbackRE.MatchString(second.Slug) {
		t.Fatalf("fallback slugs = %q, %q", first.Slug, second.Slug)
	}
	if first.Slug == second.Slug {
		t.Fatalf("fallback slugs collide: %q", first.Slug)
	}

	a := createOrg(t, router, "Acme")
	b := createOrg(t, router, "acme!")
	c := createOrg(t, router, "ACME")
	if a.Slug != "acme" || b.Slug != "acme-2" || c.Slug != "acme-3" {
		t.Fatalf("slugs = %q, %q, %q", a.Slug, b.Slug, c.Slug)
	}

	// Each slug resolves to its own organization.
	for _, org := range []Organization{first, second, a, b, c} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/orgs/by-slug/"+org.Slug, nil))
		var got Organization
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if rec.Code != http.StatusOK || got.ID != org.ID {
			t.Fatalf("by-slug %q status=%d got=%+v", org.Slug, rec.Code, got)
		}
	}
}

func TestRenameOrgSlugFallbackAndUniqueness(t *testing.T) {
	database := openTestDB(t)
	repo := NewRepository(database)
	ctx := context.Background()
	acme, err := repo.Create(ctx, "Acme", 0)
	if err != nil {
		t.Fatal(err)
	}
	other, err := repo.Create(ctx, "Other", 1)
	if err != nil {
		t.Fatal(err)
	}

	rename := func(id, name string) Organization {
		t.Helper()
		raw, _ := json.Marshal(name)
		org, err := repo.Update(ctx, id, map[string]json.RawMessage{"name": raw})
		if err != nil {
			t.Fatal(err)
		}
		return org
	}

	if got := rename(other.ID, "Acme"); got.Slug != "acme-2" {
		t.Fatalf("rename into existing slug = %q, want acme-2", got.Slug)
	}
	// Renaming to a name with the same slug keeps the organization's own slug.
	if got := rename(acme.ID, "ACME"); got.Slug != "acme" {
		t.Fatalf("rename keeping slug = %q, want acme", got.Slug)
	}
	if got := rename(acme.ID, "???"); !regexp.MustCompile(`^org-[a-z0-9]{8}$`).MatchString(got.Slug) {
		t.Fatalf("rename fallback slug = %q", got.Slug)
	}
	if got := rename(acme.ID, "Renamed Co"); got.Slug != "renamed-co" {
		t.Fatalf("rename slug = %q", got.Slug)
	}
}
