package gitnote

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"private-workspace/internal/db"
)

func newPinsRouter(t *testing.T) http.Handler {
	t.Helper()
	database, err := db.Open(context.Background(), db.Config{
		Path:          filepath.Join(t.TempDir(), "pins.db"),
		MigrationsDir: filepath.Join("..", "..", "migrations"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	r := chi.NewRouter()
	NewPinsHandler(database).RegisterRoutes(r)
	return r
}

func doPins(t *testing.T, h http.Handler, method, target, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func listPins(t *testing.T, h http.Handler) []Pin {
	t.Helper()
	code, body := doPins(t, h, http.MethodGet, "/api/gitnote/pins", "")
	if code != http.StatusOK {
		t.Fatalf("list: %d %s", code, body)
	}
	var pins []Pin
	if err := json.Unmarshal([]byte(body), &pins); err != nil {
		t.Fatal(err)
	}
	return pins
}

func TestPinsCreateListDelete(t *testing.T) {
	h := newPinsRouter(t)
	if pins := listPins(t, h); len(pins) != 0 {
		t.Fatalf("expected no pins, got %v", pins)
	}
	for _, p := range []string{"notes/a.md", "Projects/100% plan #1.docx", "notes/a.md"} {
		body, _ := json.Marshal(map[string]string{"path": p})
		if code, out := doPins(t, h, http.MethodPost, "/api/gitnote/pins", string(body)); code != http.StatusOK {
			t.Fatalf("pin %q: %d %s", p, code, out)
		}
	}
	pins := listPins(t, h)
	if len(pins) != 2 || pins[0].Path != "notes/a.md" || pins[1].Path != "Projects/100% plan #1.docx" {
		t.Fatalf("unexpected pins: %+v", pins)
	}
	target := "/api/gitnote/pins?path=" + url.QueryEscape("Projects/100% plan #1.docx")
	if code, out := doPins(t, h, http.MethodDelete, target, ""); code != http.StatusOK {
		t.Fatalf("unpin: %d %s", code, out)
	}
	if pins := listPins(t, h); len(pins) != 1 || pins[0].Path != "notes/a.md" {
		t.Fatalf("unexpected pins after delete: %+v", pins)
	}
}

func TestPinsRejectInvalidPaths(t *testing.T) {
	h := newPinsRouter(t)
	for _, p := range []string{"", "../secret.md", "/abs.md", "a//b.md", `a\b.md`, strings.Repeat("a", 1100)} {
		body, _ := json.Marshal(map[string]string{"path": p})
		if code, _ := doPins(t, h, http.MethodPost, "/api/gitnote/pins", string(body)); code != http.StatusBadRequest {
			t.Fatalf("path %q: expected 400, got %d", p, code)
		}
	}
	if code, _ := doPins(t, h, http.MethodDelete, "/api/gitnote/pins?path=..%2Fx", ""); code != http.StatusBadRequest {
		t.Fatalf("delete invalid path: expected 400, got %d", code)
	}
}
