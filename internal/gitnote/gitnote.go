package gitnote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"private-workspace/internal/httputil"
)

type TreeItem struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type RawFile struct {
	ContentType string
	Body        []byte
}

// TreeResult is a repository tree listing. Truncated reports that GitHub
// returned only part of the tree because the repository is too large.
type TreeResult struct {
	Items     []TreeItem
	Truncated bool
}

const (
	// PrivateCacheControl is sent on authenticated GitNote responses.
	PrivateCacheControl = "private, no-store"

	MaxRawFileBytes = 10 << 20
	rawCSP          = "sandbox; default-src 'none'; img-src 'self' data: blob:; style-src 'unsafe-inline'; media-src 'self' blob:; object-src 'none'; base-uri 'none'; form-action 'none'"
)

type Client interface {
	Tree(ctx context.Context) ([]TreeItem, error)
	Raw(ctx context.Context, filePath string) (RawFile, error)
}

// TreeResultClient is implemented by clients that can report whether the
// tree listing was truncated.
type TreeResultClient interface {
	TreeResult(ctx context.Context) (TreeResult, error)
}

// ErrNotConfigured is returned when no GitHub token is configured.
var ErrNotConfigured = errors.New("GITHUB_PAT not configured")

// logf logs server-side diagnostics; replaced in tests.
var logf = log.Printf

// FetchTree lists the tree using TreeResult when the client supports it.
func FetchTree(ctx context.Context, client Client) (TreeResult, error) {
	if withResult, ok := client.(TreeResultClient); ok {
		result, err := withResult.TreeResult(ctx)
		if result.Items == nil {
			result.Items = []TreeItem{}
		}
		return result, err
	}
	items, err := client.Tree(ctx)
	if items == nil {
		items = []TreeItem{}
	}
	return TreeResult{Items: items}, err
}

type GitHubClient struct {
	httpClient *http.Client
	token      string
	owner      string
	repo       string
	branch     string
}

type GitHubConfig struct {
	Token  string
	Owner  string
	Repo   string
	Branch string
}

func NewGitHubClient(cfg GitHubConfig) *GitHubClient {
	if cfg.Owner == "" {
		cfg.Owner = "fareidzulkifli"
	}
	if cfg.Repo == "" {
		cfg.Repo = "BA-notes"
	}
	if cfg.Branch == "" {
		cfg.Branch = "main"
	}
	return &GitHubClient{
		httpClient: &http.Client{Timeout: 20 * time.Second},
		token:      strings.TrimSpace(cfg.Token),
		owner:      strings.TrimSpace(cfg.Owner),
		repo:       strings.TrimSpace(cfg.Repo),
		branch:     strings.TrimSpace(cfg.Branch),
	}
}

func (c *GitHubClient) Tree(ctx context.Context) ([]TreeItem, error) {
	result, err := c.TreeResult(ctx)
	if err != nil {
		return nil, err
	}
	return result.Items, nil
}

// TreeResult lists the configured branch recursively (HEAD if no branch is
// configured), so the tree matches the files Raw serves.
func (c *GitHubClient) TreeResult(ctx context.Context) (TreeResult, error) {
	if c == nil || c.token == "" {
		return TreeResult{}, ErrNotConfigured
	}
	ref := c.branch
	if ref == "" {
		ref = "HEAD"
	}
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/git/trees/%s?recursive=1", url.PathEscape(c.owner), url.PathEscape(c.repo), url.PathEscape(ref))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return TreeResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	res, err := c.httpClient.Do(req)
	if err != nil {
		return TreeResult{}, fmt.Errorf("GitHub tree API: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, res.Body)
		return TreeResult{}, upstreamError("tree", res.StatusCode, "Not found")
	}

	var payload struct {
		Truncated bool `json:"truncated"`
		Tree      []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			Size int64  `json:"size"`
		} `json:"tree"`
	}
	if err := json.NewDecoder(res.Body).Decode(&payload); err != nil {
		return TreeResult{}, fmt.Errorf("decode GitHub tree: %w", err)
	}
	tree := make([]TreeItem, 0, len(payload.Tree))
	for _, item := range payload.Tree {
		if item.Type == "blob" {
			tree = append(tree, TreeItem{Path: item.Path, Size: item.Size})
		}
	}
	if payload.Truncated {
		logf("gitnote: GitHub tree for %s/%s@%s is truncated; %d files listed", c.owner, c.repo, ref, len(tree))
	}
	return TreeResult{Items: tree, Truncated: payload.Truncated}, nil
}

func (c *GitHubClient) Raw(ctx context.Context, filePath string) (RawFile, error) {
	if c == nil || c.token == "" {
		return RawFile{}, ErrNotConfigured
	}
	normalized, err := NormalizePath(filePath)
	if err != nil {
		return RawFile{}, err
	}
	rawURL := fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s/%s",
		url.PathEscape(c.owner),
		url.PathEscape(c.repo),
		url.PathEscape(c.branch),
		escapePath(normalized),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return RawFile{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	res, err := c.httpClient.Do(req)
	if err != nil {
		return RawFile{}, fmt.Errorf("GitHub raw fetch: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, res.Body)
		return RawFile{}, upstreamError("raw", res.StatusCode, "File not found")
	}
	if res.ContentLength > MaxRawFileBytes {
		return RawFile{}, HTTPError{Status: http.StatusRequestEntityTooLarge, Message: "File too large"}
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, MaxRawFileBytes+1))
	if err != nil {
		return RawFile{}, fmt.Errorf("read GitHub raw body: %w", err)
	}
	if int64(len(body)) > MaxRawFileBytes {
		return RawFile{}, HTTPError{Status: http.StatusRequestEntityTooLarge, Message: "File too large"}
	}
	return RawFile{ContentType: ContentType(normalized), Body: body}, nil
}

type HTTPError struct {
	Status  int
	Message string
}

func (e HTTPError) Error() string {
	return e.Message
}

// upstreamError converts a non-2xx GitHub status into an error that is safe
// to show to clients. GitHub's 401/403/429 must not reach the browser, where
// they would look like the user's own session expiring.
func upstreamError(operation string, status int, notFoundMessage string) HTTPError {
	if status == http.StatusNotFound {
		return HTTPError{Status: http.StatusNotFound, Message: notFoundMessage}
	}
	logf("gitnote: GitHub %s request failed with status %d", operation, status)
	return HTTPError{Status: http.StatusBadGateway, Message: "GitHub request failed"}
}

type Handler struct {
	client Client
}

func NewHandler(client Client) *Handler {
	return &Handler{client: client}
}

func (h *Handler) RegisterRoutes(r chi.Router) {
	r.Get("/api/gitnote/tree", h.Tree)
	r.Get("/api/gitnote/raw", h.Raw)
}

func (h *Handler) Tree(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", PrivateCacheControl)
	if h.client == nil {
		httputil.WriteError(w, http.StatusInternalServerError, "GITHUB_PAT not configured")
		return
	}
	result, err := FetchTree(r.Context(), h.client)
	if err != nil {
		writeGitNoteError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, TreeResponse{Tree: result.Items, Truncated: result.Truncated})
}

// TreeResponse is the JSON body of tree endpoints.
type TreeResponse struct {
	Tree      []TreeItem `json:"tree"`
	Truncated bool       `json:"truncated"`
}

func (h *Handler) Raw(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", PrivateCacheControl)
	if h.client == nil {
		httputil.WriteError(w, http.StatusInternalServerError, "GITHUB_PAT not configured")
		return
	}
	// Query() has already percent-decoded the value once; it is validated as-is.
	filePath := r.URL.Query().Get("path")
	normalized, err := NormalizePath(filePath)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "Invalid path")
		return
	}
	SetRawSecurityHeaders(w)
	file, err := h.client.Raw(r.Context(), normalized)
	if err != nil {
		writeGitNoteError(w, err)
		return
	}
	WriteRaw(w, normalized, file)
}

// WriteRaw writes a file for an authenticated GitNote response.
func WriteRaw(w http.ResponseWriter, filePath string, file RawFile) {
	WriteRawWithCacheControl(w, filePath, file, PrivateCacheControl)
}

// WriteRawWithCacheControl writes a file with the given Cache-Control value.
func WriteRawWithCacheControl(w http.ResponseWriter, filePath string, file RawFile, cacheControl string) {
	normalized, err := NormalizePath(filePath)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "Invalid path")
		return
	}
	SetRawSecurityHeaders(w)
	if int64(len(file.Body)) > MaxRawFileBytes {
		httputil.WriteError(w, http.StatusRequestEntityTooLarge, "File too large")
		return
	}
	contentType := file.ContentType
	if strings.TrimSpace(contentType) == "" {
		contentType = ContentType(normalized)
	}
	if IsActiveBrowserFormat(normalized) {
		contentType = "text/plain; charset=utf-8"
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
			"filename": safeAttachmentFilename(normalized),
		}))
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(file.Body)
}

func SetRawSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", rawCSP)
}

// NormalizePath validates a repository-relative file path. The value must
// already be decoded exactly once (e.g. by url.Values.Get); it is NOT
// percent-decoded again, so a file literally named "100% plan.md" or
// "a%20b.png" is addressed by exactly that name.
func NormalizePath(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("empty path")
	}
	if strings.HasPrefix(value, "/") || strings.Contains(value, "\\") {
		return "", errors.New("invalid path")
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", errors.New("invalid path")
		}
	}
	cleaned := path.Clean(value)
	if cleaned == "." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") || cleaned != value {
		return "", errors.New("invalid path")
	}
	return cleaned, nil
}

func PathWithinPrefix(filePath string, prefix string) bool {
	if filePath == prefix {
		return true
	}
	return strings.HasPrefix(filePath, strings.TrimSuffix(prefix, "/")+"/")
}

func FilterTree(tree []TreeItem, prefix string) []TreeItem {
	filtered := make([]TreeItem, 0, len(tree))
	for _, item := range tree {
		if PathWithinPrefix(item.Path, prefix) {
			filtered = append(filtered, item)
		}
	}
	if filtered == nil {
		filtered = []TreeItem{}
	}
	return filtered
}

func ContentType(filePath string) string {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(filePath), "."))
	switch ext {
	case "pdf":
		return "application/pdf"
	case "md", "txt", "js", "ts", "py":
		return "text/plain; charset=utf-8"
	case "json":
		return "application/json; charset=utf-8"
	case "html":
		return "text/html; charset=utf-8"
	case "css":
		return "text/css; charset=utf-8"
	case "docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case "doc":
		return "application/msword"
	case "xlsx", "xlxs":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case "xls":
		return "application/vnd.ms-excel"
	case "png":
		return "image/png"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	case "svg":
		return "image/svg+xml"
	case "ico":
		return "image/x-icon"
	default:
		if typ := mime.TypeByExtension("." + ext); typ != "" {
			return typ
		}
		return "application/octet-stream"
	}
}

func IsActiveBrowserFormat(filePath string) bool {
	switch strings.ToLower(strings.TrimPrefix(path.Ext(filePath), ".")) {
	case "html", "htm", "xhtml", "svg", "xml":
		return true
	default:
		return false
	}
}

func writeGitNoteError(w http.ResponseWriter, err error) {
	var httpErr HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.Status {
		case http.StatusNotFound, http.StatusRequestEntityTooLarge, http.StatusBadGateway:
			httputil.WriteError(w, httpErr.Status, httpErr.Message)
		default:
			// Never pass other upstream statuses (401/403/429) through.
			logf("gitnote: upstream error status=%d message=%q", httpErr.Status, httpErr.Message)
			httputil.WriteError(w, http.StatusBadGateway, "GitHub request failed")
		}
		return
	}
	if errors.Is(err, ErrNotConfigured) {
		httputil.WriteError(w, http.StatusInternalServerError, "GITHUB_PAT not configured")
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		httputil.WriteError(w, http.StatusGatewayTimeout, "GitHub request timed out")
		return
	}
	logf("gitnote: GitHub request error: %v", err)
	httputil.WriteError(w, http.StatusBadGateway, "GitHub request failed")
}

func safeAttachmentFilename(filePath string) string {
	name := path.Base(filePath)
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "download"
	}
	return name
}

func escapePath(value string) string {
	parts := strings.Split(value, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}
