package newsfeed

import (
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

// maxQueryLength 以字元（rune）計算，避免中文關鍵字因多位元組編碼被誤判過長。
const maxQueryLength = 80

// NewHandler 建立 GET /api/v1/news 端點，q 為空時回傳最新新聞。
// 搜尋超過頻率上限時回 429；其他上游錯誤一律回 502 與固定錯誤代碼，不轉發上游訊息。
func NewHandler(provider Provider) gin.HandlerFunc {
	return func(c *gin.Context) {
		query := strings.TrimSpace(c.Query("q"))
		if utf8.RuneCountInString(query) > maxQueryLength {
			c.JSON(http.StatusBadRequest, gin.H{"error": "search_query_too_long"})
			return
		}
		feed, err := provider.Fetch(c.Request.Context(), query)
		if errors.Is(err, ErrRateLimited) {
			// 告知前端稍後再試；上游額度以秒為單位補充，1 秒後重試通常就會成功。
			c.Header("Retry-After", "1")
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "news_search_rate_limited"})
			return
		}
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "news_provider_unavailable"})
			return
		}
		c.JSON(http.StatusOK, feed)
	}
}
