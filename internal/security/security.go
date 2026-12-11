package security

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

func Headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com data:; img-src 'self' data: blob: http: https:; connect-src 'self' https:; object-src 'none'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

func IsUnsafeMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func CSRFToken(sessionID string, csrfSecret string) (string, error) {
	secret, err := base64.RawURLEncoding.DecodeString(csrfSecret)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(sessionID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func ValidateCSRFToken(sessionID string, csrfSecret string, token string) bool {
	expected, err := CSRFToken(sessionID, csrfSecret)
	if err != nil {
		return false
	}
	expectedBytes, err := base64.RawURLEncoding.DecodeString(expected)
	if err != nil {
		return false
	}
	actualBytes, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return false
	}
	return hmac.Equal(expectedBytes, actualBytes)
}

// MaxEmailLength is the longest email address (RFC 5321 path limit) accepted
// for login attempts. Longer values are rejected before they reach the limiter.
const MaxEmailLength = 254

// maxLoginLimiterEntries bounds the limiter map. Each allowed attempt creates
// at most two entries, and blocked attempts create none, so reaching this cap
// requires tens of thousands of distinct client networks inside one window.
const maxLoginLimiterEntries = 100_000

// LoginLimiter throttles password attempts per client network and per
// client network + email. Allow reserves an attempt atomically, so concurrent
// requests cannot all slip past the check while slow password verification is
// still running. A successful login calls Reset to clear the counters.
//
// There is deliberately no email-only key: that would let anyone lock the
// admin out globally by sending a few wrong passwords from anywhere.
type LoginLimiter struct {
	mu         sync.Mutex
	limit      int
	window     time.Duration
	maxEntries int
	attempts   map[string]attempt
	now        func() time.Time
}

type attempt struct {
	count      int
	windowEnds time.Time
}

func NewLoginLimiter(limit int, window time.Duration) *LoginLimiter {
	if limit <= 0 {
		limit = 5
	}
	if window <= 0 {
		window = 15 * time.Minute
	}
	return &LoginLimiter{
		limit:      limit,
		window:     window,
		maxEntries: maxLoginLimiterEntries,
		attempts:   make(map[string]attempt),
		now:        time.Now,
	}
}

// Allow reserves one login attempt for ip/email. It returns false, without
// counting the attempt, when any key is already at the limit. Every allowed
// call counts as an attempt until Reset is called after a successful login.
func (l *LoginLimiter) Allow(ip string, email string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.pruneLocked(now)
	keys := loginKeys(ip, email)
	newKeys := 0
	for _, key := range keys {
		entry, ok := l.attempts[key]
		if !ok {
			newKeys++
			continue
		}
		if entry.count >= l.limit {
			return false
		}
	}
	if newKeys > 0 && len(l.attempts)+newKeys > l.maxEntries {
		// Fail closed rather than grow without bound.
		return false
	}
	for _, key := range keys {
		entry, ok := l.attempts[key]
		if !ok {
			entry = attempt{windowEnds: now.Add(l.window)}
		}
		entry.count++
		l.attempts[key] = entry
	}
	return true
}

// Reset clears the attempt counters for ip/email after a successful login.
func (l *LoginLimiter) Reset(ip string, email string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, key := range loginKeys(ip, email) {
		delete(l.attempts, key)
	}
}

func (l *LoginLimiter) pruneLocked(now time.Time) {
	for key, entry := range l.attempts {
		if !now.Before(entry.windowEnds) {
			delete(l.attempts, key)
		}
	}
}

func loginKeys(ip string, email string) []string {
	network := LimiterNetwork(ip)
	email = strings.ToLower(strings.TrimSpace(email))
	// Hash the email so keys have a fixed size regardless of input length.
	sum := sha256.Sum256([]byte(email))
	return []string{
		"ip:" + network,
		"ip-email:" + network + ":" + hex.EncodeToString(sum[:16]),
	}
}

// LimiterNetwork returns the rate-limiting identity for a client IP address.
// IPv4 addresses (including IPv4-mapped IPv6) are returned unchanged; IPv6
// addresses are collapsed to their /64 so a client cannot evade limits by
// rotating through the addresses of a single delegated prefix. Values that
// are not IP addresses are trimmed and length-capped.
func LimiterNetwork(ip string) string {
	ip = strings.TrimSpace(ip)
	if addr, err := netip.ParseAddr(ip); err == nil {
		addr = addr.WithZone("")
		if addr.Is4In6() {
			addr = addr.Unmap()
		}
		if addr.Is4() {
			return addr.String()
		}
		prefix, err := addr.Prefix(64)
		if err == nil {
			return prefix.String()
		}
		return addr.String()
	}
	if len(ip) > 64 {
		ip = ip[:64]
	}
	return ip
}

type RequestLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	entries map[string]requestWindow
	now     func() time.Time
}

type requestWindow struct {
	count      int
	windowEnds time.Time
}

func NewRequestLimiter(limit int, window time.Duration) *RequestLimiter {
	if limit <= 0 {
		limit = 120
	}
	if window <= 0 {
		window = time.Minute
	}
	return &RequestLimiter{
		limit:   limit,
		window:  window,
		entries: make(map[string]requestWindow),
		now:     time.Now,
	}
}

func (l *RequestLimiter) Allow(keys ...string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.pruneRequestWindowsLocked(now)
	normalized := normalizedLimiterKeys(keys)
	if len(normalized) == 0 {
		return true
	}

	for _, key := range normalized {
		entry, ok := l.entries[key]
		if ok && now.Before(entry.windowEnds) && entry.count >= l.limit {
			return false
		}
	}
	for _, key := range normalized {
		entry, ok := l.entries[key]
		if !ok || !now.Before(entry.windowEnds) {
			entry = requestWindow{windowEnds: now.Add(l.window)}
		}
		entry.count++
		l.entries[key] = entry
	}
	return true
}

func (l *RequestLimiter) pruneRequestWindowsLocked(now time.Time) {
	for key, entry := range l.entries {
		if !now.Before(entry.windowEnds) {
			delete(l.entries, key)
		}
	}
}

func normalizedLimiterKeys(keys []string) []string {
	out := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out
}
