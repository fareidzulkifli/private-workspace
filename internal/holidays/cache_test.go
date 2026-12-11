package holidays

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type countingFetcher struct {
	mu    sync.Mutex
	calls map[cacheKey]int
	fail  bool
}

func (f *countingFetcher) Fetch(ctx context.Context, state string, year int) (Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[cacheKey]int{}
	}
	f.calls[cacheKey{state, year}]++
	if f.fail {
		return Response{State: state, Year: year, Holidays: []Holiday{}}, errors.New("upstream down")
	}
	return Response{State: state, Year: year, Holidays: []Holiday{{ID: state, Date: "2026-01-01", Title: "New Year"}}}, nil
}

func (f *countingFetcher) count(state string, year int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[cacheKey{state, year}]
}

func TestCachedClientCachesPerStateAndYear(t *testing.T) {
	inner := &countingFetcher{}
	cache := NewCachedClient(inner, "kuala-lumpur", time.Hour)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	cache.now = func() time.Time { return now }
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		resp := cache.FetchMalaysiaHolidays(ctx, "", 2026) // default state
		if resp.State != "kuala-lumpur" || len(resp.Holidays) != 1 {
			t.Fatalf("resp = %+v", resp)
		}
		resp.Holidays[0].Title = "mutated" // must not leak into the cache
	}
	cache.FetchMalaysiaHolidays(ctx, "Kuala-Lumpur", 2026)
	if got := inner.count("kuala-lumpur", 2026); got != 1 {
		t.Fatalf("kuala-lumpur/2026 fetched %d times, want 1", got)
	}
	if got := cache.FetchMalaysiaHolidays(ctx, "kuala-lumpur", 2026); got.Holidays[0].Title != "New Year" {
		t.Fatalf("cached value was mutated: %+v", got)
	}

	cache.FetchMalaysiaHolidays(ctx, "kuala-lumpur", 2027)
	cache.FetchMalaysiaHolidays(ctx, "selangor", 2026)
	if inner.count("kuala-lumpur", 2027) != 1 || inner.count("selangor", 2026) != 1 {
		t.Fatalf("calls = %v", inner.calls)
	}

	// After the TTL the entry is refreshed.
	now = now.Add(time.Hour + time.Second)
	cache.FetchMalaysiaHolidays(ctx, "kuala-lumpur", 2026)
	if got := inner.count("kuala-lumpur", 2026); got != 2 {
		t.Fatalf("after TTL fetched %d times, want 2", got)
	}
}

func TestCachedClientDoesNotCacheFailures(t *testing.T) {
	inner := &countingFetcher{fail: true}
	cache := NewCachedClient(inner, "kuala-lumpur", time.Hour)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		resp := cache.FetchMalaysiaHolidays(ctx, "kuala-lumpur", 2026)
		if resp.Holidays == nil || len(resp.Holidays) != 0 {
			t.Fatalf("failure resp = %+v", resp)
		}
	}
	if got := inner.count("kuala-lumpur", 2026); got != 2 {
		t.Fatalf("failures fetched %d times, want 2 (not cached)", got)
	}

	inner.mu.Lock()
	inner.fail = false
	inner.mu.Unlock()
	cache.FetchMalaysiaHolidays(ctx, "kuala-lumpur", 2026)
	cache.FetchMalaysiaHolidays(ctx, "kuala-lumpur", 2026)
	if got := inner.count("kuala-lumpur", 2026); got != 3 {
		t.Fatalf("after recovery fetched %d times, want 3", got)
	}
}

func TestCachedClientConcurrentUse(t *testing.T) {
	inner := &countingFetcher{}
	cache := NewCachedClient(inner, "kuala-lumpur", time.Hour)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp := cache.FetchMalaysiaHolidays(context.Background(), "", 2026+i%2)
			if len(resp.Holidays) != 1 {
				t.Errorf("resp = %+v", resp)
			}
		}(i)
	}
	wg.Wait()
}

func TestHTTPClientImplementsFetcher(t *testing.T) {
	var _ Fetcher = NewHTTPClient("kuala-lumpur")
	var nilClient *HTTPClient
	if _, err := nilClient.Fetch(context.Background(), "", 2026); err == nil {
		t.Fatal("nil client Fetch should report an error")
	}
}
