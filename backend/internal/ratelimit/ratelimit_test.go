package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

type fakeClock struct{ now time.Time }

func (f *fakeClock) Now() time.Time          { return f.now }
func (f *fakeClock) Advance(d time.Duration) { f.now = f.now.Add(d) }

func newTestLimiter(clock *fakeClock, cfg Config) *Limiter {
	cfg.Now = clock.Now
	return New(cfg)
}

func TestPerIPBurstThenBlocked(t *testing.T) {
	clock := &fakeClock{now: time.Unix(0, 0)}
	l := newTestLimiter(clock, Config{PerIPPerMinute: 60, PerIPBurst: 3, GlobalPerSecond: 100, GlobalBurst: 100})

	for i := 0; i < 3; i++ {
		if ok, _ := l.Allow("1.1.1.1"); !ok {
			t.Fatalf("request %d should be allowed within burst", i+1)
		}
	}
	ok, wait := l.Allow("1.1.1.1")
	if ok {
		t.Fatal("request beyond burst should be blocked")
	}
	if wait <= 0 || wait > time.Second {
		t.Fatalf("wait = %v, want (0, 1s] at 1 token per second", wait)
	}

	// 其他 IP 不受影響。
	if ok, _ := l.Allow("2.2.2.2"); !ok {
		t.Fatal("another IP should have its own bucket")
	}

	// 一秒後補回一個 token。
	clock.Advance(time.Second)
	if ok, _ := l.Allow("1.1.1.1"); !ok {
		t.Fatal("token should refill after one second")
	}
}

func TestGlobalLimitAppliesAcrossIPs(t *testing.T) {
	clock := &fakeClock{now: time.Unix(0, 0)}
	l := newTestLimiter(clock, Config{PerIPPerMinute: 600, PerIPBurst: 100, GlobalPerSecond: 1, GlobalBurst: 2})

	if ok, _ := l.Allow("1.1.1.1"); !ok {
		t.Fatal("first request should pass")
	}
	if ok, _ := l.Allow("2.2.2.2"); !ok {
		t.Fatal("second request should pass")
	}
	if ok, _ := l.Allow("3.3.3.3"); ok {
		t.Fatal("global burst exhausted, third IP should be blocked")
	}
}

func TestGlobalBlockRefundsPerIPToken(t *testing.T) {
	clock := &fakeClock{now: time.Unix(0, 0)}
	l := newTestLimiter(clock, Config{PerIPPerMinute: 60, PerIPBurst: 1, GlobalPerSecond: 1, GlobalBurst: 1})

	if ok, _ := l.Allow("1.1.1.1"); !ok {
		t.Fatal("first request should pass")
	}
	clock.Advance(time.Second) // 兩邊各補回一個 token
	if ok, _ := l.Allow("2.2.2.2"); !ok {
		t.Fatal("other IP should take the refilled global token")
	}
	if ok, _ := l.Allow("1.1.1.1"); ok {
		t.Fatal("global bucket empty, should block")
	}
	// 被全域擋下時退還了 1.1.1.1 的 token，全域補回後應可通過。
	clock.Advance(time.Second)
	if ok, _ := l.Allow("1.1.1.1"); !ok {
		t.Fatal("per-IP token should have been refunded")
	}
}

func TestIdleIPsAreCleanedUp(t *testing.T) {
	clock := &fakeClock{now: time.Unix(0, 0)}
	l := newTestLimiter(clock, Config{IdleTTL: time.Minute, MaxTrackedIPs: 3})

	l.Allow("1.1.1.1")
	clock.Advance(2 * time.Minute)
	l.Allow("2.2.2.2")
	if _, ok := l.perIP["1.1.1.1"]; ok {
		t.Fatal("idle IP should be removed")
	}

	l.Allow("3.3.3.3")
	l.Allow("4.4.4.4") // 達到上限時清空
	if len(l.perIP) > 3 {
		t.Fatalf("tracked IPs = %d, want <= 3", len(l.perIP))
	}
}

func TestClientIP(t *testing.T) {
	l := New(Config{})

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.0.0.1:1234"
	r.Header.Set("CF-Connecting-IP", "203.0.113.7")
	r.Header.Set("X-Forwarded-For", "198.51.100.1, 10.0.0.1")
	if got := l.ClientIP(r); got != "203.0.113.7" {
		t.Fatalf("ClientIP = %q, want CF-Connecting-IP", got)
	}

	// 沒有指定標頭時不採用可偽造的 X-Forwarded-For。
	r.Header.Del("CF-Connecting-IP")
	if got := l.ClientIP(r); got != "10.0.0.1" {
		t.Fatalf("ClientIP = %q, want remote address", got)
	}

	// 標頭不是合法 IP 時改用連線位址。
	r.Header.Set("CF-Connecting-IP", "not-an-ip")
	if got := l.ClientIP(r); got != "10.0.0.1" {
		t.Fatalf("ClientIP = %q, want remote address for invalid header", got)
	}
}

func TestMiddlewareReturns429WithRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	clock := &fakeClock{now: time.Unix(0, 0)}
	l := newTestLimiter(clock, Config{PerIPPerMinute: 60, PerIPBurst: 1})

	r := gin.New()
	r.Use(l.Middleware())
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	send := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.RemoteAddr = "192.0.2.1:5555"
		r.ServeHTTP(w, req)
		return w
	}

	if w := send(); w.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", w.Code)
	}
	w := send()
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429", w.Code)
	}
	if w.Header().Get("Retry-After") != "1" {
		t.Fatalf("Retry-After = %q, want 1", w.Header().Get("Retry-After"))
	}
}
