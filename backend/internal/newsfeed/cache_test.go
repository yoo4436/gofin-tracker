package newsfeed

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countingProvider struct {
	calls   atomic.Int32
	err     error
	release chan struct{} // 非 nil 時，Fetch 會等到 channel 關閉才返回，用來模擬慢速上游
}

func (p *countingProvider) Fetch(_ context.Context, query string) (Feed, error) {
	call := p.calls.Add(1)
	if p.release != nil {
		<-p.release
	}
	if p.err != nil {
		return Feed{}, p.err
	}
	// 以呼叫次數當作 FetchedAt，測試可藉此分辨拿到的是哪一次的結果。
	return Feed{Query: query, FetchedAt: time.Unix(int64(call), 0), Articles: []Article{}}, nil
}

// fakeClock 讓測試可以直接推進時間，不必真的等待 TTL。
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestCache(provider Provider, config CacheConfig) (*CachedProvider, *fakeClock) {
	clock := &fakeClock{now: time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)}
	cached := NewCachedProvider(provider, config)
	cached.now = clock.Now
	cached.limiter = newTokenBucket(cached.config.SearchRatePerSecond, cached.config.SearchBurst, clock.Now)
	return cached, clock
}

func mustFetch(t *testing.T, cached *CachedProvider, query string) Feed {
	t.Helper()
	feed, err := cached.Fetch(context.Background(), query)
	if err != nil {
		t.Fatalf("Fetch(%q): %v", query, err)
	}
	return feed
}

func TestCachedProviderCachesLatestAndSearchSeparately(t *testing.T) {
	provider := &countingProvider{}
	cached, clock := newTestCache(provider, CacheConfig{LatestTTL: 5 * time.Minute, SearchTTL: time.Minute})

	mustFetch(t, cached, "")
	mustFetch(t, cached, "")
	mustFetch(t, cached, "AI")
	mustFetch(t, cached, " AI ") // 前後空白視為同一個關鍵字
	if got := provider.calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2 (one latest, one search)", got)
	}

	// 搜尋快取過期，但最新新聞仍在有效期內。
	clock.Advance(2 * time.Minute)
	mustFetch(t, cached, "")
	mustFetch(t, cached, "AI")
	if got := provider.calls.Load(); got != 3 {
		t.Fatalf("calls = %d, want 3 after search TTL expired", got)
	}
}

func TestCachedProviderSharesConcurrentUpstreamCall(t *testing.T) {
	provider := &countingProvider{release: make(chan struct{})}
	cached, _ := newTestCache(provider, CacheConfig{})

	const callers = 20
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := cached.Fetch(context.Background(), "")
			errs <- err
		}()
	}

	// 等第一個請求進入上游後才放行，確保其他請求都在等待同一個結果。
	for provider.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(provider.release)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if got := provider.calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1 shared upstream call", got)
	}
}

func TestCachedProviderRateLimitsSearchMisses(t *testing.T) {
	provider := &countingProvider{}
	cached, clock := newTestCache(provider, CacheConfig{SearchRatePerSecond: 1, SearchBurst: 2})

	mustFetch(t, cached, "a")
	mustFetch(t, cached, "b")
	if _, err := cached.Fetch(context.Background(), "c"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("third search err = %v, want ErrRateLimited", err)
	}

	// 已快取的搜尋與最新新聞不受限流影響。
	mustFetch(t, cached, "a")
	mustFetch(t, cached, "")

	clock.Advance(time.Second)
	mustFetch(t, cached, "c")
}

func TestCachedProviderServesStaleLatestOnFailure(t *testing.T) {
	provider := &countingProvider{}
	cached, clock := newTestCache(provider, CacheConfig{LatestTTL: time.Minute})

	first := mustFetch(t, cached, "")
	provider.err = errors.New("upstream down")
	clock.Advance(2 * time.Minute)

	stale := mustFetch(t, cached, "")
	if first.FetchedAt.IsZero() || !stale.FetchedAt.Equal(first.FetchedAt) {
		t.Fatalf("expected stale feed to be served")
	}

	// 搜尋沒有舊資料可退回，應回傳錯誤。
	if _, err := cached.Fetch(context.Background(), "AI"); err == nil {
		t.Fatal("expected search error when upstream fails")
	}
}

func TestCachedProviderBoundsSearchEntries(t *testing.T) {
	provider := &countingProvider{}
	cached, _ := newTestCache(provider, CacheConfig{MaxSearchEntries: 3, SearchBurst: 100})

	for _, query := range []string{"a", "b", "c", "d"} {
		mustFetch(t, cached, query)
	}
	if got := len(cached.searches); got != 3 {
		t.Fatalf("search entries = %d, want 3", got)
	}
}

func TestCachedProviderWaiterHonorsOwnContext(t *testing.T) {
	provider := &countingProvider{release: make(chan struct{})}
	defer close(provider.release)
	cached, _ := newTestCache(provider, CacheConfig{})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := cached.Fetch(ctx, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}
