package main

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDecodeBinanceKlines(t *testing.T) {
	body := `[
		[1700000000000, "1.00000000", "2.00000000", "0.50000000", "1.50000000", "10.0000", 1700086399999],
		[1700086400000, "1.5", "2.5", "1.0", "2.0", "20"],
		[1700086400000, "1.5", "3.0", "1.0", "2.5", "25"]
	]`

	klines, err := decodeBinanceKlines(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(klines) != 2 {
		t.Fatalf("len = %d, want 2 (duplicate open time collapsed)", len(klines))
	}
	if !klines[0].OpenTime.Equal(time.UnixMilli(1700000000000)) || klines[0].Close != "1.50000000" {
		t.Fatalf("unexpected first kline: %+v", klines[0])
	}
	// 重複的開盤時間保留最後一筆，且維持原本的位置。
	if klines[1].High != "3.0" || klines[1].Volume != "25" {
		t.Fatalf("unexpected deduplicated kline: %+v", klines[1])
	}
}

func TestDecodeBinanceKlinesRejectsMalformedRows(t *testing.T) {
	tests := map[string]string{
		"too few fields": `[[1700000000000, "1", "2"]]`,
		"bad open time":  `[["x", "1", "2", "0.5", "1.5", "10"]]`,
		"numeric price":  `[[1700000000000, 1, "2", "0.5", "1.5", "10"]]`,
		"not an array":   `{"code": -1121}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeBinanceKlines(strings.NewReader(body)); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

// TestUpsertKlines 需要可隨意寫入的 PostgreSQL，設定 TEST_DATABASE_URL 才會執行。
// 測試使用暫存表遮蔽同名的 klines，不會修改資料庫中的真實資料。
func TestUpsertKlines(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 暫存表只存在於建立它的連線，限制為單一連線才能讓後續查詢看得到。
	db.SetMaxOpenConns(1)

	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `
		CREATE TEMP TABLE klines (
			"time" timestamptz NOT NULL,
			exchange_symbol_id integer NOT NULL,
			"interval" varchar(5) NOT NULL,
			open_price numeric(18,8) NOT NULL,
			high_price numeric(18,8) NOT NULL,
			low_price numeric(18,8) NOT NULL,
			close_price numeric(18,8) NOT NULL,
			volume numeric(18,4) NOT NULL,
			PRIMARY KEY ("time", exchange_symbol_id, "interval")
		)`); err != nil {
		t.Fatal(err)
	}

	day := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	first := []binanceKline{
		{OpenTime: day.Add(-24 * time.Hour), Open: "1", High: "2", Low: "0.5", Close: "1.5", Volume: "10"},
		{OpenTime: day, Open: "1.5", High: "2.5", Low: "1.0", Close: "2.0", Volume: "20"},
	}
	if err := upsertKlines(ctx, db, 7, first); err != nil {
		t.Fatal(err)
	}

	// 同一天再抓一次：高點變高、低點沒變低、開盤價即使不同也不應被覆寫。
	second := []binanceKline{
		{OpenTime: day, Open: "9.9", High: "3.0", Low: "1.2", Close: "2.8", Volume: "30.12345678"},
	}
	if err := upsertKlines(ctx, db, 7, second); err != nil {
		t.Fatal(err)
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM klines WHERE exchange_symbol_id = 7 AND interval = '1d'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("rows = %d, want 2", count)
	}

	var open, high, low, closePrice, volume string
	if err := db.QueryRowContext(ctx, `
		SELECT open_price::text, high_price::text, low_price::text, close_price::text, volume::text
		FROM klines WHERE "time" = $1 AND exchange_symbol_id = 7`, day).
		Scan(&open, &high, &low, &closePrice, &volume); err != nil {
		t.Fatal(err)
	}
	got := []string{open, high, low, closePrice, volume}
	want := []string{"1.50000000", "3.00000000", "1.00000000", "2.80000000", "30.1235"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("row = %v, want %v", got, want)
		}
	}

	if err := upsertKlines(ctx, db, 7, nil); err != nil {
		t.Fatalf("empty batch: %v", err)
	}
}
