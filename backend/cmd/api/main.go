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
)

// SymbolResponse 定義商品清單的回傳格式
type SymbolResponse struct {
	ID               int    `json:"id"`
	ExchangeSymbolID int    `json:"exchange_symbol_id"`
	SymbolCode       string `json:"symbol_code"`
	Name             string `json:"name"`
	MarketType       string `json:"market_type"`
	ExchangeName     string `json:"exchange_name"` // 這是 JOIN 拿到的交易所名稱
}

// 升級回應結構體：包進所有全新指標
type KlineResponse struct {
	Time  int64   `json:"time"`
	Open  float64 `json:"open"`
	High  float64 `json:"high"`
	Low   float64 `json:"low"`
	Close float64 `json:"close"`
	// MACD
	Dif  float64 `json:"dif"`
	Dea  float64 `json:"dea"`
	Hist float64 `json:"hist"`
	// MA 線
	Ma7  float64 `json:"ma7"`
	Ma25 float64 `json:"ma25"`
	// 布林帶
	BbiUpper  float64 `json:"bbiUpper"`
	BbiMiddle float64 `json:"bbiMiddle"`
	BbiLower  float64 `json:"bbiLower"`
	// RSI
	Rsi float64 `json:"rsi"`
}

type DailyReport struct {
	ID            int       `json:"id"`
	Title         string    `json:"title"`
	Summary       string    `json:"summary"`
	Content       string    `json:"content"`
	CoverImageURL string    `json:"cover_image_url"`
	IsPremium     bool      `json:"is_premium"`
	PublishedAt   time.Time `json:"published_at"`
}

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

	v1 := r.Group("/api/v1")
	{
		newsProvider := newsfeed.NewCachedProvider(
			newsfeed.NewCNYESClient(newsfeed.Config{BaseURL: os.Getenv("CNYES_API_BASE_URL")}),
			5*time.Minute,
		)
		v1.GET("/news", newsfeed.NewHandler(newsProvider))

		v1.POST("/admin/daily-reports/generate", dailyreport.NewGenerateHandler(dailyReportService, os.Getenv("DAILY_REPORT_API_TOKEN")))
		v1.POST("/admin/daily-reports/:id/publish", dailyreport.NewPublishHandler(dailyReportRepository, os.Getenv("DAILY_REPORT_API_TOKEN")))

		// 獲取商品清單與動態搜尋 API
		v1.GET("/symbols", func(c *gin.Context) {
			marketType := c.Query("market_type")
			searchQuery := c.Query("q") // 接收前端傳來名叫 'q' 的搜尋字串

			// 修改 SQL 查詢：加入 COALESCE 防止 NULL 炸掉程式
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

			// 用來存放要帶入 SQL 的動態參數 (防止 SQL Injection)
			var args []interface{}
			paramIndex := 1

			// 判斷是否需要過濾市場類型
			if marketType != "" {
				baseQuery += fmt.Sprintf(` AND s.market_type = $%d`, paramIndex)
				args = append(args, marketType)
				paramIndex++
			}

			// 判斷是否有搜尋關鍵字 (使用 ILIKE 達成不分大小寫的模糊搜尋)
			if searchQuery != "" {
				baseQuery += fmt.Sprintf(` AND (s.symbol_code ILIKE $%d OR s.name ILIKE $%d)`, paramIndex, paramIndex)
				// 例如搜尋 "btc"，就會變成找包含 btc 的代碼或中文名稱
				searchTerm := "%" + searchQuery + "%"
				args = append(args, searchTerm)
			}

			baseQuery += ` ORDER BY es.id ASC;`

			// 執行查詢，將 args 展開帶入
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
				// 把錯誤印出來：這樣萬一還是錯，我們看終端機就知道兇手是哪個欄位！
				if err := rows.Scan(&s.ID, &s.ExchangeSymbolID, &s.SymbolCode, &s.Name, &s.MarketType, &s.ExchangeName); err != nil {
					log.Println("⚠️ 資料解析錯誤 (請檢查欄位名稱或型別):", err)
					continue
				}
				symbols = append(symbols, s)
			}

			// 確保如果沒有資料時，回傳的是 [] 而不是 null，避免前端炸掉
			if symbols == nil {
				symbols = []SymbolResponse{}
			}

			c.JSON(http.StatusOK, symbols)
		})

		// 獲取 K 線與技術指標 API
		v1.GET("/klines", func(c *gin.Context) {
			exchangeSymbolID, err := strconv.Atoi(c.Query("exchange_symbol_id"))
			if err != nil || exchangeSymbolID <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_exchange_symbol_id"})
				return
			}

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

			// 記憶體一擊流：一次算好所有技術指標
			dif, dea, hist := calculateMACD(closePrices)
			ma7 := calculateSMA(closePrices, 7)
			ma25 := calculateSMA(closePrices, 25)
			bbUpper, bbMiddle, bbLower := calculateBollingerBands(closePrices, 20, 2.0)
			rsi := calculateRSI(closePrices, 14)

			// 將算好的指標數據塞回原本的 klines 陣列中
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

			// 移除最多 30 根熱身資料，API 最多回傳 100 根。
			if len(klines) > 30 {
				klines = klines[30:]
			}

			c.JSON(http.StatusOK, klines)
		})

		// 取得日報列表 API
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

		// 2. 取得單篇日報內文 API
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
// 技術指標核心演算法 (純 Go 實作)
// =========================================================================

// 1. 計算簡單移動平均線 (SMA)
func calculateSMA(prices []float64, period int) []float64 {
	sma := make([]float64, len(prices))
	if len(prices) < period {
		return sma
	}
	var sum float64
	for i := 0; i < period; i++ {
		sum += prices[i]
		sma[i] = sum / float64(i+1) // 前期未滿週期時的平滑處理
	}
	sma[period-1] = sum / float64(period)

	for i := period; i < len(prices); i++ {
		sum = sum - prices[i-period] + prices[i]
		sma[i] = sum / float64(period)
	}
	return sma
}

// 2. 計算指數移動平均線 (EMA)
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

// 3. 計算 MACD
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

// 4. 計算布林帶 (Bollinger Bands)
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
		// 計算標準差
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

// 5. 計算 RSI (14) - Wilder's Smoothing 標準算法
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
