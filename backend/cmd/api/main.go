// Command api 是 GoFin-Tracker 的 HTTP API 伺服器（部署於 Render），
// 提供商品清單、K 線與技術指標、新聞、日報查詢及日報管理端點。
//
// 必要環境變數為 DATABASE_URL，其餘設定見專案根目錄的 .env.example。
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
	_ "github.com/lib/pq"

	"index-system-backend/backend/internal/dailyreport"
	"index-system-backend/backend/internal/gemini"
	"index-system-backend/backend/internal/newsfeed"
	"index-system-backend/backend/internal/newssearch"
	"index-system-backend/backend/internal/ratelimit"
)

// SymbolResponse 是 GET /api/v1/symbols 的單筆資料。
// 同一商品在不同交易所各算一筆，前端以 ExchangeSymbolID 查詢 K 線。
type SymbolResponse struct {
	ID               int    `json:"id"`
	ExchangeSymbolID int    `json:"exchange_symbol_id"`
	SymbolCode       string `json:"symbol_code"`
	Name             string `json:"name"`
	MarketType       string `json:"market_type"`
	ExchangeName     string `json:"exchange_name"`
}

// KlineResponse 是 GET /api/v1/klines 的單根 K 線與技術指標。
// Time 為 Unix 秒數，可直接交給前端 lightweight-charts 使用；
// 指標欄位名稱（含 bbi* 前綴）已被前端依賴，修改時需同步調整 DashboardView。
type KlineResponse struct {
	Time  int64   `json:"time"`
	Open  float64 `json:"open"`
	High  float64 `json:"high"`
	Low   float64 `json:"low"`
	Close float64 `json:"close"`
	// MACD (12, 26, 9)
	Dif  float64 `json:"dif"`
	Dea  float64 `json:"dea"`
	Hist float64 `json:"hist"`
	// 簡單移動平均線
	Ma7  float64 `json:"ma7"`
	Ma25 float64 `json:"ma25"`
	// 布林通道 (20, 2)
	BbiUpper  float64 `json:"bbiUpper"`
	BbiMiddle float64 `json:"bbiMiddle"`
	BbiLower  float64 `json:"bbiLower"`
	// RSI (14)
	Rsi float64 `json:"rsi"`
}

// DailyReport 是公開日報 API 的回應格式；列表 API 不回傳 Content 以減少傳輸量。
type DailyReport struct {
	ID            int       `json:"id"`
	Title         string    `json:"title"`
	Summary       string    `json:"summary"`
	Content       string    `json:"content"`
	CoverImageURL string    `json:"cover_image_url"`
	IsPremium     bool      `json:"is_premium"`
	PublishedAt   time.Time `json:"published_at"`
}

// defaultAllowedOrigins 在未設定 CORS_ALLOWED_ORIGINS 時使用，涵蓋本機開發與正式前端網域。
const defaultAllowedOrigins = "http://localhost:5173,https://gofin-tracker-flame.vercel.app"

// HTTP 逾時用來限制慢速或閒置連線長時間佔用伺服器資源（例如 Slowloris）。
// WriteTimeout 只涵蓋一般公開 API；耗時的 AI 日報產生端點會在 handler 內自行延長期限。
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 15 * time.Second
	writeTimeout      = 30 * time.Second
	idleTimeout       = 60 * time.Second
	maxHeaderBytes    = 1 << 20
	shutdownTimeout   = 10 * time.Second
)

// Supabase 對每個專案的連線數有上限，未設上限時突發流量可能耗盡連線。
// 預設值偏保守，部署時可用環境變數依方案調整。
const (
	defaultDBMaxOpenConns    = 10
	defaultDBMaxIdleConns    = 5
	defaultDBConnMaxLifetime = 30 * time.Minute
	defaultDBConnMaxIdleTime = 5 * time.Minute
)

// configureGinMode 在未指定 GIN_MODE 時預設使用 release，
// 避免正式環境輸出 debug 訊息；本機開發可明確設定 GIN_MODE=debug。
func configureGinMode() {
	if strings.TrimSpace(os.Getenv(gin.EnvGinMode)) == "" {
		gin.SetMode(gin.ReleaseMode)
	}
}

// configureDBPool 依環境變數設定連線池上限，未設定或格式錯誤時使用預設值。
func configureDBPool(db *sql.DB) {
	maxOpen := envPositiveInt("DB_MAX_OPEN_CONNS", defaultDBMaxOpenConns)
	maxIdle := envPositiveInt("DB_MAX_IDLE_CONNS", defaultDBMaxIdleConns)
	// 閒置連線數大於開啟上限沒有意義，database/sql 也會自動縮減，這裡先對齊以免設定誤導。
	if maxIdle > maxOpen {
		maxIdle = maxOpen
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	// 定期汰換連線，讓連線池或資料庫重啟後的失效連線能被替換。
	db.SetConnMaxLifetime(defaultDBConnMaxLifetime)
	db.SetConnMaxIdleTime(defaultDBConnMaxIdleTime)
}

func envPositiveInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		log.Printf("%s=%q 不是正整數，改用預設值 %d", key, raw, fallback)
		return fallback
	}
	return value
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
	}
}

// runHTTPServer 在收到 SIGINT/SIGTERM（Render 重新部署時會送出）後停止接收新連線，
// 並給進行中的請求 shutdownTimeout 的時間完成。
func runHTTPServer(server *http.Server) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serverErr := make(chan error, 1)
	go func() {
		serverErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	log.Println("收到停止訊號，開始關閉 HTTP 伺服器")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return server.Shutdown(shutdownCtx)
}

// corsMiddleware 只允許白名單內的瀏覽器來源。
//
// 不在白名單的 Origin 直接回 403，而不是只省略 CORS 標頭，讓設定錯誤時比較容易察覺。
// 沒有 Origin 標頭的請求（排程、curl 等伺服器端呼叫）一律放行，
// 所以 CORS 不能取代身分驗證；管理端點另有 token 檢查。
func corsMiddleware(rawOrigins string) gin.HandlerFunc {
	if strings.TrimSpace(rawOrigins) == "" {
		rawOrigins = defaultAllowedOrigins
	}

	allowedOrigins := make(map[string]struct{})
	for _, origin := range strings.Split(rawOrigins, ",") {
		if origin = strings.TrimSpace(origin); origin != "" {
			allowedOrigins[origin] = struct{}{}
		}
	}

	return func(c *gin.Context) {
		// 回應內容會隨 Origin 改變，需告知快取不要把某個來源的回應給其他來源使用。
		c.Header("Vary", "Origin")
		origin := c.GetHeader("Origin")
		if origin != "" {
			if _, allowed := allowedOrigins[origin]; !allowed {
				c.AbortWithStatus(http.StatusForbidden)
				return
			}
			c.Header("Access-Control-Allow-Origin", origin)
		}

		c.Header("Access-Control-Allow-Headers", "Content-Type, X-Daily-Report-Token")
		c.Header("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

func main() {
	// 正式環境（Render）直接注入環境變數，沒有 .env 屬於正常情況，不視為錯誤。
	err := godotenv.Load()
	if err != nil {
		log.Println("本地未找到 .env 檔案，將直接讀取系統環境變數")
	}

	connStr := os.Getenv("DATABASE_URL")
	if connStr == "" {
		log.Fatal("找不到 DATABASE_URL 環境變數")
	}

	// sql.Open 只驗證參數並建立連線池，不會真的連上資料庫；連線在第一次查詢時建立。
	db, err := sql.Open("postgres", connStr)
	if err != nil {
		log.Fatalf("資料庫連線失敗: %v", err)
	}
	defer db.Close()
	configureDBPool(db)

	configureGinMode()
	r := gin.Default()

	r.Use(corsMiddleware(os.Getenv("CORS_ALLOWED_ORIGINS")))

	r.GET("/", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"status":  "healthy",
			"message": "指數追蹤系統後端 API 正常運行中！",
		})
	})

	// 未設定 GEMINI_API_KEY 時 dailyReportService 保持 nil，
	// 產生端點會回 503，其他 API 不受影響。發布端點只需要資料庫，所以不受此限制。
	dailyReportRepository := dailyreport.NewSQLRepository(db)
	var dailyReportService *dailyreport.Service
	if apiKey := os.Getenv("GEMINI_API_KEY"); apiKey != "" {
		location, locationErr := time.LoadLocation("Asia/Taipei")
		if locationErr != nil {
			log.Fatalf("載入 Asia/Taipei 時區失敗: %v", locationErr)
		}
		dailyReportService = dailyreport.NewService(
			newssearch.NewGDELTClient(newssearch.Config{BaseURL: os.Getenv("GDELT_BASE_URL")}),
			gemini.NewClient(gemini.Config{APIKey: apiKey, Model: os.Getenv("GEMINI_MODEL")}),
			dailyReportRepository,
			location,
		)
	} else {
		log.Println("GEMINI_API_KEY 未設定，AI 日報產生功能停用")
	}

	// /api/v1 的端點會查資料庫或打外部 API，依來源 IP 加上全域上限限流；
	// 首頁 / 不碰資料庫，保留給排程與健康檢查使用。未設定的欄位使用 ratelimit 套件的預設值。
	apiLimiter := ratelimit.New(ratelimit.Config{
		PerIPPerMinute:  float64(envPositiveInt("RATE_LIMIT_PER_IP_PER_MINUTE", 0)),
		PerIPBurst:      envPositiveInt("RATE_LIMIT_PER_IP_BURST", 0),
		GlobalPerSecond: float64(envPositiveInt("RATE_LIMIT_GLOBAL_PER_SECOND", 0)),
		GlobalBurst:     envPositiveInt("RATE_LIMIT_GLOBAL_BURST", 0),
		ClientIPHeader:  os.Getenv("RATE_LIMIT_CLIENT_IP_HEADER"),
	})

	v1 := r.Group("/api/v1", apiLimiter.Middleware())
	{
		// 最新新聞快取 5 分鐘、搜尋結果快取 1 分鐘，並限制搜尋打上游的頻率；
		// 預設值見 newsfeed.CacheConfig。
		newsProvider := newsfeed.NewCachedProvider(
			newsfeed.NewCNYESClient(newsfeed.Config{BaseURL: os.Getenv("CNYES_API_BASE_URL")}),
			newsfeed.CacheConfig{},
		)
		v1.GET("/news", newsfeed.NewHandler(newsProvider))

		v1.POST("/admin/daily-reports/generate", dailyreport.NewGenerateHandler(dailyReportService, os.Getenv("DAILY_REPORT_API_TOKEN")))
		v1.POST("/admin/daily-reports/:id/publish", dailyreport.NewPublishHandler(dailyReportRepository, os.Getenv("DAILY_REPORT_API_TOKEN")))

		// GET /api/v1/symbols?market_type=&q=
		// 回傳商品清單，可依市場類型過濾，或以 q 對代碼與名稱做不分大小寫的部分比對。
		v1.GET("/symbols", func(c *gin.Context) {
			marketType := c.Query("market_type")
			searchQuery := c.Query("q")

			// COALESCE 讓可能為 NULL 的欄位掃描成空字串，避免 Scan 到 string 時失敗。
			// 下方的過濾條件會用 AND 接在最後一個 JOIN 的 ON 子句後面：
			// 對 INNER JOIN 而言效果等同 WHERE，但在這段 SQL 之後新增 JOIN 或 WHERE 時要特別注意。
			baseQuery := `
				SELECT 
					s.id,
					es.id AS exchange_symbol_id,
					s.symbol_code, 
					COALESCE(s.name, '') AS name, 
					COALESCE(s.market_type, '') AS market_type, 
					e.name AS exchange_name 
				FROM symbol s
				INNER JOIN exchange_symbol es ON s.id = es.symbol_id
				INNER JOIN exchange e ON es.exchange_id = e.id
			`

			// 使用者輸入一律透過 $n 參數傳入，字串拼接只用來產生參數編號，避免 SQL injection。
			var args []interface{}
			paramIndex := 1

			if marketType != "" {
				baseQuery += fmt.Sprintf(` AND s.market_type = $%d`, paramIndex)
				args = append(args, marketType)
				paramIndex++
			}

			// 前後加 % 做部分比對，代碼與名稱共用同一個參數。
			// 這種寫法用不到一般 B-tree 索引；商品數量變多時可考慮 pg_trgm 索引。
			if searchQuery != "" {
				baseQuery += fmt.Sprintf(` AND (s.symbol_code ILIKE $%d OR s.name ILIKE $%d)`, paramIndex, paramIndex)
				searchTerm := "%" + searchQuery + "%"
				args = append(args, searchTerm)
			}

			baseQuery += ` ORDER BY es.id ASC;`

			rows, err := db.Query(baseQuery, args...)
			if err != nil {
				log.Println("資料庫查詢失敗:", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "查詢商品清單失敗"})
				return
			}
			defer rows.Close()

			var symbols []SymbolResponse
			for rows.Next() {
				var s SymbolResponse
				// 單筆資料格式異常時記錄後略過，不讓整個清單失敗。
				if err := rows.Scan(&s.ID, &s.ExchangeSymbolID, &s.SymbolCode, &s.Name, &s.MarketType, &s.ExchangeName); err != nil {
					log.Println("⚠️ 資料解析錯誤 (請檢查欄位名稱或型別):", err)
					continue
				}
				symbols = append(symbols, s)
			}

			// nil slice 會序列化成 null，改成空陣列讓前端可以直接迭代。
			if symbols == nil {
				symbols = []SymbolResponse{}
			}

			c.JSON(http.StatusOK, symbols)
		})

		// GET /api/v1/klines?exchange_symbol_id=
		// 回傳最近最多 100 根日 K 線與技術指標，指標在後端計算，前端只負責繪圖。
		v1.GET("/klines", func(c *gin.Context) {
			exchangeSymbolID, err := strconv.Atoi(c.Query("exchange_symbol_id"))
			if err != nil || exchangeSymbolID <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_exchange_symbol_id"})
				return
			}

			// 先確認商品存在，才能區分「商品不存在（404）」與「商品存在但尚無 K 線（回傳空陣列）」。
			var exists bool
			if err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM exchange_symbol WHERE id = $1)", exchangeSymbolID).Scan(&exists); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "exchange_symbol_lookup_failed"})
				return
			}
			if !exists {
				c.JSON(http.StatusNotFound, gin.H{"error": "exchange_symbol_not_found"})
				return
			}
			// 多抓 30 根作為 EMA/RSI 熱身期，計算後只回傳最新 100 根。
			// 查詢使用 idx_klines_exchange_symbol_interval_time 索引，ORDER BY ... DESC LIMIT 不需排序整張表。
			query := `SELECT time, open_price, high_price, low_price, close_price 
					  FROM klines 
					  WHERE exchange_symbol_id = $1 AND interval = '1d'
					  ORDER BY time DESC
					  LIMIT 130;`

			rows, err := db.Query(query, exchangeSymbolID)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			defer rows.Close()

			klines := make([]KlineResponse, 0)
			var closePrices []float64

			for rows.Next() {
				var t time.Time
				var k KlineResponse
				err := rows.Scan(&t, &k.Open, &k.High, &k.Low, &k.Close)
				if err != nil {
					continue
				}
				k.Time = t.Unix()
				klines = append(klines, k)
				closePrices = append(closePrices, k.Close)
			}

			if len(klines) == 0 {
				c.JSON(http.StatusOK, klines)
				return
			}

			// SQL 以最新資料優先限制筆數；指標計算前恢復為時間正序。
			slices.Reverse(klines)
			slices.Reverse(closePrices)

			// 每個指標都回傳與 closePrices 等長的陣列，索引與 klines 一一對應。
			dif, dea, hist := calculateMACD(closePrices)
			ma7 := calculateSMA(closePrices, 7)
			ma25 := calculateSMA(closePrices, 25)
			bbUpper, bbMiddle, bbLower := calculateBollingerBands(closePrices, 20, 2.0)
			rsi := calculateRSI(closePrices, 14)

			for i := 0; i < len(klines); i++ {
				klines[i].Dif = dif[i]
				klines[i].Dea = dea[i]
				klines[i].Hist = hist[i]
				klines[i].Ma7 = ma7[i]
				klines[i].Ma25 = ma25[i]
				klines[i].BbiUpper = bbUpper[i]
				klines[i].BbiMiddle = bbMiddle[i]
				klines[i].BbiLower = bbLower[i]
				klines[i].Rsi = rsi[i]
			}

			// 移除 30 根熱身資料，API 最多回傳 100 根。
			// 資料不足 30 根時全部保留，此時前段指標尚未穩定（例如 RSI 前 14 根為 0）。
			if len(klines) > 30 {
				klines = klines[30:]
			}

			c.JSON(http.StatusOK, klines)
		})

		// GET /api/v1/reports
		// 只回傳已發布的日報，新到舊排序。目前沒有分頁，日報數量變多時需要加上 LIMIT。
		// 沒有資料時會回傳 null（nil slice），前端 fetchReports 已將 null 視為空陣列。
		v1.GET("/reports", func(c *gin.Context) {
			rows, err := db.Query("SELECT id, title, summary, COALESCE(cover_image_url, ''), is_premium, published_at FROM daily_reports WHERE status = 'published' AND published_at IS NOT NULL ORDER BY published_at DESC")
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			defer rows.Close()

			var reports []DailyReport
			for rows.Next() {
				var r DailyReport
				if err := rows.Scan(&r.ID, &r.Title, &r.Summary, &r.CoverImageURL, &r.IsPremium, &r.PublishedAt); err != nil {
					continue
				}
				reports = append(reports, r)
			}
			c.JSON(http.StatusOK, reports)
		})

		// GET /api/v1/reports/:id
		// 草稿與封存的日報一律回 404，避免未發布內容被猜 ID 讀到。
		// 非數字 ID 與資料庫錯誤目前也都回 404。
		v1.GET("/reports/:id", func(c *gin.Context) {
			id := c.Param("id")
			var r DailyReport
			err := db.QueryRow("SELECT id, title, summary, content, COALESCE(cover_image_url, ''), is_premium, published_at FROM daily_reports WHERE id = $1 AND status = 'published' AND published_at IS NOT NULL", id).
				Scan(&r.ID, &r.Title, &r.Summary, &r.Content, &r.CoverImageURL, &r.IsPremium, &r.PublishedAt)

			if err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "找不到該篇日報"})
				return
			}
			c.JSON(http.StatusOK, r)
		})
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if err := runHTTPServer(newHTTPServer(":"+port, r)); err != nil {
		log.Fatalf("HTTP 伺服器異常停止: %v", err)
	}
}

// =========================================================================
// 技術指標演算法
//
// 所有函式輸入依時間正序排列的收盤價，輸出與輸入等長的陣列，
// 資料不足時對應位置維持 0 或採下方註明的替代值，呼叫端不需另外處理長度。
// =========================================================================

// calculateSMA 計算簡單移動平均線，以滑動視窗累加維持 O(n)。
// 前 period-1 筆尚未滿一個週期，改用目前為止的平均值，讓線條從第一根 K 線就連續顯示。
func calculateSMA(prices []float64, period int) []float64 {
	sma := make([]float64, len(prices))
	if len(prices) < period {
		return sma
	}
	var sum float64
	for i := 0; i < period; i++ {
		sum += prices[i]
		sma[i] = sum / float64(i+1)
	}
	sma[period-1] = sum / float64(period)

	for i := period; i < len(prices); i++ {
		sum = sum - prices[i-period] + prices[i]
		sma[i] = sum / float64(period)
	}
	return sma
}

// calculateEMA 計算指數移動平均線，以第一筆價格作為初始值，
// 因此前段數值會受初始值影響，這也是 /klines 多抓熱身資料的原因。
func calculateEMA(prices []float64, period int) []float64 {
	ema := make([]float64, len(prices))
	if len(prices) == 0 {
		return ema
	}
	alpha := 2.0 / (float64(period) + 1.0)
	ema[0] = prices[0]
	for i := 1; i < len(prices); i++ {
		ema[i] = prices[i]*alpha + ema[i-1]*(1.0-alpha)
	}
	return ema
}

// calculateMACD 回傳 DIF（EMA12 - EMA26）、DEA（DIF 的 EMA9）與柱狀圖（DIF - DEA）。
// 柱狀圖沒有乘以 2，與部分看盤軟體的慣例不同。
func calculateMACD(prices []float64) ([]float64, []float64, []float64) {
	length := len(prices)
	dif := make([]float64, length)
	hist := make([]float64, length)
	if length == 0 {
		return dif, dif, dif
	}
	ema12 := calculateEMA(prices, 12)
	ema26 := calculateEMA(prices, 26)
	for i := 0; i < length; i++ {
		dif[i] = ema12[i] - ema26[i]
	}
	dea := calculateEMA(dif, 9)
	for i := 0; i < length; i++ {
		hist[i] = dif[i] - dea[i]
	}
	return dif, dea, hist
}

// calculateBollingerBands 回傳上軌、中軌（SMA）與下軌，k 為標準差倍數。
// 未滿一個週期時上下軌等於收盤價，避免畫出沒有意義的通道。
// 標準差使用母體標準差（除以 period）。
func calculateBollingerBands(prices []float64, period int, k float64) ([]float64, []float64, []float64) {
	length := len(prices)
	upper := make([]float64, length)
	middle := calculateSMA(prices, period)
	lower := make([]float64, length)

	for i := 0; i < length; i++ {
		if i < period-1 {
			upper[i] = prices[i]
			lower[i] = prices[i]
			continue
		}
		var variance float64
		for j := i - period + 1; j <= i; j++ {
			variance += math.Pow(prices[j]-middle[i], 2)
		}
		stdDev := math.Sqrt(variance / float64(period))
		upper[i] = middle[i] + k*stdDev
		lower[i] = middle[i] - k*stdDev
	}
	return upper, middle, lower
}

// calculateRSI 以 Wilder 平滑法計算 RSI：第一個值使用前 period 筆漲跌幅的簡單平均，
// 之後以 (前值 * (period-1) + 本期) / period 遞推。前 period 筆沒有足夠資料，維持 0。
func calculateRSI(prices []float64, period int) []float64 {
	length := len(prices)
	rsi := make([]float64, length)
	if length <= period {
		return rsi
	}

	gains := make([]float64, length)
	losses := make([]float64, length)

	for i := 1; i < length; i++ {
		change := prices[i] - prices[i-1]
		if change > 0 {
			gains[i] = change
		} else {
			losses[i] = -change
		}
	}

	var avgGain, avgLoss float64
	for i := 1; i <= period; i++ {
		avgGain += gains[i]
		avgLoss += losses[i]
	}
	avgGain /= float64(period)
	avgLoss /= float64(period)

	if avgLoss == 0 {
		rsi[period] = 100
	} else {
		rsi[period] = 100 - (100 / (1 + avgGain/avgLoss))
	}

	for i := period + 1; i < length; i++ {
		avgGain = (avgGain*float64(period-1) + gains[i]) / float64(period)
		avgLoss = (avgLoss*float64(period-1) + losses[i]) / float64(period)

		if avgLoss == 0 {
			rsi[i] = 100
		} else {
			rsi[i] = 100 - (100 / (1 + avgGain/avgLoss))
		}
	}
	return rsi
}
