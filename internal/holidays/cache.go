package holidays

import (
	"context"
	"sync"
	"time"
)

// DefaultCacheTTL is how long a successful holiday lookup is reused.
const DefaultCacheTTL = 12 * time.Hour

// Fetcher is a holiday source that reports failures, so that only successful
// lookups are cached. *HTTPClient implements it.
type Fetcher interface {
	Fetch(ctx context.Context, state string, year int) (Response, error)
}

type cacheKey struct {
	state string
	year  int
}

type cacheEntry struct {
	resp    Response
	expires time.Time
}

// CachedClient wraps a Fetcher with an in-memory, per state/year cache. Only
// successful responses are cached; failures are returned (as an empty holiday
// list) and retried on the next call. It is safe for concurrent use.
type CachedClient struct {
	inner        Fetcher
	defaultState string
	ttl          time.Duration
	now          func() time.Time

	mu      sync.Mutex
	entries map[cacheKey]cacheEntry
}

var _ Client = (*CachedClient)(nil)

// NewCachedClient caches inner's successful responses for ttl (DefaultCacheTTL
// when ttl <= 0). defaultState must match the state inner falls back to when a
// request has no state, so equivalent requests share a cache entry.
func NewCachedClient(inner Fetcher, defaultState string, ttl time.Duration) *CachedClient {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &CachedClient{
		inner:        inner,
		defaultState: normalizeState(defaultState),
		ttl:          ttl,
		now:          time.Now,
		entries:      make(map[cacheKey]cacheEntry),
	}
}

func (c *CachedClient) FetchMalaysiaHolidays(ctx context.Context, state string, year int) Response {
	key := cacheKey{state: normalizeStateWithDefault(state, c.defaultState), year: normalizeYear(year)}

	c.mu.Lock()
	entry, ok := c.entries[key]
	if ok && c.now().Before(entry.expires) {
		c.mu.Unlock()
		return copyResponse(entry.resp)
	}
	c.mu.Unlock()

	resp, err := c.inner.Fetch(ctx, key.state, key.year)
	if err != nil {
		if resp.Holidays == nil {
			resp = Response{State: key.state, Year: key.year, Holidays: []Holiday{}}
		}
		return resp
	}

	c.mu.Lock()
	c.entries[key] = cacheEntry{resp: copyResponse(resp), expires: c.now().Add(c.ttl)}
	// Drop expired entries so the map cannot grow without bound.
	for k, e := range c.entries {
		if !c.now().Before(e.expires) {
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
	return resp
}

// copyResponse gives callers their own Holidays slice so they cannot mutate
// the cached value.
func copyResponse(resp Response) Response {
	holidays := make([]Holiday, len(resp.Holidays))
	copy(holidays, resp.Holidays)
	resp.Holidays = holidays
	return resp
}
