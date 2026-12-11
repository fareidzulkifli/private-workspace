package gitnote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestWriteRawActiveBrowserFormatsAreInertDownloads(t *testing.T) {
	tests := []struct {
		path        string
		contentType string
	}{
		{"notes/page.html", "text/html; charset=utf-8"},
		{"notes/vector.svg", "image/svg+xml"},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			WriteRaw(rec, tt.path, RawFile{ContentType: tt.contentType, Body: []byte("<script>alert(1)</script>")})

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
				t.Fatalf("Content-Type = %q", got)
			}
			disposition := rec.Header().Get("Content-Disposition")
			if !strings.Contains(disposition, "attachment") || !strings.Contains(disposition, safeAttachmentFilename(tt.path)) {
				t.Fatalf("Content-Disposition = %q", disposition)
			}
			if got := rec.Header().Get("Content-Security-Policy"); got != rawCSP {
				t.Fatalf("Content-Security-Policy = %q", got)
			}
		})
	}
}

func TestWriteRawUsableFormatsKeepContentTypesAndRawCSP(t *testing.T) {
	tests := []struct {
		path        string
		contentType string
	}{
		{"notes/readme.md", "text/plain; charset=utf-8"},
		{"notes/report.pdf", "application/pdf"},
		{"notes/image.png", "image/png"},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			WriteRaw(rec, tt.path, RawFile{ContentType: tt.contentType, Body: []byte("ok")})

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != tt.contentType {
				t.Fatalf("Content-Type = %q", got)
			}
			if got := rec.Header().Get("Content-Disposition"); got != "" {
				t.Fatalf("Content-Disposition = %q", got)
			}
			if got := rec.Header().Get("Content-Security-Policy"); got != rawCSP {
				t.Fatalf("Content-Security-Policy = %q", got)
			}
		})
	}
}

func TestWriteRawOversizedBodyReturns413(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteRaw(rec, "notes/large.md", RawFile{ContentType: "text/plain; charset=utf-8", Body: make([]byte, MaxRawFileBytes+1)})

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.TrimSpace(rec.Body.String()) != `{"error":"File too large"}` {
		t.Fatalf("body = %q", rec.Body.String())
	}
}

func TestGitHubClientRawRejectsContentLengthOverLimit(t *testing.T) {
	client := testGitHubClient(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: MaxRawFileBytes + 1,
			Body:          io.NopCloser(strings.NewReader("")),
		}, nil
	})

	_, err := client.Raw(context.Background(), "notes/large.md")
	assertFileTooLarge(t, err)
}

func TestGitHubClientRawRejectsUnknownLengthOverLimit(t *testing.T) {
	client := testGitHubClient(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: -1,
			Body:          io.NopCloser(bytes.NewReader(make([]byte, MaxRawFileBytes+1))),
		}, nil
	})

	_, err := client.Raw(context.Background(), "notes/large.md")
	assertFileTooLarge(t, err)
}

func assertFileTooLarge(t *testing.T, err error) {
	t.Helper()
	var httpErr HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("expected HTTPError, got %T %v", err, err)
	}
	if httpErr.Status != http.StatusRequestEntityTooLarge || httpErr.Message != "File too large" {
		t.Fatalf("HTTPError = %#v", httpErr)
	}
}

func testGitHubClient(fn func(*http.Request) (*http.Response, error)) *GitHubClient {
	return &GitHubClient{
		httpClient: &http.Client{Transport: roundTripFunc(fn)},
		token:      "token",
		owner:      "owner",
		repo:       "repo",
		branch:     "main",
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestNormalizePathDoesNotDecodeAgain(t *testing.T) {
	valid := map[string]string{
		"notes/100% plan.md":     "notes/100% plan.md",
		"notes/a%20b.png":        "notes/a%20b.png",
		"notes/a b.png":          "notes/a b.png",
		"notes/%2e%2e/secret.md": "notes/%2e%2e/secret.md",
		" notes/a.md ":           "notes/a.md",
	}
	for input, want := range valid {
		got, err := NormalizePath(input)
		if err != nil || got != want {
			t.Errorf("NormalizePath(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"", "/etc/passwd", "../secret.md", "notes/../secret.md", "notes//a.md", "notes/./a.md", `notes\a.md`, "notes/", "."} {
		if got, err := NormalizePath(input); err == nil {
			t.Errorf("NormalizePath(%q) = %q, expected error", input, got)
		}
	}
}

func TestRawHandlerFilenameWithPercent(t *testing.T) {
	var requested string
	client := testGitHubClient(func(r *http.Request) (*http.Response, error) {
		requested = r.URL.EscapedPath()
		return &http.Response{StatusCode: http.StatusOK, ContentLength: 2, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	handler := NewHandler(client)

	// The frontend encodes the path exactly once with encodeURIComponent.
	req := httptest.NewRequest(http.MethodGet, "/api/gitnote/raw?path="+url.QueryEscape("notes/100% plan.md"), nil)
	rec := httptest.NewRecorder()
	handler.Raw(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if want := "/owner/repo/main/notes/100%25%20plan.md"; requested != want {
		t.Fatalf("upstream path = %q, want %q", requested, want)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/gitnote/raw?path="+url.QueryEscape("notes/a%20b.png"), nil)
	rec = httptest.NewRecorder()
	handler.Raw(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if want := "/owner/repo/main/notes/a%2520b.png"; requested != want {
		t.Fatalf("literal %%20 filename upstream path = %q, want %q", requested, want)
	}
}

func TestHandlerResponsesArePrivateNoStore(t *testing.T) {
	client := testGitHubClient(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/git/trees/") {
			return jsonResponse(`{"tree":[{"path":"notes/a.md","type":"blob","size":2}]}`), nil
		}
		return &http.Response{StatusCode: http.StatusOK, ContentLength: 2, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	handler := NewHandler(client)

	for _, target := range []string{"/api/gitnote/tree", "/api/gitnote/raw?path=notes/a.md", "/api/gitnote/raw?path=../x"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if strings.Contains(target, "/tree") {
			handler.Tree(rec, req)
		} else {
			handler.Raw(rec, req)
		}
		if got := rec.Header().Get("Cache-Control"); got != "private, no-store" {
			t.Fatalf("%s Cache-Control = %q", target, got)
		}
	}
}

func TestTreeUsesConfiguredBranchAndReportsTruncation(t *testing.T) {
	var requested string
	client := testGitHubClient(func(r *http.Request) (*http.Response, error) {
		requested = r.URL.Path
		return jsonResponse(`{"truncated":true,"tree":[{"path":"notes/a.md","type":"blob","size":2},{"path":"notes","type":"tree"}]}`), nil
	})
	client.branch = "notes-branch"
	var logged []string
	originalLogf := logf
	logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	defer func() { logf = originalLogf }()

	rec := httptest.NewRecorder()
	NewHandler(client).Tree(rec, httptest.NewRequest(http.MethodGet, "/api/gitnote/tree", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if requested != "/repos/owner/repo/git/trees/notes-branch" {
		t.Fatalf("tree request path = %q", requested)
	}
	var body struct {
		Tree      []TreeItem `json:"tree"`
		Truncated bool       `json:"truncated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Truncated || len(body.Tree) != 1 || body.Tree[0].Path != "notes/a.md" {
		t.Fatalf("tree body = %s", rec.Body.String())
	}
	if len(logged) == 0 || !strings.Contains(logged[0], "truncated") {
		t.Fatalf("expected truncation warning, logged=%v", logged)
	}

	client.branch = ""
	if _, err := client.Tree(context.Background()); err != nil {
		t.Fatal(err)
	}
	if requested != "/repos/owner/repo/git/trees/HEAD" {
		t.Fatalf("empty branch tree path = %q", requested)
	}
}

func TestUpstreamStatusesAreNotPassedThrough(t *testing.T) {
	originalLogf := logf
	logf = func(string, ...any) {}
	defer func() { logf = originalLogf }()

	tests := []struct {
		upstream int
		want     int
	}{
		{http.StatusUnauthorized, http.StatusBadGateway},
		{http.StatusForbidden, http.StatusBadGateway},
		{http.StatusTooManyRequests, http.StatusBadGateway},
		{http.StatusInternalServerError, http.StatusBadGateway},
		{http.StatusNotFound, http.StatusNotFound},
	}
	for _, tt := range tests {
		client := testGitHubClient(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: tt.upstream, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})
		handler := NewHandler(client)

		rec := httptest.NewRecorder()
		handler.Raw(rec, httptest.NewRequest(http.MethodGet, "/api/gitnote/raw?path=notes/a.md", nil))
		if rec.Code != tt.want {
			t.Errorf("raw upstream %d -> %d, want %d", tt.upstream, rec.Code, tt.want)
		}
		rec = httptest.NewRecorder()
		handler.Tree(rec, httptest.NewRequest(http.MethodGet, "/api/gitnote/tree", nil))
		if rec.Code != tt.want {
			t.Errorf("tree upstream %d -> %d, want %d", tt.upstream, rec.Code, tt.want)
		}
		if strings.Contains(rec.Body.String(), "owner") || strings.Contains(rec.Body.String(), "repo") {
			t.Errorf("error body leaks repository: %s", rec.Body.String())
		}
	}

	// Errors from other clients with arbitrary statuses are mapped too.
	rec := httptest.NewRecorder()
	writeGitNoteError(rec, HTTPError{Status: http.StatusUnauthorized, Message: "Bad credentials"})
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "Bad credentials") {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	writeGitNoteError(rec, errors.New("dial tcp: lookup api.github.com"))
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "github.com") {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func jsonResponse(body string) *http.Response {
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		ContentLength: int64(len(body)),
		Body:          io.NopCloser(strings.NewReader(body)),
	}
}
