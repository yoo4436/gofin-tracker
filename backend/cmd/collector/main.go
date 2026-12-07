// Command collector 從 Binance 公開 API 抓取日 K 線並寫入 klines 資料表。
//
// 設計為一次性執行（由排程或手動觸發），逐一處理資料庫中所有 Binance 商品；
// 單一商品失敗只記錄 log，不中斷其他商品。需要 DATABASE_URL 環境變數。
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/joho/godotenv"
	"github.com/lib/pq"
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

// collectKlines 抓取單一商品的 K 線並以單一 SQL 批次 upsert。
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

	klines, err := decodeBinanceKlines(resp.Body)
	if err != nil {
		return err
	}
	if err := upsertKlines(context.Background(), db, product.ID, klines); err != nil {
		return err
	}
	log.Printf("stored %d klines for %s (exchange_symbol_id=%d)", len(klines), product.TradingPairCode, product.ID)
	return nil
}

// binanceKline 是一根解析後的 K 線。價格與成交量保留 Binance 回傳的字串，
// 交給 PostgreSQL 轉成 numeric 以保留精度，不經過 float64。
type binanceKline struct {
	OpenTime time.Time
	Open     string
	High     string
	Low      string
	Close    string
	Volume   string
}

// decodeBinanceKlines 解析 Binance 的 K 線陣列：[開盤時間(ms), 開, 高, 低, 收, 成交量, ...]。
// 任何一根格式不符就整批失敗，避免寫入部分錯誤資料。
// 相同開盤時間只保留最後一筆，因為同一個 upsert 陳述式不能更新同一列兩次。
func decodeBinanceKlines(body io.Reader) ([]binanceKline, error) {
	var rawData [][]json.RawMessage
	if err := json.NewDecoder(body).Decode(&rawData); err != nil {
		return nil, fmt.Errorf("decode Binance response: %w", err)
	}

	klines := make([]binanceKline, 0, len(rawData))
	positions := make(map[int64]int, len(rawData))
	for index, item := range rawData {
		if len(item) < 6 {
			return nil, fmt.Errorf("kline %d has %d fields", index, len(item))
		}
		var openTimeMs int64
		var values [5]string
		if err := json.Unmarshal(item[0], &openTimeMs); err != nil {
			return nil, fmt.Errorf("decode kline %d open time: %w", index, err)
		}
		for i := range values {
			if err := json.Unmarshal(item[i+1], &values[i]); err != nil {
				return nil, fmt.Errorf("decode kline %d field %d: %w", index, i+1, err)
			}
		}

		kline := binanceKline{
			OpenTime: time.UnixMilli(openTimeMs).UTC(),
			Open:     values[0],
			High:     values[1],
			Low:      values[2],
			Close:    values[3],
			Volume:   values[4],
		}
		if position, exists := positions[openTimeMs]; exists {
			klines[position] = kline
			continue
		}
		positions[openTimeMs] = len(klines)
		klines = append(klines, kline)
	}
	return klines, nil
}

// upsertKlines 用一個 INSERT ... SELECT FROM unnest(...) 寫入整批 K 線，
// 一次資料庫往返即可完成，而且整批成功或整批失敗。
// lib/pq 的 pq.Array 不支援 []time.Time，所以時間以 RFC3339 字串傳入再轉型。
func upsertKlines(ctx context.Context, db *sql.DB, exchangeSymbolID int, klines []binanceKline) error {
	if len(klines) == 0 {
		return nil
	}

	times := make([]string, len(klines))
	opens := make([]string, len(klines))
	highs := make([]string, len(klines))
	lows := make([]string, len(klines))
	closes := make([]string, len(klines))
	volumes := make([]string, len(klines))
	for i, kline := range klines {
		times[i] = kline.OpenTime.Format(time.RFC3339Nano)
		opens[i] = kline.Open
		highs[i] = kline.High
		lows[i] = kline.Low
		closes[i] = kline.Close
		volumes[i] = kline.Volume
	}

	_, err := db.ExecContext(ctx, `
		INSERT INTO klines (time, exchange_symbol_id, interval, open_price, high_price, low_price, close_price, volume)
		SELECT t.open_time, $1, $2, t.open_price, t.high_price, t.low_price, t.close_price, t.volume
		FROM unnest(
			$3::timestamptz[], $4::numeric[], $5::numeric[], $6::numeric[], $7::numeric[], $8::numeric[]
		) AS t(open_time, open_price, high_price, low_price, close_price, volume)
		-- 尚未收盤的當日 K 線會被重複抓取：高低點取極值、收盤價與成交量以最新為準。
		-- 開盤價在當日開始後就不會改變，所以不更新。
		ON CONFLICT (time, exchange_symbol_id, interval)
		DO UPDATE SET
			high_price = GREATEST(klines.high_price, EXCLUDED.high_price),
			low_price = LEAST(klines.low_price, EXCLUDED.low_price),
			close_price = EXCLUDED.close_price,
			volume = EXCLUDED.volume`,
		exchangeSymbolID, klineInterval,
		pq.Array(times), pq.Array(opens), pq.Array(highs), pq.Array(lows), pq.Array(closes), pq.Array(volumes),
	)
	if err != nil {
		return fmt.Errorf("upsert %d klines: %w", len(klines), err)
	}
	return nil
}
