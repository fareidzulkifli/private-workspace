package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"private-workspace/internal/security"
)

func TestLoginConcurrentWrongPasswordsAreRateLimited(t *testing.T) {
	ctx := context.Background()
	store, database := newTestStore(t, time.Hour)
	defer database.Close()
	if _, err := store.BootstrapAdmin(ctx, "admin@example.com", testPasswordHash(t, "correct")); err != nil {
		t.Fatal(err)
	}

	original := verifyPasswordFunc
	verifyPasswordFunc = func(password string, encodedHash string) (bool, error) {
		time.Sleep(20 * time.Millisecond) // simulate slow Argon2id
		return original(password, encodedHash)
	}
	defer func() { verifyPasswordFunc = original }()

	svc := NewService(store, Options{Limiter: security.NewLoginLimiter(5, 15*time.Minute)})

	const workers = 30
	var unauthorized, limited atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := performLogin(svc, "admin@example.com", "wrong")
			switch rec.Code {
			case http.StatusUnauthorized:
				unauthorized.Add(1)
			case http.StatusTooManyRequests:
				limited.Add(1)
			default:
				t.Errorf("unexpected status %d body=%s", rec.Code, rec.Body.String())
			}
		}()
	}
	close(start)
	wg.Wait()

	if unauthorized.Load() != 5 || limited.Load() != workers-5 {
		t.Fatalf("401=%d 429=%d, want 5 and %d", unauthorized.Load(), limited.Load(), workers-5)
	}
}

func TestLoginSuccessResetsLimiter(t *testing.T) {
	ctx := context.Background()
	store, database := newTestStore(t, time.Hour)
	defer database.Close()
	if _, err := store.BootstrapAdmin(ctx, "admin@example.com", testPasswordHash(t, "correct")); err != nil {
		t.Fatal(err)
	}
	svc := NewService(store, Options{Limiter: security.NewLoginLimiter(3, 15*time.Minute)})

	for i := 0; i < 2; i++ {
		if rec := performLogin(svc, "admin@example.com", "wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong attempt %d status = %d", i+1, rec.Code)
		}
	}
	if rec := performLogin(svc, "admin@example.com", "correct"); rec.Code != http.StatusOK {
		t.Fatalf("correct login status = %d body=%s", rec.Code, rec.Body.String())
	}
	for i := 0; i < 3; i++ {
		if rec := performLogin(svc, "admin@example.com", "wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("post-reset wrong attempt %d status = %d", i+1, rec.Code)
		}
	}
	if rec := performLogin(svc, "admin@example.com", "wrong"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after limit, got %d", rec.Code)
	}
}

func TestLoginRejectsOverlongEmailBeforeLimiter(t *testing.T) {
	store, database := newTestStore(t, time.Hour)
	defer database.Close()
	limiter := security.NewLoginLimiter(1, 15*time.Minute)
	svc := NewService(store, Options{Limiter: limiter})

	long := strings.Repeat("a", security.MaxEmailLength) + "@example.com"
	for i := 0; i < 3; i++ {
		if rec := performLogin(svc, long, "x"); rec.Code != http.StatusBadRequest {
			t.Fatalf("overlong email status = %d", rec.Code)
		}
	}
	// The rejected requests must not have consumed the (limit 1) budget.
	if rec := performLogin(svc, "admin@example.com", "x"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("normal attempt status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestVerifyAdminPasswordBoundsConcurrency(t *testing.T) {
	ctx := context.Background()
	store, database := newTestStore(t, time.Hour)
	defer database.Close()
	if _, err := store.BootstrapAdmin(ctx, "admin@example.com", testPasswordHash(t, "correct")); err != nil {
		t.Fatal(err)
	}

	var active, peak atomic.Int32
	original := verifyPasswordFunc
	verifyPasswordFunc = func(password string, encodedHash string) (bool, error) {
		n := active.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		active.Add(-1)
		return original(password, encodedHash)
	}
	defer func() { verifyPasswordFunc = original }()

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			email := "admin@example.com"
			if i%2 == 0 {
				email = "missing@example.com" // dummy-hash path is bounded too
			}
			_, _, _ = store.VerifyAdminPassword(ctx, email, "wrong")
		}(i)
	}
	wg.Wait()

	if got := peak.Load(); got > maxConcurrentPasswordVerifications {
		t.Fatalf("peak concurrent verifications = %d, max %d", got, maxConcurrentPasswordVerifications)
	}
}

func TestVerifyAdminPasswordWaitRespectsContext(t *testing.T) {
	store, database := newTestStore(t, time.Hour)
	defer database.Close()
	if _, err := store.BootstrapAdmin(context.Background(), "admin@example.com", testPasswordHash(t, "correct")); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < cap(store.verifySem); i++ {
		store.verifySem <- struct{}{}
	}
	defer func() {
		for i := 0; i < cap(store.verifySem); i++ {
			<-store.verifySem
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, ok, err := store.VerifyAdminPassword(ctx, "admin@example.com", "correct")
	if ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ok=%v err=%v, want deadline exceeded", ok, err)
	}

	svc := NewService(store, Options{})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", loginJSON(t, "admin@example.com", "correct"))
	reqCtx, reqCancel := context.WithCancel(req.Context())
	reqCancel()
	rec := httptest.NewRecorder()
	svc.Login(rec, req.WithContext(reqCtx))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("cancelled login status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func performLogin(svc *Service, email string, password string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(body))
	req.RemoteAddr = "203.0.113.10:5555"
	rec := httptest.NewRecorder()
	svc.Login(rec, req)
	return rec
}

func loginJSON(t *testing.T, email string, password string) *bytes.Reader {
	t.Helper()
	body, err := json.Marshal(map[string]string{"email": email, "password": password})
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(body)
}
