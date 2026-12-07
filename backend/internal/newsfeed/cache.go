// Package newsfeed 提供新聞頁使用的即時新聞列表，資料來源為鉅亨網（CNYES）公開 API。
package newsfeed

import (
	"context"
	"strings"
	"sync"
	"time"
)

// CachedProvider 為「最新新聞」加上記憶體快取，降低對鉅亨網的請求次數。
// 只有一份全站共用的最新列表值得快取；關鍵字搜尋組合太多，直接轉給上游。
//
// 已知限制：快取過期瞬間的並行請求會各自打上游；上游失敗時也不會退回舊資料。
type CachedProvider struct {
	provider  Provider
	ttl       time.Duration
	mu        sync.RWMutex
	latest    Feed
	expiresAt time.Time
}

// NewCachedProvider 建立快取包裝；ttl <= 0 代表停用快取。
func NewCachedProvider(provider Provider, ttl time.Duration) *CachedProvider {
	return &CachedProvider{provider: provider, ttl: ttl}
}

func (p *CachedProvider) Fetch(ctx context.Context, query string) (Feed, error) {
	if strings.TrimSpace(query) != "" || p.ttl <= 0 {
		return p.provider.Fetch(ctx, query)
	}

	now := time.Now()
	p.mu.RLock()
	if now.Before(p.expiresAt) {
		feed := p.latest
		p.mu.RUnlock()
		return feed, nil
	}
	p.mu.RUnlock()

	// 取資料時不持有鎖，避免慢速的上游請求阻塞其他讀取快取的請求。
	feed, err := p.provider.Fetch(ctx, "")
	if err != nil {
		return Feed{}, err
	}
	p.mu.Lock()
	p.latest = feed
	p.expiresAt = now.Add(p.ttl)
	p.mu.Unlock()
	return feed, nil
}
