// Package newsfeed 提供新聞頁使用的即時新聞列表，資料來源為鉅亨網（CNYES）公開 API。
package newsfeed

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// ErrRateLimited 表示搜尋請求超過對上游的頻率上限，handler 會回 429。
var ErrRateLimited = errors.New("news search rate limited")

// CacheConfig 設定 CachedProvider，值 <= 0 的欄位使用預設值。
type CacheConfig struct {
	// LatestTTL 是「最新新聞」的快取時間。
	LatestTTL time.Duration
	// SearchTTL 是關鍵字搜尋結果的快取時間；搜尋組合多，時間設短以免占用過多記憶體。
	SearchTTL time.Duration
	// MaxSearchEntries 限制快取的搜尋關鍵字數量，避免被大量不同關鍵字撐爆記憶體。
	MaxSearchEntries int
	// SearchRatePerSecond 與 SearchBurst 是快取未命中時打上游的全域頻率上限（token bucket）。
	// 採全域而非依 IP 限流：保護的對象是鉅亨網，且代理後方的 IP 標頭可被偽造。
	SearchRatePerSecond float64
	SearchBurst         int
}

const (
	defaultLatestTTL           = 5 * time.Minute
	defaultSearchTTL           = time.Minute
	defaultMaxSearchEntries    = 200
	defaultSearchRatePerSecond = 1
	defaultSearchBurst         = 10
)

func (c CacheConfig) withDefaults() CacheConfig {
	if c.LatestTTL <= 0 {
		c.LatestTTL = defaultLatestTTL
	}
	if c.SearchTTL <= 0 {
		c.SearchTTL = defaultSearchTTL
	}
	if c.MaxSearchEntries <= 0 {
		c.MaxSearchEntries = defaultMaxSearchEntries
	}
	if c.SearchRatePerSecond <= 0 {
		c.SearchRatePerSecond = defaultSearchRatePerSecond
	}
	if c.SearchBurst <= 0 {
		c.SearchBurst = defaultSearchBurst
	}
	return c
}

type cacheEntry struct {
	feed      Feed
	expiresAt time.Time
}

// inflightCall 讓同一個 key 的並行請求共用一次上游呼叫。
type inflightCall struct {
	done chan struct{}
	feed Feed
	err  error
}

// CachedProvider 為新聞來源加上記憶體快取與上游請求保護：
//   - 最新新聞與搜尋結果分別快取，同一個 key 同時只會有一個上游請求（避免快取過期瞬間被擊穿）
//   - 搜尋快取未命中時受全域頻率限制，超過時回傳 ErrRateLimited
//   - 最新新聞更新失敗時，若有舊資料則繼續提供舊資料，讓新聞頁不會因上游短暫故障而空白
//
// 快取只存在單一程序記憶體中，多個執行個體之間不共用。
type CachedProvider struct {
	provider Provider
	config   CacheConfig
	limiter  *tokenBucket
	now      func() time.Time

	mu       sync.Mutex
	latest   *cacheEntry
	searches map[string]cacheEntry
	inflight map[string]*inflightCall
}

// NewCachedProvider 建立快取包裝。
func NewCachedProvider(provider Provider, config CacheConfig) *CachedProvider {
	config = config.withDefaults()
	return &CachedProvider{
		provider: provider,
		config:   config,
		limiter:  newTokenBucket(config.SearchRatePerSecond, config.SearchBurst, time.Now),
		now:      time.Now,
		searches: make(map[string]cacheEntry),
		inflight: make(map[string]*inflightCall),
	}
}

func (p *CachedProvider) Fetch(ctx context.Context, query string) (Feed, error) {
	query = strings.TrimSpace(query)
	// 最新新聞與搜尋共用 inflight 表，以前綴區分，避免關鍵字剛好等於某個內部 key。
	key := "search:" + query
	if query == "" {
		key = "latest"
	}

	p.mu.Lock()
	now := p.now()
	if entry, ok := p.cachedLocked(query, now); ok {
		p.mu.Unlock()
		return entry.feed, nil
	}
	call, joined := p.inflight[key]
	if !joined {
		// 只有真的要打上游時才消耗額度；最新新聞每 5 分鐘最多一次，不需限流。
		if query != "" && !p.limiter.allow() {
			p.mu.Unlock()
			return Feed{}, ErrRateLimited
		}
		call = &inflightCall{done: make(chan struct{})}
		p.inflight[key] = call
	}
	p.mu.Unlock()

	if !joined {
		// 上游請求不綁定發起者的取消訊號：發起者斷線時，其他等待同一結果的請求仍可拿到資料。
		// CNYESClient 本身有逾時，不會無限等待。
		go p.fill(context.WithoutCancel(ctx), key, query, call)
	}

	select {
	case <-call.done:
		return call.feed, call.err
	case <-ctx.Done():
		return Feed{}, ctx.Err()
	}
}

// cachedLocked 回傳仍有效的快取；呼叫端需持有 p.mu。
func (p *CachedProvider) cachedLocked(query string, now time.Time) (cacheEntry, bool) {
	if query == "" {
		if p.latest != nil && now.Before(p.latest.expiresAt) {
			return *p.latest, true
		}
		return cacheEntry{}, false
	}
	entry, ok := p.searches[query]
	if ok && now.Before(entry.expiresAt) {
		return entry, true
	}
	return cacheEntry{}, false
}

func (p *CachedProvider) fill(ctx context.Context, key, query string, call *inflightCall) {
	feed, err := p.provider.Fetch(ctx, query)

	p.mu.Lock()
	defer p.mu.Unlock()
	defer close(call.done)
	delete(p.inflight, key)

	now := p.now()
	switch {
	case err == nil && query == "":
		p.latest = &cacheEntry{feed: feed, expiresAt: now.Add(p.config.LatestTTL)}
	case err == nil:
		p.storeSearchLocked(query, cacheEntry{feed: feed, expiresAt: now.Add(p.config.SearchTTL)}, now)
	case query == "" && p.latest != nil:
		// 上游失敗時回傳過期的舊資料，不更新到期時間，下一個請求會再嘗試更新。
		feed, err = p.latest.feed, nil
	}
	call.feed, call.err = feed, err
}

// storeSearchLocked 寫入搜尋快取；滿了時先清掉過期項目，仍不夠再淘汰最早到期的一筆。
// 上限只有數百筆，線性掃描的成本可以接受。呼叫端需持有 p.mu。
func (p *CachedProvider) storeSearchLocked(query string, entry cacheEntry, now time.Time) {
	if _, exists := p.searches[query]; !exists && len(p.searches) >= p.config.MaxSearchEntries {
		for key, cached := range p.searches {
			if !now.Before(cached.expiresAt) {
				delete(p.searches, key)
			}
		}
		if len(p.searches) >= p.config.MaxSearchEntries {
			oldestKey := ""
			var oldest time.Time
			for key, cached := range p.searches {
				if oldestKey == "" || cached.expiresAt.Before(oldest) {
					oldestKey, oldest = key, cached.expiresAt
				}
			}
			delete(p.searches, oldestKey)
		}
	}
	p.searches[query] = entry
}

// tokenBucket 是簡單的權杖桶：每秒補充 rate 個權杖，最多累積 burst 個。
// 呼叫端需自行加鎖（CachedProvider 在 p.mu 內呼叫）。
type tokenBucket struct {
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

func newTokenBucket(rate float64, burst int, now func() time.Time) *tokenBucket {
	return &tokenBucket{rate: rate, burst: float64(burst), tokens: float64(burst), last: now(), now: now}
}

func (b *tokenBucket) allow() bool {
	now := b.now()
	b.tokens += now.Sub(b.last).Seconds() * b.rate
	if b.tokens > b.burst {
		b.tokens = b.burst
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
