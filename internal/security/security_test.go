package security

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCSRFTokenValidation(t *testing.T) {
	secret := base64.RawURLEncoding.EncodeToString([]byte("01234567890123456789012345678901"))
	token, err := CSRFToken("session-id", secret)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidateCSRFToken("session-id", secret, token) {
		t.Fatal("expected csrf token to validate")
	}
	if ValidateCSRFToken("other-session", secret, token) {
		t.Fatal("expected csrf token to reject other session")
	}
	if ValidateCSRFToken("session-id", secret, "bad-token") {
		t.Fatal("expected malformed csrf token to reject")
	}
}

func TestLoginLimiterAllowBlockAndReset(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	limiter := NewLoginLimiter(5, 15*time.Minute)
	limiter.now = func() time.Time { return now }

	for i := 0; i < 5; i++ {
		if !limiter.Allow("127.0.0.1", "admin@example.com") {
			t.Fatalf("attempt %d should be allowed", i+1)
		}
	}
	if limiter.Allow("127.0.0.1", "admin@example.com") {
		t.Fatal("sixth attempt should be blocked")
	}

	limiter.Reset("127.0.0.1", "admin@example.com")
	if !limiter.Allow("127.0.0.1", "admin@example.com") {
		t.Fatal("reset should allow login")
	}

	now = now.Add(16 * time.Minute)
	if !limiter.Allow("127.0.0.1", "admin@example.com") {
		t.Fatal("expired window should allow login")
	}
}

func TestLoginLimiterReservesAttemptsAtomically(t *testing.T) {
	limiter := NewLoginLimiter(5, 15*time.Minute)

	const workers = 30
	var allowed atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if limiter.Allow("203.0.113.7", "admin@example.com") {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := allowed.Load(); got != 5 {
		t.Fatalf("allowed = %d, want 5", got)
	}
}

func TestLoginLimiterDoesNotLockOutEmailGlobally(t *testing.T) {
	limiter := NewLoginLimiter(5, 15*time.Minute)

	for i := 0; i < 5; i++ {
		if !limiter.Allow("198.51.100.1", "admin@example.com") {
			t.Fatalf("attacker attempt %d should be allowed", i+1)
		}
	}
	if limiter.Allow("198.51.100.1", "admin@example.com") {
		t.Fatal("attacker should be blocked")
	}
	if !limiter.Allow("203.0.113.9", "admin@example.com") {
		t.Fatal("admin from a different IP must not be locked out")
	}
}

func TestLoginLimiterGroupsIPv6By64(t *testing.T) {
	limiter := NewLoginLimiter(5, 15*time.Minute)

	for i := 0; i < 5; i++ {
		ip := "2001:db8:1:2::" + strconv.Itoa(i+1)
		if !limiter.Allow(ip, fmt.Sprintf("user%d@example.com", i)) {
			t.Fatalf("attempt %d should be allowed", i+1)
		}
	}
	if limiter.Allow("2001:db8:1:2:ffff:ffff:ffff:ffff", "other@example.com") {
		t.Fatal("address in the same /64 should share the per-IP limit")
	}
	if !limiter.Allow("2001:db8:1:3::1", "other@example.com") {
		t.Fatal("different /64 should have its own limit")
	}
}

func TestLimiterNetwork(t *testing.T) {
	tests := map[string]string{
		"203.0.113.7":            "203.0.113.7",
		" 203.0.113.7 ":          "203.0.113.7",
		"::ffff:203.0.113.7":     "203.0.113.7",
		"2001:db8:1:2:3:4:5:6":   "2001:db8:1:2::/64",
		"2001:DB8:1:2::abcd":     "2001:db8:1:2::/64",
		"fe80::1%eth0":           "fe80::/64",
		"not-an-ip":              "not-an-ip",
		strings.Repeat("x", 500): strings.Repeat("x", 64),
	}
	for input, want := range tests {
		if got := LimiterNetwork(input); got != want {
			t.Errorf("LimiterNetwork(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestLoginLimiterKeysAreBoundedAndMapIsCapped(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	limiter := NewLoginLimiter(5, 15*time.Minute)
	limiter.now = func() time.Time { return now }
	limiter.maxEntries = 10

	longEmail := strings.Repeat("a", 10_000) + "@example.com"
	for _, key := range loginKeys("203.0.113.7", longEmail) {
		if len(key) > 128 {
			t.Fatalf("limiter key too long: %d bytes", len(key))
		}
	}

	allowed := 0
	for i := 0; i < 20; i++ {
		if limiter.Allow(fmt.Sprintf("192.0.2.%d", i), "admin@example.com") {
			allowed++
		}
	}
	if len(limiter.attempts) > limiter.maxEntries {
		t.Fatalf("limiter map grew to %d entries, cap %d", len(limiter.attempts), limiter.maxEntries)
	}
	if allowed != 5 {
		t.Fatalf("allowed = %d, want 5 (two entries per new client)", allowed)
	}

	now = now.Add(16 * time.Minute)
	if !limiter.Allow("192.0.2.200", "admin@example.com") {
		t.Fatal("expired entries should be pruned to free capacity")
	}
	if len(limiter.attempts) != 2 {
		t.Fatalf("entries after prune = %d", len(limiter.attempts))
	}
}

func TestRequestLimiterBlocksOnAnyKeyAndResetsAfterWindow(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	limiter := NewRequestLimiter(2, time.Minute)
	limiter.now = func() time.Time { return now }

	if !limiter.Allow("ip:127.0.0.1", "ip-token:127.0.0.1:a") {
		t.Fatal("first request should be allowed")
	}
	if !limiter.Allow("ip:127.0.0.1", "ip-token:127.0.0.1:a") {
		t.Fatal("second request should be allowed")
	}
	if limiter.Allow("ip:127.0.0.1", "ip-token:127.0.0.1:b") {
		t.Fatal("shared IP key should block even when token key changes")
	}

	now = now.Add(time.Minute + time.Second)
	if !limiter.Allow("ip:127.0.0.1", "ip-token:127.0.0.1:b") {
		t.Fatal("expired window should allow requests")
	}
}

func TestHeadersSetsBrowserSecurityHeaders(t *testing.T) {
	handler := Headers(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))

	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q", got)
	}
	if got := rec.Header().Get("Permissions-Policy"); got != "camera=(), microphone=(), geolocation=()" {
		t.Fatalf("Permissions-Policy = %q", got)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, directive := range []string{"default-src 'self'", "script-src 'self'", "object-src 'none'", "frame-ancestors 'none'", "form-action 'self'"} {
		if !strings.Contains(csp, directive) {
			t.Fatalf("Content-Security-Policy missing %q in %q", directive, csp)
		}
	}
}
