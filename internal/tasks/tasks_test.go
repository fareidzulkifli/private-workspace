package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"private-workspace/internal/db"
)

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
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

func seedProject(t *testing.T, database *db.DB, orgID, projectID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := database.ExecContext(ctx, `INSERT OR IGNORE INTO organizations (id, name, slug, created_at) VALUES (?, ?, ?, ?)`, orgID, orgID, orgID, "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `INSERT INTO projects (id, org_id, name, created_at) VALUES (?, ?, ?, ?)`, projectID, orgID, projectID, "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
}

type fakeStore struct {
	deleted []string
	fail    bool
}

func (f *fakeStore) PresignGetObject(ctx context.Context, key string, expires time.Duration) (string, error) {
	return "https://r2.example/" + key, nil
}

func (f *fakeStore) DeleteObject(ctx context.Context, key string) error {
	f.deleted = append(f.deleted, key)
	if f.fail {
		return errors.New("boom")
	}
	return nil
}

func newTestRouter(database *db.DB, store ObjectStore) http.Handler {
	r := chi.NewRouter()
	NewHandler(database, store).RegisterRoutes(r)
	return r
}

func do(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeTask(t *testing.T, rec *httptest.ResponseRecorder) Task {
	t.Helper()
	var task Task
	if err := json.Unmarshal(rec.Body.Bytes(), &task); err != nil {
		t.Fatalf("decode task: %v body=%s", err, rec.Body.String())
	}
	return task
}

// wholeTaskPatch mimics the task modal, which PATCHes {...task, status}.
func wholeTaskPatch(t *testing.T, task Task, status string) map[string]any {
	t.Helper()
	raw, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	body["status"] = status
	return body
}

func TestUpdateStatusChangeIgnoresStaleCompletedAt(t *testing.T) {
	database := openTestDB(t)
	seedProject(t, database, "org1", "proj1")
	router := newTestRouter(database, nil)

	created := do(t, router, http.MethodPost, "/api/tasks", map[string]any{"summary": "Ship", "project_id": "proj1"})
	if created.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", created.Code, created.Body.String())
	}
	task := decodeTask(t, created)
	if task.Status != "In Progress" || task.CompletedAt != nil {
		t.Fatalf("unexpected new task: %+v", task)
	}

	// In Progress -> Done with completed_at: null in the body.
	rec := do(t, router, http.MethodPatch, "/api/tasks/"+task.ID, wholeTaskPatch(t, task, "Done"))
	if rec.Code != http.StatusOK {
		t.Fatalf("In Progress->Done status=%d body=%s", rec.Code, rec.Body.String())
	}
	done := decodeTask(t, rec)
	if done.Status != "Done" || done.CompletedAt == nil {
		t.Fatalf("done task = %+v", done)
	}

	// Done -> In Progress with the old completed_at still in the body.
	rec = do(t, router, http.MethodPatch, "/api/tasks/"+task.ID, wholeTaskPatch(t, done, "In Progress"))
	if rec.Code != http.StatusOK {
		t.Fatalf("Done->In Progress status=%d body=%s", rec.Code, rec.Body.String())
	}
	reopened := decodeTask(t, rec)
	if reopened.Status != "In Progress" || reopened.CompletedAt != nil {
		t.Fatalf("reopened task = %+v", reopened)
	}
}

func TestUpdateUnchangedStatusStillValidatesCompletedAt(t *testing.T) {
	database := openTestDB(t)
	seedProject(t, database, "org1", "proj1")
	router := newTestRouter(database, nil)
	task := decodeTask(t, do(t, router, http.MethodPost, "/api/tasks", map[string]any{"summary": "Ship", "project_id": "proj1", "status": "Done"}))

	// Whole-task patch with unchanged status keeps the stored completed_at.
	rec := do(t, router, http.MethodPatch, "/api/tasks/"+task.ID, wholeTaskPatch(t, task, "Done"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := decodeTask(t, rec); got.CompletedAt == nil || *got.CompletedAt != *task.CompletedAt {
		t.Fatalf("completed_at changed: %v -> %v", task.CompletedAt, got.CompletedAt)
	}

	// Clearing completed_at while the status stays Done is still rejected.
	rec = do(t, router, http.MethodPatch, "/api/tasks/"+task.ID, map[string]any{"status": "Done", "completed_at": nil})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func createAttachment(t *testing.T, router http.Handler, taskID, key string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, router, http.MethodPost, "/api/tasks/"+taskID+"/attachments", map[string]any{
		"filename": "a.png", "r2_key": key, "mime_type": "image/png", "size_bytes": 10,
	})
}

func TestCreateAttachmentRejectsForeignKeys(t *testing.T) {
	database := openTestDB(t)
	seedProject(t, database, "org1", "proj1")
	router := newTestRouter(database, &fakeStore{})
	task := decodeTask(t, do(t, router, http.MethodPost, "/api/tasks", map[string]any{"summary": "Ship", "project_id": "proj1"}))

	for _, key := range []string{
		"backups/daily/private-workspace.db.gz",
		"uploads/",
		"uploads/../backups/x",
		"uploads/a/b",
		"uploads/..",
		"/uploads/x",
		"uploads/x y",
	} {
		if rec := createAttachment(t, router, task.ID, key); rec.Code != http.StatusBadRequest {
			t.Errorf("key %q accepted: status=%d body=%s", key, rec.Code, rec.Body.String())
		}
	}
	if rec := createAttachment(t, router, task.ID, "uploads/0b5c7f2e-1a2b-4c3d-9e8f-001122334455.png"); rec.Code != http.StatusCreated {
		t.Fatalf("valid key rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestDeleteAttachmentRequiresMatchingTask(t *testing.T) {
	database := openTestDB(t)
	seedProject(t, database, "org1", "proj1")
	store := &fakeStore{}
	router := newTestRouter(database, store)
	taskA := decodeTask(t, do(t, router, http.MethodPost, "/api/tasks", map[string]any{"summary": "A", "project_id": "proj1"}))
	taskB := decodeTask(t, do(t, router, http.MethodPost, "/api/tasks", map[string]any{"summary": "B", "project_id": "proj1"}))
	rec := createAttachment(t, router, taskA.ID, "uploads/one.png")
	var attachment Attachment
	if err := json.Unmarshal(rec.Body.Bytes(), &attachment); err != nil {
		t.Fatal(err)
	}

	rec = do(t, router, http.MethodDelete, "/api/tasks/"+taskB.ID+"/attachments?attachment_id="+attachment.ID, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-task delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(store.deleted) != 0 {
		t.Fatalf("object deleted via wrong task: %v", store.deleted)
	}

	rec = do(t, router, http.MethodDelete, "/api/tasks/"+taskA.ID+"/attachments?attachment_id="+attachment.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(store.deleted) != 1 || store.deleted[0] != "uploads/one.png" {
		t.Fatalf("deleted = %v", store.deleted)
	}
}

func TestDeleteTaskDeletesAttachmentObjects(t *testing.T) {
	database := openTestDB(t)
	seedProject(t, database, "org1", "proj1")
	store := &fakeStore{fail: true} // failures are logged, not returned
	router := newTestRouter(database, store)
	task := decodeTask(t, do(t, router, http.MethodPost, "/api/tasks", map[string]any{"summary": "A", "project_id": "proj1"}))
	other := decodeTask(t, do(t, router, http.MethodPost, "/api/tasks", map[string]any{"summary": "B", "project_id": "proj1"}))
	createAttachment(t, router, task.ID, "uploads/one.png")
	createAttachment(t, router, task.ID, "uploads/two.pdf")
	createAttachment(t, router, task.ID, "uploads/shared.txt")
	createAttachment(t, router, other.ID, "uploads/shared.txt")

	rec := do(t, router, http.MethodDelete, "/api/tasks/"+task.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	sort.Strings(store.deleted)
	if len(store.deleted) != 2 || store.deleted[0] != "uploads/one.png" || store.deleted[1] != "uploads/two.pdf" {
		t.Fatalf("deleted = %v (shared key must be kept)", store.deleted)
	}
	var count int
	if err := database.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM task_attachments WHERE task_id = ?", task.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("attachment rows left = %d", count)
	}

	// Without an object store the delete still succeeds.
	nilRouter := newTestRouter(database, nil)
	if rec := do(t, nilRouter, http.MethodDelete, "/api/tasks/"+other.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete without store status=%d", rec.Code)
	}
	if rec := do(t, nilRouter, http.MethodDelete, "/api/tasks/"+other.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("second delete status=%d", rec.Code)
	}
}
