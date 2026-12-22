// Package ratelimit 提供公開 API 的限流 middleware。
//
// 採兩層 token bucket：
//   - 依來源 IP：避免單一來源大量請求佔滿伺服器與資料庫。
//   - 全域上限：不依賴 IP，即使 IP 標頭被偽造或所有請求看起來來自同一個代理，
//     也能把打到資料庫的總量限制在 Render 與 Supabase 免費方案可承受的範圍。
package ratelimit

import (
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// Config 設定限流參數，值 <= 0 的欄位使用預設值。
type Config struct {
	// PerIPPerMinute 與 PerIPBurst 是每個來源 IP 的平均速率與瞬間可用額度。
	PerIPPerMinute float64
	PerIPBurst     int
	// GlobalPerSecond 與 GlobalBurst 是所有請求合計的上限。
	GlobalPerSecond float64
	GlobalBurst     int
	// ClientIPHeader 是代理放入真實來源 IP 的標頭。
	// 預設為 CF-Connecting-IP：Cloudflare 會覆寫這個標頭，不採用可由用戶端附加的 X-Forwarded-For。
	// 標頭不存在或不是合法 IP 時，改用連線的遠端位址。
	ClientIPHeader string
	// MaxTrackedIPs 限制同時追蹤的 IP 數量，避免大量不同 IP 撐爆記憶體。
	MaxTrackedIPs int
	// IdleTTL 是 IP 多久沒有請求後可被清除。
	IdleTTL time.Duration
	// Now 供測試替換時間，正式環境為 nil。
	Now func() time.Time
}

const (
	defaultPerIPPerMinute  = 60
	defaultPerIPBurst      = 30
	defaultGlobalPerSecond = 20
	defaultGlobalBurst     = 60
	defaultClientIPHeader  = "CF-Connecting-IP"
	defaultMaxTrackedIPs   = 10000
	defaultIdleTTL         = 10 * time.Minute
)

func (c Config) withDefaults() Config {
	if c.PerIPPerMinute <= 0 {
		c.PerIPPerMinute = defaultPerIPPerMinute
	}
	if c.PerIPBurst <= 0 {
		c.PerIPBurst = defaultPerIPBurst
	}
	if c.GlobalPerSecond <= 0 {
		c.GlobalPerSecond = defaultGlobalPerSecond
	}
	if c.GlobalBurst <= 0 {
		c.GlobalBurst = defaultGlobalBurst
	}
	if strings.TrimSpace(c.ClientIPHeader) == "" {
		c.ClientIPHeader = defaultClientIPHeader
	}
	if c.MaxTrackedIPs <= 0 {
		c.MaxTrackedIPs = defaultMaxTrackedIPs
	}
	if c.IdleTTL <= 0 {
		c.IdleTTL = defaultIdleTTL
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// bucket 是 token bucket：tokens 依 rate 補充，最多到 burst。
type bucket struct {
	tokens   float64
	lastSeen time.Time
}

// take 嘗試取出一個 token；不足時回傳還要等多久才有下一個 token。
func (b *bucket) take(now time.Time, ratePerSecond float64, burst int) (bool, time.Duration) {
	elapsed := now.Sub(b.lastSeen).Seconds()
	if elapsed > 0 {
		b.tokens = math.Min(float64(burst), b.tokens+elapsed*ratePerSecond)
	}
	b.lastSeen = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration((1 - b.tokens) / ratePerSecond * float64(time.Second))
	return false, wait
}

// Limiter 保存所有 bucket，可安全地被多個 goroutine 使用。
type Limiter struct {
	cfg         Config
	perIPRate   float64
	mu          sync.Mutex
	global      bucket
	perIP       map[string]*bucket
	lastCleanup time.Time
	warnOnce    sync.Once
}

// New 建立 Limiter。
func New(cfg Config) *Limiter {
	cfg = cfg.withDefaults()
	now := cfg.Now()
	return &Limiter{
		cfg:         cfg,
		perIPRate:   cfg.PerIPPerMinute / 60,
		global:      bucket{tokens: float64(cfg.GlobalBurst), lastSeen: now},
		perIP:       make(map[string]*bucket),
		lastCleanup: now,
	}
}

// Allow 判斷這個 IP 的請求是否放行；不放行時回傳建議的重試秒數。
func (l *Limiter) Allow(ip string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.cfg.Now()
	l.cleanupLocked(now)

	b, ok := l.perIP[ip]
	if !ok {
		b = &bucket{tokens: float64(l.cfg.PerIPBurst), lastSeen: now}
		l.perIP[ip] = b
	}
	// 先檢查該 IP，被擋下的請求不消耗全域額度，避免單一來源拖垮其他人。
	if allowed, wait := b.take(now, l.perIPRate, l.cfg.PerIPBurst); !allowed {
		return false, wait
	}
	if allowed, wait := l.global.take(now, l.cfg.GlobalPerSecond, l.cfg.GlobalBurst); !allowed {
		// 全域額度不足時退還該 IP 的 token，這次請求不算在它頭上。
		b.tokens = math.Min(float64(l.cfg.PerIPBurst), b.tokens+1)
		return false, wait
	}
	return true, 0
}

// cleanupLocked 每分鐘清除閒置的 IP；超過上限時清空重來，以記憶體安全為優先。
func (l *Limiter) cleanupLocked(now time.Time) {
	if len(l.perIP) >= l.cfg.MaxTrackedIPs {
		l.perIP = make(map[string]*bucket)
		l.lastCleanup = now
		return
	}
	if now.Sub(l.lastCleanup) < time.Minute {
		return
	}
	for ip, b := range l.perIP {
		if now.Sub(b.lastSeen) > l.cfg.IdleTTL {
			delete(l.perIP, ip)
		}
	}
	l.lastCleanup = now
}

// ClientIP 取得限流用的來源 IP。
func (l *Limiter) ClientIP(r *http.Request) string {
	if value := strings.TrimSpace(r.Header.Get(l.cfg.ClientIPHeader)); value != "" {
		if ip := net.ParseIP(value); ip != nil {
			return ip.String()
		}
	}
	if r.Header.Get("X-Forwarded-For") != "" {
		// 在代理後方卻拿不到指定標頭時，所有請求可能共用同一個代理 IP，記錄一次方便排查。
		l.warnOnce.Do(func() {
			log.Printf("限流：請求沒有 %s 標頭，改用連線位址；若部署在代理後方，請確認 RATE_LIMIT_CLIENT_IP_HEADER", l.cfg.ClientIPHeader)
		})
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// Middleware 回傳 gin middleware，超過上限時回 429 並附上 Retry-After。
func (l *Limiter) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		allowed, wait := l.Allow(l.ClientIP(c.Request))
		if allowed {
			c.Next()
			return
		}
		retryAfter := int(math.Ceil(wait.Seconds()))
		if retryAfter < 1 {
			retryAfter = 1
		}
		c.Header("Retry-After", strconv.Itoa(retryAfter))
		c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "請求過於頻繁，請稍後再試"})
	}
}
