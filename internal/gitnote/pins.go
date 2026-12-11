package gitnote

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"private-workspace/internal/httputil"
	"private-workspace/internal/shared"
)

// Pin is a GitNote file the admin pinned to the top of the file explorer.
type Pin struct {
	Path      string `json:"path"`
	CreatedAt string `json:"created_at"`
}

// PinsHandler stores pinned GitNote file paths in SQLite so pins follow the
// admin across devices.
type PinsHandler struct {
	db shared.SQLer
}

func NewPinsHandler(db shared.SQLer) *PinsHandler {
	return &PinsHandler{db: db}
}

func (h *PinsHandler) RegisterRoutes(r chi.Router) {
	r.Get("/api/gitnote/pins", h.List)
	r.Post("/api/gitnote/pins", h.Create)
	r.Delete("/api/gitnote/pins", h.Delete)
}

func (h *PinsHandler) List(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", PrivateCacheControl)
	rows, err := h.db.QueryContext(r.Context(), `SELECT path, created_at FROM gitnote_pins ORDER BY created_at, rowid`)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "Unable to load pins")
		return
	}
	defer rows.Close()
	pins := []Pin{}
	for rows.Next() {
		var pin Pin
		if err := rows.Scan(&pin.Path, &pin.CreatedAt); err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "Unable to load pins")
			return
		}
		pins = append(pins, pin)
	}
	if err := rows.Err(); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "Unable to load pins")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, pins)
}

func (h *PinsHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := httputil.DecodeJSON(r, 1<<14, &req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "Invalid input")
		return
	}
	path, err := normalizePinPath(req.Path)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "Invalid path")
		return
	}
	pin := Pin{Path: path, CreatedAt: shared.Now()}
	if _, err := h.db.ExecContext(r.Context(),
		`INSERT INTO gitnote_pins (path, created_at) VALUES (?, ?) ON CONFLICT(path) DO NOTHING`,
		pin.Path, pin.CreatedAt); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "Unable to pin file")
		return
	}
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT created_at FROM gitnote_pins WHERE path = ?`, pin.Path).Scan(&pin.CreatedAt); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "Unable to pin file")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, pin)
}

func (h *PinsHandler) Delete(w http.ResponseWriter, r *http.Request) {
	path, err := normalizePinPath(r.URL.Query().Get("path"))
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "Invalid path")
		return
	}
	if _, err := h.db.ExecContext(r.Context(), `DELETE FROM gitnote_pins WHERE path = ?`, path); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "Unable to unpin file")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func normalizePinPath(value string) (string, error) {
	if len(value) > 1024 {
		return "", errors.New("path too long")
	}
	return NormalizePath(strings.TrimSpace(value))
}
