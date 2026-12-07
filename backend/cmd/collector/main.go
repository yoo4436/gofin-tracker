// Command collector 從 Binance 公開 API 抓取日 K 線並寫入 klines 資料表。
//
// 設計為一次性執行（由排程或手動觸發），逐一處理資料庫中所有 Binance 商品；
// 單一商品失敗只記錄 log，不中斷其他商品。需要 DATABASE_URL 環境變數。
package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/joho/godotenv"
	_ "github.com/lib/pq"
)

const (
	binanceKlinesURL = "https://api.binance.com/api/v3/klines"
	klineInterval    = "1d"
	// 每次重抓最近 500 根，重複執行也只會更新既有資料，漏跑幾天時可自動補齊。
	klineLimit = 500
)

// exchangeSymbol 是要收集的商品，TradingPairCode 為 Binance 交易對代碼（如 BTCUSDT）。
type exchangeSymbol struct {
	ID              int
	TradingPairCode string
}

func main() {
	if err := godotenv.Load(); err != nil {
		log.Println(".env not found; using environment variables")
	}
	connStr := os.Getenv("DATABASE_URL")
	if connStr == "" {
		log.Fatal("DATABASE_URL is required")
	}
	db, err := sql.Open("postgres", connStr)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer db.Close()
	// sql.Open 不會實際連線，先 Ping 讓連線設定錯誤在開始抓資料前就失敗。
	if err := db.Ping(); err != nil {
		log.Fatalf("connect database: %v", err)
	}

	products, err := loadBinanceSymbols(db)
	if err != nil {
		log.Fatalf("load exchange symbols: %v", err)
	}
	if len(products) == 0 {
		log.Println("no active Binance exchange symbols with a trading_pair_code")
		return
	}

	client := &http.Client{Timeout: 30 * time.Second}
	failed := 0
	for _, product := range products {
		if err := collectKlines(client, db, product); err != nil {
			failed++
			log.Printf("collect %s (exchange_symbol_id=%d): %v", product.TradingPairCode, product.ID, err)
		}
	}
	log.Printf("collector finished: total=%d succeeded=%d failed=%d", len(products), len(products)-failed, failed)
}

// loadBinanceSymbols 取得所有掛在 Binance 且已設定交易對代碼的商品。
// 交易所名稱不分大小寫比對，空白的交易對代碼視為未設定。
func loadBinanceSymbols(db *sql.DB) ([]exchangeSymbol, error) {
	rows, err := db.Query(`
		SELECT es.id, es.trading_pair_code
		FROM exchange_symbol es
		JOIN exchange e ON e.id = es.exchange_id
		WHERE LOWER(e.name) = 'binance'
		  AND NULLIF(TRIM(es.trading_pair_code), '') IS NOT NULL
		ORDER BY es.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var products []exchangeSymbol
	for rows.Next() {
		var product exchangeSymbol
		if err := rows.Scan(&product.ID, &product.TradingPairCode); err != nil {
			return nil, err
		}
		products = append(products, product)
	}
	return products, rows.Err()
}

// collectKlines 抓取單一商品的 K 線並逐筆 upsert。
//
// 目前每根 K 線各執行一次 INSERT 且沒有包在交易中：中途失敗時已寫入的資料會保留，
// 下次執行會補齊。商品數量變多時可改為批次寫入以減少資料庫往返。
func collectKlines(client *http.Client, db *sql.DB, product exchangeSymbol) error {
	endpoint, err := url.Parse(binanceKlinesURL)
	if err != nil {
		return err
	}
	query := endpoint.Query()
	query.Set("symbol", product.TradingPairCode)
	query.Set("interval", klineInterval)
	query.Set("limit", strconv.Itoa(klineLimit))
	endpoint.RawQuery = query.Encode()

	resp, err := client.Get(endpoint.String())
	if err != nil {
		return fmt.Errorf("call Binance API: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Binance API returned %s", resp.Status)
	}

	// Binance 以陣列回傳每根 K 線：[開盤時間(ms), 開, 高, 低, 收, 成交量, ...]，
	// 價格與成交量是字串，直接交給 PostgreSQL 轉成 numeric 以保留精度，不經過 float64。
	var rawData [][]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&rawData); err != nil {
		return fmt.Errorf("decode Binance response: %w", err)
	}
	for index, item := range rawData {
		if len(item) < 6 {
			return fmt.Errorf("kline %d has %d fields", index, len(item))
		}
		var openTimeMs int64
		var values [5]string
		if err := json.Unmarshal(item[0], &openTimeMs); err != nil {
			return fmt.Errorf("decode kline %d open time: %w", index, err)
		}
		for i := range values {
			if err := json.Unmarshal(item[i+1], &values[i]); err != nil {
				return fmt.Errorf("decode kline %d field %d: %w", index, i+1, err)
			}
		}

		_, err := db.Exec(`
			INSERT INTO klines (time, exchange_symbol_id, interval, open_price, high_price, low_price, close_price, volume)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			-- 尚未收盤的當日 K 線會被重複抓取：高低點取極值、收盤價與成交量以最新為準。
			-- 開盤價在當日開始後就不會改變，所以不更新。
			ON CONFLICT (time, exchange_symbol_id, interval)
			DO UPDATE SET
				high_price = GREATEST(klines.high_price, EXCLUDED.high_price),
				low_price = LEAST(klines.low_price, EXCLUDED.low_price),
				close_price = EXCLUDED.close_price,
				volume = EXCLUDED.volume`,
			time.UnixMilli(openTimeMs), product.ID, klineInterval,
			values[0], values[1], values[2], values[3], values[4],
		)
		if err != nil {
			return fmt.Errorf("upsert kline %d: %w", index, err)
		}
	}
	log.Printf("stored %d klines for %s (exchange_symbol_id=%d)", len(rawData), product.TradingPairCode, product.ID)
	return nil
}
