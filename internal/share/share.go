package share

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"private-workspace/internal/db"
	"private-workspace/internal/gitnote"
	"private-workspace/internal/httputil"
	"private-workspace/internal/security"
	"private-workspace/internal/shared"
)

const (
	shareTokenRandomBytes = 12
	shareSlugMaxLength    = 48
	publicShareRateLimit  = 120
	publicShareRateWindow = time.Minute
	downloadMaxFiles      = 64
	downloadMaxBytes      = 50 << 20

	// publicCacheControl is sent on public share responses. It is private so
	// shared caches (CDN/Nginx) never store shared notes, which keeps
	// revocation effective; browsers may reuse a response for 60 seconds.
	publicCacheControl = "private, max-age=60"

	publicShareNotFound   = "Share not found"
	publicFileNotFound    = "File not found"
	publicShareLoadFailed = "Unable to load shared notes"
)

// validationError carries a message that is safe to return to the client.
type validationError struct {
	message string
}

func (e validationError) Error() string { return e.message }

func invalidInput(message string) error { return validationError{message: message} }

var (
	htmlMediaTagPattern   = regexp.MustCompile(`(?is)<(?:img|video|audio|source)\b[^>]*>`)
	htmlMediaAttrPattern  = regexp.MustCompile(`(?is)\s(?:src|poster)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
	markdownRefDefPattern = regexp.MustCompile(`(?m)^\s{0,3}\[([^\]\n]+)\]:\s*(<[^>\n]+>|[^\s\n]+)`)
	markdownRefUsePattern = regexp.MustCompile(`!?\[[^\]\n]*\]\[([^\]\n]+)\]`)
	wikiEmbedPattern      = regexp.MustCompile(`!\[\[([^\]\n]+)\]\]`)
)

type GitNoteShare struct {
	ID         string  `json:"id"`
	PathPrefix string  `json:"pathPrefix"`
	Title      *string `json:"title"`
	CreatedAt  string  `json:"createdAt"`
	UpdatedAt  string  `json:"updatedAt"`
	RevokedAt  *string `json:"revokedAt,omitempty"`
	ExpiresAt  *string `json:"expiresAt"`
}

type CreateGitNoteShareResponse struct {
	GitNoteShare
	URL   string `json:"url"`
	Token string `json:"token"`
}

type Repository struct {
	db *db.DB
}

func NewRepository(database *db.DB) *Repository {
	return &Repository{db: database}
}

func (r *Repository) ListGitNoteShares(ctx context.Context) ([]GitNoteShare, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, path_prefix, title, created_at, updated_at, revoked_at, expires_at
		FROM gitnote_shares
		ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("list gitnote shares: %w", err)
	}
	defer rows.Close()
	var shares []GitNoteShare
	for rows.Next() {
		share, err := scanGitNoteShare(rows)
		if err != nil {
			return nil, err
		}
		shares = append(shares, share)
	}
	if shares == nil {
		shares = []GitNoteShare{}
	}
	return shares, rows.Err()
}

func (r *Repository) CreateGitNoteShare(ctx context.Context, req createRequest) (CreateGitNoteShareResponse, error) {
	pathPrefix, err := cleanPrefix(req.PathPrefix)
	if err != nil {
		return CreateGitNoteShareResponse{}, err
	}
	title := trimOptional(req.Title)
	expiresAt, err := parseExpiresAt(req.ExpiresAt)
	if err != nil {
		return CreateGitNoteShareResponse{}, err
	}
	token, err := newShareToken(title, pathPrefix)
	if err != nil {
		return CreateGitNoteShareResponse{}, err
	}
	now := shared.Now()
	share := GitNoteShare{
		ID:         shared.NewID(),
		PathPrefix: pathPrefix,
		Title:      title,
		CreatedAt:  now,
		UpdatedAt:  now,
		ExpiresAt:  expiresAt,
	}
	err = r.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO gitnote_shares
			(id, token_hash, path_prefix, title, created_at, updated_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			share.ID,
			shared.TokenHash(token),
			share.PathPrefix,
			shared.NullString(share.Title),
			share.CreatedAt,
			share.UpdatedAt,
			shared.NullString(share.ExpiresAt),
		)
		if err != nil {
			return fmt.Errorf("create gitnote share: %w", err)
		}
		return nil
	})
	if err != nil {
		return CreateGitNoteShareResponse{}, err
	}
	return CreateGitNoteShareResponse{
		GitNoteShare: share,
		URL:          "/share/" + token,
		Token:        token,
	}, nil
}

func (r *Repository) UpdateGitNoteShare(ctx context.Context, id string, patch map[string]json.RawMessage) (GitNoteShare, error) {
	current, err := r.getGitNoteShareByID(ctx, id)
	if err != nil {
		return GitNoteShare{}, err
	}
	if raw, ok := patch["pathPrefix"]; ok {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return GitNoteShare{}, invalidInput("pathPrefix must be a string")
		}
		current.PathPrefix, err = cleanPrefix(value)
		if err != nil {
			return GitNoteShare{}, err
		}
	}
	if raw, ok := patch["title"]; ok {
		var value *string
		if string(raw) != "null" {
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				return GitNoteShare{}, invalidInput("title must be a string or null")
			}
			value = &text
		}
		current.Title = trimOptional(value)
	}
	if raw, ok := patch["expiresAt"]; ok {
		var value *string
		if string(raw) != "null" {
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				return GitNoteShare{}, invalidInput("expiresAt must be a string or null")
			}
			value = &text
		}
		current.ExpiresAt, err = parseExpiresAt(value)
		if err != nil {
			return GitNoteShare{}, err
		}
	}
	if raw, ok := patch["revoked"]; ok {
		var revoked bool
		if err := json.Unmarshal(raw, &revoked); err != nil {
			return GitNoteShare{}, invalidInput("revoked must be a boolean")
		}
		if revoked {
			now := shared.Now()
			current.RevokedAt = &now
		} else {
			current.RevokedAt = nil
		}
	}
	current.UpdatedAt = shared.Now()
	result, err := r.db.ExecContext(ctx, `UPDATE gitnote_shares
		SET path_prefix = ?, title = ?, updated_at = ?, revoked_at = ?, expires_at = ?
		WHERE id = ?`,
		current.PathPrefix,
		shared.NullString(current.Title),
		current.UpdatedAt,
		shared.NullString(current.RevokedAt),
		shared.NullString(current.ExpiresAt),
		current.ID,
	)
	if err != nil {
		return GitNoteShare{}, fmt.Errorf("update gitnote share: %w", err)
	}
	if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
		return GitNoteShare{}, shared.ErrNotFound
	}
	return r.getGitNoteShareByID(ctx, id)
}

func (r *Repository) RevokeGitNoteShare(ctx context.Context, id string) error {
	now := shared.Now()
	result, err := r.db.ExecContext(ctx, `UPDATE gitnote_shares
		SET revoked_at = ?, updated_at = ?
		WHERE id = ?`, now, now, id)
	if err != nil {
		return fmt.Errorf("revoke gitnote share: %w", err)
	}
	if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
		return shared.ErrNotFound
	}
	return nil
}

func (r *Repository) ActiveByToken(ctx context.Context, token string) (GitNoteShare, error) {
	var share GitNoteShare
	var title, revokedAt, expiresAt sql.NullString
	err := r.db.QueryRowContext(ctx, `SELECT id, path_prefix, title, created_at, updated_at, revoked_at, expires_at
		FROM gitnote_shares
		WHERE token_hash = ?`, shared.TokenHash(strings.TrimSpace(token))).
		Scan(&share.ID, &share.PathPrefix, &title, &share.CreatedAt, &share.UpdatedAt, &revokedAt, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return GitNoteShare{}, shared.ErrNotFound
	}
	if err != nil {
		return GitNoteShare{}, fmt.Errorf("get gitnote share: %w", err)
	}
	share.Title = shared.FromNullString(title)
	share.RevokedAt = shared.FromNullString(revokedAt)
	share.ExpiresAt = shared.FromNullString(expiresAt)
	if share.RevokedAt != nil || isExpired(share.ExpiresAt) {
		return GitNoteShare{}, shared.ErrNotFound
	}
	return share, nil
}

func (r *Repository) getGitNoteShareByID(ctx context.Context, id string) (GitNoteShare, error) {
	var share GitNoteShare
	var title, revokedAt, expiresAt sql.NullString
	err := r.db.QueryRowContext(ctx, `SELECT id, path_prefix, title, created_at, updated_at, revoked_at, expires_at
		FROM gitnote_shares
		WHERE id = ?`, id).
		Scan(&share.ID, &share.PathPrefix, &title, &share.CreatedAt, &share.UpdatedAt, &revokedAt, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return GitNoteShare{}, shared.ErrNotFound
	}
	if err != nil {
		return GitNoteShare{}, fmt.Errorf("get gitnote share: %w", err)
	}
	share.Title = shared.FromNullString(title)
	share.RevokedAt = shared.FromNullString(revokedAt)
	share.ExpiresAt = shared.FromNullString(expiresAt)
	return share, nil
}

type Handler struct {
	repo          *Repository
	client        gitnote.Client
	publicLimiter *security.RequestLimiter
	logger        *log.Logger
}

type HandlerOptions struct {
	PublicLimiter *security.RequestLimiter
	// Logger receives server-side error details; defaults to log.Default().
	Logger *log.Logger
}

func NewHandler(database *db.DB, client gitnote.Client) *Handler {
	return NewHandlerWithOptions(database, client, HandlerOptions{})
}

func NewHandlerWithOptions(database *db.DB, client gitnote.Client, opts HandlerOptions) *Handler {
	limiter := opts.PublicLimiter
	if limiter == nil {
		limiter = security.NewRequestLimiter(publicShareRateLimit, publicShareRateWindow)
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}
	return &Handler{repo: NewRepository(database), client: client, publicLimiter: limiter, logger: logger}
}

func (h *Handler) logf(r *http.Request, format string, args ...any) {
	if h.logger == nil {
		return
	}
	h.logger.Printf("share: request_id=%s "+format, append([]any{httputil.RequestID(r)}, args...)...)
}

func (h *Handler) RegisterRoutes(r chi.Router) {
	r.Get("/api/shares/gitnote", h.ListGitNoteShares)
	r.Post("/api/shares/gitnote", h.CreateGitNoteShare)
	r.Patch("/api/shares/gitnote/{id}", h.UpdateGitNoteShare)
	r.Delete("/api/shares/gitnote/{id}", h.RevokeGitNoteShare)
	r.Get("/api/share/gitnote/{token}", h.GetPublicShare)
	r.Get("/api/share/gitnote/{token}/tree", h.PublicTree)
	r.Get("/api/share/gitnote/{token}/raw", h.PublicRaw)
	r.Get("/api/share/gitnote/{token}/download", h.PublicDownload)
}

func (h *Handler) ListGitNoteShares(w http.ResponseWriter, r *http.Request) {
	shares, err := h.repo.ListGitNoteShares(r.Context())
	if err != nil {
		h.writeShareError(w, r, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, shares)
}

func (h *Handler) CreateGitNoteShare(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if err := httputil.DecodeJSON(r, 1<<20, &req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "Invalid input")
		return
	}
	resp, err := h.repo.CreateGitNoteShare(r.Context(), req)
	if err != nil {
		h.writeShareError(w, r, err)
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, resp)
}

func (h *Handler) UpdateGitNoteShare(w http.ResponseWriter, r *http.Request) {
	var patch map[string]json.RawMessage
	if err := httputil.DecodeJSON(r, 1<<20, &patch); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "Invalid input")
		return
	}
	share, err := h.repo.UpdateGitNoteShare(r.Context(), chi.URLParam(r, "id"), patch)
	if err != nil {
		h.writeShareError(w, r, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, share)
}

func (h *Handler) RevokeGitNoteShare(w http.ResponseWriter, r *http.Request) {
	if err := h.repo.RevokeGitNoteShare(r.Context(), chi.URLParam(r, "id")); err != nil {
		h.writeShareError(w, r, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (h *Handler) GetPublicShare(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	if !h.allowPublicShareRequest(w, r, token) {
		return
	}
	share, err := h.repo.ActiveByToken(r.Context(), token)
	if err != nil {
		h.writePublicShareError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", publicCacheControl)
	httputil.WriteJSON(w, http.StatusOK, share)
}

func (h *Handler) PublicTree(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	if !h.allowPublicShareRequest(w, r, token) {
		return
	}
	share, err := h.repo.ActiveByToken(r.Context(), token)
	if err != nil {
		h.writePublicShareError(w, r, err)
		return
	}
	if h.client == nil {
		h.logf(r, "public tree: GitHub client not configured")
		httputil.WriteError(w, http.StatusInternalServerError, publicShareLoadFailed)
		return
	}
	tree, err := gitnote.FetchTree(r.Context(), h.client)
	if err != nil {
		var httpErr gitnote.HTTPError
		if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
			httputil.WriteError(w, http.StatusNotFound, publicShareNotFound)
			return
		}
		h.logf(r, "public tree failed: %v", err)
		httputil.WriteError(w, http.StatusBadGateway, publicShareLoadFailed)
		return
	}
	w.Header().Set("Cache-Control", publicCacheControl)
	httputil.WriteJSON(w, http.StatusOK, gitnote.TreeResponse{
		Tree:      gitnote.FilterTree(tree.Items, share.PathPrefix),
		Truncated: tree.Truncated,
	})
}

func (h *Handler) PublicRaw(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	if !h.allowPublicShareRequest(w, r, token) {
		return
	}
	share, err := h.repo.ActiveByToken(r.Context(), token)
	if err != nil {
		h.writePublicShareError(w, r, err)
		return
	}
	filePath, err := gitnote.NormalizePath(r.URL.Query().Get("path"))
	if err != nil || !h.publicPathAllowed(r.Context(), share, filePath, r.URL.Query().Get("from")) {
		httputil.NotFound(w, r)
		return
	}
	gitnote.SetRawSecurityHeaders(w)
	if h.client == nil {
		h.logf(r, "public raw: GitHub client not configured")
		httputil.WriteError(w, http.StatusInternalServerError, publicShareLoadFailed)
		return
	}
	file, err := h.client.Raw(r.Context(), filePath)
	if err != nil {
		h.writePublicRawError(w, r, err)
		return
	}
	gitnote.WriteRawWithCacheControl(w, filePath, file, publicCacheControl)
}

func (h *Handler) PublicDownload(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	if !h.allowPublicShareRequest(w, r, token) {
		return
	}
	share, err := h.repo.ActiveByToken(r.Context(), token)
	if err != nil {
		h.writePublicShareError(w, r, err)
		return
	}
	filePathValue := r.URL.Query().Get("path")
	if strings.TrimSpace(filePathValue) == "" {
		filePathValue = share.PathPrefix
	}
	filePath, err := gitnote.NormalizePath(filePathValue)
	if err != nil || !gitnote.PathWithinPrefix(filePath, share.PathPrefix) {
		httputil.NotFound(w, r)
		return
	}
	if h.client == nil {
		h.logf(r, "public download: GitHub client not configured")
		httputil.WriteError(w, http.StatusInternalServerError, publicShareLoadFailed)
		return
	}
	file, err := h.client.Raw(r.Context(), filePath)
	if err != nil {
		h.writePublicRawError(w, r, err)
		return
	}
	if !isMarkdownPath(filePath) {
		writeAttachment(w, filePath, file)
		return
	}
	if err := h.writeMarkdownBundle(w, r, filePath, file.Body); err != nil {
		h.writePublicRawError(w, r, err)
	}
}

func (h *Handler) publicPathAllowed(ctx context.Context, share GitNoteShare, filePath string, fromValue string) bool {
	if gitnote.PathWithinPrefix(filePath, share.PathPrefix) {
		return true
	}
	if h.client == nil || !isMediaDependencyPath(filePath) {
		return false
	}

	fromPath := share.PathPrefix
	if strings.TrimSpace(fromValue) != "" {
		normalized, err := gitnote.NormalizePath(fromValue)
		if err != nil {
			return false
		}
		fromPath = normalized
	}
	if !isMarkdownPath(fromPath) || !gitnote.PathWithinPrefix(fromPath, share.PathPrefix) {
		return false
	}
	return h.markdownReferencesPath(ctx, fromPath, filePath)
}

func (h *Handler) markdownReferencesPath(ctx context.Context, markdownPath string, targetPath string) bool {
	file, err := h.client.Raw(ctx, markdownPath)
	if err != nil {
		return false
	}
	for _, dependency := range markdownDependencyPaths(markdownPath, file.Body) {
		if dependency == targetPath {
			return true
		}
	}
	return false
}

type bundleFile struct {
	Path string
	Body []byte
}

func (h *Handler) writeMarkdownBundle(w http.ResponseWriter, r *http.Request, markdownPath string, markdownBody []byte) error {
	files := []bundleFile{{Path: markdownPath, Body: markdownBody}}
	totalBytes := len(markdownBody)
	seen := map[string]bool{markdownPath: true}

	for _, dependency := range markdownDependencyPaths(markdownPath, markdownBody) {
		if seen[dependency] {
			continue
		}
		if len(files) >= downloadMaxFiles {
			return gitnote.HTTPError{Status: http.StatusRequestEntityTooLarge, Message: "Download bundle too large"}
		}
		dependencyFile, err := h.client.Raw(r.Context(), dependency)
		if err != nil {
			var httpErr gitnote.HTTPError
			if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
				continue
			}
			return err
		}
		totalBytes += len(dependencyFile.Body)
		if totalBytes > downloadMaxBytes {
			return gitnote.HTTPError{Status: http.StatusRequestEntityTooLarge, Message: "Download bundle too large"}
		}
		files = append(files, bundleFile{Path: dependency, Body: dependencyFile.Body})
		seen[dependency] = true
	}

	var buf bytes.Buffer
	zipWriter := zip.NewWriter(&buf)
	for _, file := range files {
		header := &zip.FileHeader{
			Name:   file.Path,
			Method: zip.Deflate,
		}
		header.SetModTime(time.Now().UTC())
		entry, err := zipWriter.CreateHeader(header)
		if err != nil {
			_ = zipWriter.Close()
			return err
		}
		if _, err := entry.Write(file.Body); err != nil {
			_ = zipWriter.Close()
			return err
		}
	}
	if err := zipWriter.Close(); err != nil {
		return err
	}

	filename := strings.TrimSuffix(path.Base(markdownPath), path.Ext(markdownPath))
	if filename == "" {
		filename = "note"
	}
	filename = safeDownloadFilename(filename + ".zip")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("Cache-Control", publicCacheControl)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
	return nil
}

func writeAttachment(w http.ResponseWriter, filePath string, file gitnote.RawFile) {
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
		"filename": safeDownloadFilename(path.Base(filePath)),
	}))
	gitnote.WriteRawWithCacheControl(w, filePath, file, publicCacheControl)
}

func markdownDependencyPaths(markdownPath string, body []byte) []string {
	rawRefs := extractMarkdownMediaRefs(string(body))
	paths := make([]string, 0, len(rawRefs))
	seen := map[string]bool{}
	for _, rawRef := range rawRefs {
		resolved, ok := resolveMarkdownDependencyPath(markdownPath, rawRef)
		if !ok || !isMediaDependencyPath(resolved) || seen[resolved] {
			continue
		}
		paths = append(paths, resolved)
		seen[resolved] = true
	}
	return paths
}

func extractMarkdownMediaRefs(markdown string) []string {
	// References inside code or HTML comments are not rendered, so they must
	// not grant public access to files outside the share prefix.
	markdown = stripNonRenderedMarkdown(markdown)
	refs := extractInlineMarkdownDestinations(markdown)
	definitions := markdownReferenceDefinitions(markdown)
	for _, match := range markdownRefUsePattern.FindAllStringSubmatch(markdown, -1) {
		if len(match) <= 1 {
			continue
		}
		if ref, ok := definitions[normalizeMarkdownReferenceLabel(match[1])]; ok {
			refs = append(refs, ref)
		}
	}
	for _, match := range wikiEmbedPattern.FindAllStringSubmatch(markdown, -1) {
		if len(match) > 1 {
			ref := strings.TrimSpace(match[1])
			if idx := strings.IndexAny(ref, "|#"); idx >= 0 {
				ref = ref[:idx]
			}
			refs = append(refs, ref)
		}
	}
	for _, tag := range htmlMediaTagPattern.FindAllString(markdown, -1) {
		for _, match := range htmlMediaAttrPattern.FindAllStringSubmatch(tag, -1) {
			for i := 1; i < len(match); i++ {
				if match[i] != "" {
					refs = append(refs, match[i])
					break
				}
			}
		}
	}
	return refs
}

// stripNonRenderedMarkdown blanks out the parts of a markdown document that a
// renderer shows as literal text or hides: fenced code blocks (``` and ~~~),
// indented code blocks, inline code spans and HTML comments. It errs on the
// side of removing too much, which can only make fewer files public.
func stripNonRenderedMarkdown(markdown string) string {
	markdown = strings.ReplaceAll(markdown, "\r\n", "\n")
	markdown = strings.ReplaceAll(markdown, "\r", "\n")
	return stripInlineCodeAndComments(stripCodeBlocks(markdown))
}

func stripCodeBlocks(markdown string) string {
	lines := strings.Split(markdown, "\n")
	var (
		fenceChar       byte
		fenceLen        int
		fenceContainer  int // indent of the list item content holding the fence
		fenceQuoteDepth int
		prevParagraph   bool
		prevBlank       = true
		listIndentStack []int
	)
	for i, rawLine := range lines {
		if fenceChar != 0 {
			// Only a closing fence in the same container closes the block.
			// Anything else keeps it open, which can only strip more.
			line, depth := stripBlockquoteMarkers(rawLine, fenceQuoteDepth)
			line = expandLeadingTabs(line)
			indent := countLeadingSpaces(line)
			if depth == fenceQuoteDepth && indent >= fenceContainer && indent-fenceContainer < 4 &&
				isClosingFence(line[indent:], fenceChar, fenceLen) {
				fenceChar = 0
			}
			lines[i] = ""
			prevParagraph, prevBlank = false, false
			continue
		}

		line, quoteDepth := stripBlockquoteMarkers(rawLine, -1)
		line = expandLeadingTabs(line)
		indent := countLeadingSpaces(line)
		content := line[indent:]
		blank := strings.TrimSpace(line) == ""
		if blank {
			prevParagraph, prevBlank = false, true
			continue
		}

		if prevBlank {
			// A less-indented line after a blank line closes deeper list items.
			for len(listIndentStack) > 0 && indent < listIndentStack[len(listIndentStack)-1] {
				listIndentStack = listIndentStack[:len(listIndentStack)-1]
			}
		}
		base := 0
		if n := len(listIndentStack); n > 0 && indent >= listIndentStack[n-1] {
			base = listIndentStack[n-1]
		}
		relative := indent - base

		if relative >= 4 && !prevParagraph {
			lines[i] = "" // indented code block
			prevBlank = false
			continue
		}
		if ch, n, ok := openingFence(content); ok {
			fenceChar, fenceLen, fenceContainer, fenceQuoteDepth = ch, n, base, quoteDepth
			lines[i] = ""
			prevParagraph, prevBlank = false, false
			continue
		}
		thematicBreak := isThematicBreak(content)
		if relative < 4 && !thematicBreak {
			if contentIndent, ok := listItemContentIndent(line, indent); ok {
				for len(listIndentStack) > 0 && listIndentStack[len(listIndentStack)-1] > indent {
					listIndentStack = listIndentStack[:len(listIndentStack)-1]
				}
				listIndentStack = append(listIndentStack, contentIndent)
				// A list item can start with a fence ("- ```"), possibly after
				// nested list or blockquote markers on the same line.
				if ch, n, depth, ok := listItemOpeningFence(line, contentIndent, &listIndentStack); ok {
					fenceChar, fenceLen = ch, n
					fenceContainer = listIndentStack[len(listIndentStack)-1]
					fenceQuoteDepth = quoteDepth + depth
					lines[i] = ""
					prevParagraph, prevBlank = false, false
					continue
				}
			}
		}
		prevParagraph = !isATXHeading(content) && !thematicBreak
		prevBlank = false
	}
	return strings.Join(lines, "\n")
}

// stripBlockquoteMarkers removes up to max leading "> " markers (all of them
// when max < 0) and reports how many were removed.
func stripBlockquoteMarkers(line string, max int) (string, int) {
	depth := 0
	for max < 0 || depth < max {
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) > 3 || !strings.HasPrefix(trimmed, ">") {
			break
		}
		line = strings.TrimPrefix(trimmed[1:], " ")
		depth++
	}
	return line, depth
}

func expandLeadingTabs(line string) string {
	if !strings.Contains(line, "\t") {
		return line
	}
	var b strings.Builder
	col := 0
	i := 0
	for ; i < len(line); i++ {
		switch line[i] {
		case ' ':
			b.WriteByte(' ')
			col++
		case '\t':
			spaces := 4 - col%4
			b.WriteString(strings.Repeat(" ", spaces))
			col += spaces
		default:
			b.WriteString(line[i:])
			return b.String()
		}
	}
	return b.String()
}

func countLeadingSpaces(line string) int {
	return len(line) - len(strings.TrimLeft(line, " "))
}

func openingFence(content string) (byte, int, bool) {
	if content == "" || (content[0] != '`' && content[0] != '~') {
		return 0, 0, false
	}
	ch := content[0]
	n := 0
	for n < len(content) && content[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.Contains(content[n:], "`") {
		return 0, 0, false // inline code span, not a fence
	}
	return ch, n, true
}

func isClosingFence(content string, ch byte, minLen int) bool {
	n := 0
	for n < len(content) && content[n] == ch {
		n++
	}
	return n >= minLen && strings.TrimSpace(content[n:]) == ""
}

var listMarkerPattern = regexp.MustCompile(`^([-+*]|[0-9]{1,9}[.)])( +|$)`)

func listItemContentIndent(line string, indent int) (int, bool) {
	match := listMarkerPattern.FindStringSubmatch(line[indent:])
	if match == nil {
		return 0, false
	}
	spaces := len(match[2])
	if spaces == 0 || spaces > 4 {
		spaces = 1
	}
	return indent + len(match[1]) + spaces, true
}

// listItemOpeningFence reports whether the content of a list item that starts
// at column pos opens a fenced code block. Nested list items on the same line
// are pushed onto stack; nested blockquote markers are counted in depth.
func listItemOpeningFence(line string, pos int, stack *[]int) (byte, int, int, bool) {
	depth := 0
	for pos < len(line) {
		rest := line[pos:]
		lead := countLeadingSpaces(rest)
		if lead >= 4 || lead == len(rest) {
			return 0, 0, 0, false
		}
		if ch, n, ok := openingFence(rest[lead:]); ok {
			return ch, n, depth, true
		}
		if rest[lead] == '>' {
			depth++
			pos += lead + 1
			if pos < len(line) && line[pos] == ' ' {
				pos++
			}
			continue
		}
		if isThematicBreak(rest[lead:]) {
			return 0, 0, 0, false
		}
		contentIndent, ok := listItemContentIndent(line, pos+lead)
		if !ok {
			return 0, 0, 0, false
		}
		*stack = append(*stack, contentIndent)
		pos = contentIndent
	}
	return 0, 0, 0, false
}

func isATXHeading(content string) bool {
	n := 0
	for n < len(content) && content[n] == '#' {
		n++
	}
	return n >= 1 && n <= 6 && (n == len(content) || content[n] == ' ' || content[n] == '\t')
}

func isThematicBreak(content string) bool {
	compact := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, content)
	if len(compact) < 3 {
		return false
	}
	ch := compact[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	return strings.Count(compact, string(ch)) == len(compact)
}

// stripInlineCodeAndComments blanks inline code spans and HTML comments,
// keeping newlines so line-anchored patterns still work.
func stripInlineCodeAndComments(markdown string) string {
	b := []byte(markdown)
	// noCloserBefore[n] records that no closing run of n backticks exists
	// before that offset, keeping unmatched backticks linear instead of
	// rescanning the rest of the paragraph for every one of them.
	noCloserBefore := map[int]int{}
	for i := 0; i < len(b); {
		switch {
		case b[i] == '\\' && i+1 < len(b):
			i += 2
		case b[i] == '<' && strings.HasPrefix(markdown[i:], "<!--"):
			stop := len(b)
			if end := strings.Index(markdown[i+4:], "-->"); end >= 0 {
				stop = i + 4 + end + 3
			}
			blankBytes(b, i, stop)
			i = stop
		case b[i] == '`':
			n := backtickRun(b, i)
			if i < noCloserBefore[n] {
				i += n
				continue
			}
			closing, searchedTo := findClosingBacktickRun(b, i+n, n)
			if closing < 0 {
				noCloserBefore[n] = searchedTo
				i += n
				continue
			}
			blankBytes(b, i, closing+n)
			i = closing + n
		default:
			i++
		}
	}
	return string(b)
}

func backtickRun(b []byte, start int) int {
	n := 0
	for start+n < len(b) && b[start+n] == '`' {
		n++
	}
	return n
}

// findClosingBacktickRun finds a run of exactly n backticks, without crossing
// a blank line (code spans cannot span paragraphs). When none is found it
// returns -1 and the offset where the search stopped.
func findClosingBacktickRun(b []byte, start int, n int) (int, int) {
	for j := start; j < len(b); {
		switch b[j] {
		case '`':
			m := backtickRun(b, j)
			if m == n {
				return j, j
			}
			j += m
		case '\n':
			k := j + 1
			for k < len(b) && (b[k] == ' ' || b[k] == '\t') {
				k++
			}
			if k >= len(b) || b[k] == '\n' {
				return -1, k
			}
			j++
		default:
			j++
		}
	}
	return -1, len(b)
}

func blankBytes(b []byte, start int, end int) {
	for i := start; i < end && i < len(b); i++ {
		if b[i] != '\n' {
			b[i] = ' '
		}
	}
}

func markdownReferenceDefinitions(markdown string) map[string]string {
	definitions := map[string]string{}
	for _, match := range markdownRefDefPattern.FindAllStringSubmatch(markdown, -1) {
		if len(match) > 2 {
			definitions[normalizeMarkdownReferenceLabel(match[1])] = match[2]
		}
	}
	return definitions
}

func normalizeMarkdownReferenceLabel(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}

func extractInlineMarkdownDestinations(markdown string) []string {
	refs := []string{}
	for i := 0; i < len(markdown)-1; i++ {
		if markdown[i] != ']' || markdown[i+1] != '(' {
			continue
		}
		start := i + 2
		end := findClosingMarkdownParen(markdown, start)
		if end < 0 {
			continue
		}
		refs = append(refs, markdown[start:end])
		i = end
	}
	return refs
}

func findClosingMarkdownParen(markdown string, start int) int {
	depth := 0
	escaped := false
	for i := start; i < len(markdown); i++ {
		switch {
		case escaped:
			escaped = false
		case markdown[i] == '\\':
			escaped = true
		case markdown[i] == '(':
			depth++
		case markdown[i] == ')':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return -1
}

func resolveMarkdownDependencyPath(markdownPath string, rawRef string) (string, bool) {
	ref := cleanMarkdownDestination(rawRef)
	if !isLocalDependencyRef(ref) {
		return "", false
	}
	ref = stripURLSuffix(ref)
	// Markdown destinations are URL-encoded (e.g. "my%20image.png"); decode
	// exactly once. NormalizePath does not decode again. If the value is not
	// valid percent-encoding (e.g. "<100% plan.png>"), use it literally.
	if decoded, err := url.PathUnescape(ref); err == nil {
		ref = decoded
	}
	baseDir := path.Dir(markdownPath)
	if baseDir == "." {
		baseDir = ""
	}
	normalized, err := gitnote.NormalizePath(path.Clean(path.Join(baseDir, ref)))
	if err != nil {
		return "", false
	}
	return normalized, true
}

func cleanMarkdownDestination(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "<") {
		if end := strings.IndexByte(value, '>'); end >= 0 {
			value = value[1:end]
		}
	} else {
		value = firstMarkdownDestinationToken(value)
	}
	replacer := strings.NewReplacer(`\ `, " ", `\(`, "(", `\)`, ")", `\\`, `\`)
	return strings.TrimSpace(replacer.Replace(value))
}

func firstMarkdownDestinationToken(value string) string {
	var b strings.Builder
	escaped := false
	for i := 0; i < len(value); i++ {
		ch := value[i]
		if escaped {
			b.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			break
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func isLocalDependencyRef(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || strings.HasPrefix(value, "#") || strings.HasPrefix(value, "/") || strings.HasPrefix(value, `\`) || strings.Contains(value, `\`) {
		return false
	}
	if strings.HasPrefix(value, "//") {
		return false
	}
	if urlSchemePattern.MatchString(value) {
		return false
	}
	// A literal "%" that is not valid percent-encoding (e.g. "100% plan.png")
	// makes url.Parse fail; such a value is still a local path.
	parsed, err := url.Parse(value)
	return err != nil || parsed.Scheme == ""
}

var urlSchemePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

func stripURLSuffix(value string) string {
	if idx := strings.IndexAny(value, "?#"); idx >= 0 {
		return value[:idx]
	}
	return value
}

func isMarkdownPath(filePath string) bool {
	return strings.EqualFold(path.Ext(filePath), ".md")
}

func isMediaDependencyPath(filePath string) bool {
	switch strings.ToLower(strings.TrimPrefix(path.Ext(filePath), ".")) {
	case "png", "jpg", "jpeg", "gif", "webp", "ico", "bmp", "avif", "svg",
		"mp3", "wav", "ogg", "m4a", "flac",
		"mp4", "webm", "mov", "m4v",
		"pdf":
		return true
	default:
		return false
	}
}

func safeDownloadFilename(filePath string) string {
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

type createRequest struct {
	PathPrefix string  `json:"pathPrefix"`
	Title      *string `json:"title"`
	ExpiresAt  *string `json:"expiresAt"`
}

func cleanPrefix(value string) (string, error) {
	value = strings.Trim(strings.TrimSpace(value), "/")
	if value == "" {
		return "", invalidInput("pathPrefix is required")
	}
	normalized, err := gitnote.NormalizePath(value)
	if err != nil {
		return "", invalidInput("pathPrefix is invalid")
	}
	return normalized, nil
}

func newShareToken(title *string, pathPrefix string) (string, error) {
	label := ""
	if title != nil {
		label = *title
	}
	if strings.TrimSpace(label) == "" {
		label = lastPathSegment(pathPrefix)
	}
	if dot := strings.LastIndexByte(label, '.'); dot > 0 {
		label = label[:dot]
	}

	slug := slugifyShareLabel(label)
	if slug == "" {
		slug = "note"
	}

	suffix, err := randomURLToken(shareTokenRandomBytes)
	if err != nil {
		return "", err
	}
	return slug + "-" + suffix, nil
}

func randomURLToken(bytes int) (string, error) {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate share token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func lastPathSegment(value string) string {
	value = strings.Trim(value, "/")
	if value == "" {
		return ""
	}
	if idx := strings.LastIndexByte(value, '/'); idx >= 0 {
		return value[idx+1:]
	}
	return value
}

func slugifyShareLabel(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var b strings.Builder
	lastDash := false

	for _, r := range value {
		if b.Len() >= shareSlugMaxLength {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if b.Len() > 0 && !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}

	return strings.Trim(b.String(), "-")
}

func parseExpiresAt(value *string) (*string, error) {
	value = trimOptional(value)
	if value == nil {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, *value)
	if err != nil {
		return nil, invalidInput("expiresAt must be an RFC3339 timestamp")
	}
	formatted := shared.FormatTime(parsed)
	return &formatted, nil
}

func isExpired(value *string) bool {
	if value == nil {
		return false
	}
	parsed, err := time.Parse(time.RFC3339, *value)
	if err != nil {
		return true
	}
	return !time.Now().UTC().Before(parsed)
}

func trimOptional(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func scanGitNoteShare(scanner interface {
	Scan(dest ...any) error
}) (GitNoteShare, error) {
	var share GitNoteShare
	var title, revokedAt, expiresAt sql.NullString
	if err := scanner.Scan(&share.ID, &share.PathPrefix, &title, &share.CreatedAt, &share.UpdatedAt, &revokedAt, &expiresAt); err != nil {
		return GitNoteShare{}, fmt.Errorf("scan gitnote share: %w", err)
	}
	share.Title = shared.FromNullString(title)
	share.RevokedAt = shared.FromNullString(revokedAt)
	share.ExpiresAt = shared.FromNullString(expiresAt)
	return share, nil
}

// writeShareError handles errors on authenticated share management routes.
func (h *Handler) writeShareError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, shared.ErrNotFound) {
		httputil.NotFound(w, r)
		return
	}
	var invalid validationError
	if errors.As(err, &invalid) {
		httputil.WriteError(w, http.StatusBadRequest, invalid.message)
		return
	}
	h.logf(r, "share management failed: %v", err)
	httputil.WriteError(w, http.StatusInternalServerError, "Internal server error")
}

func (h *Handler) allowPublicShareRequest(w http.ResponseWriter, r *http.Request, token string) bool {
	if h.publicLimiter == nil {
		return true
	}
	ip := security.LimiterNetwork(httputil.ClientIP(r))
	if h.publicLimiter.Allow("share:ip:"+ip, "share:ip-token:"+ip+":"+shared.TokenHash(token)) {
		return true
	}
	httputil.WriteError(w, http.StatusTooManyRequests, "Too many requests. Try again later.")
	return false
}

// writePublicShareError handles share lookup errors for anonymous clients.
// Details (DB errors etc.) are logged, never returned.
func (h *Handler) writePublicShareError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, shared.ErrNotFound) {
		httputil.WriteError(w, http.StatusNotFound, publicShareNotFound)
		return
	}
	h.logf(r, "public share lookup failed: %v", err)
	httputil.WriteError(w, http.StatusInternalServerError, publicShareLoadFailed)
}

// writePublicRawError handles file fetch errors for anonymous clients. GitHub
// errors may include the repository owner/name, so only generic messages are
// returned.
func (h *Handler) writePublicRawError(w http.ResponseWriter, r *http.Request, err error) {
	var httpErr gitnote.HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.Status {
		case http.StatusRequestEntityTooLarge:
			httputil.WriteError(w, http.StatusRequestEntityTooLarge, "File too large")
			return
		case http.StatusNotFound:
			httputil.WriteError(w, http.StatusNotFound, publicFileNotFound)
			return
		}
	}
	h.logf(r, "public file fetch failed: %v", err)
	httputil.WriteError(w, http.StatusBadGateway, publicShareLoadFailed)
}
