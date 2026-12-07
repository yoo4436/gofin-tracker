package dailyreport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// 發布失敗的原因，由資料庫函式拋出的 SQLSTATE 轉換而來，handler 依此決定 HTTP 狀態碼。
var (
	ErrDailyReportNotFound       = errors.New("daily report not found")
	ErrDailyReportNotDraft       = errors.New("daily report is not a draft")
	ErrDailyReportNotPublishable = errors.New("daily report is not publishable")
)

// SQLRepository 以 PostgreSQL（Supabase）實作日報的讀寫。
type SQLRepository struct {
	db *sql.DB
}

func NewSQLRepository(db *sql.DB) *SQLRepository {
	return &SQLRepository{db: db}
}

// FindByDate 查詢指定日期的日報；找不到時回傳 found=false 而不是錯誤。
func (r *SQLRepository) FindByDate(ctx context.Context, reportDate string) (int, string, bool, error) {
	var id int
	var status string
	err := r.db.QueryRowContext(ctx, `
		SELECT id, status
		FROM daily_reports
		WHERE report_date = $1
	`, reportDate).Scan(&id, &status)
	if err == sql.ErrNoRows {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return id, status, true, nil
}

// SaveDraft 在同一個交易內寫入日報、項目與來源，任何一步失敗都整筆回滾，
// 不會留下缺少項目或來源的半成品草稿。
//
// report_date 有唯一索引：並行請求搶先寫入時，這裡改回傳既有日報的 ID 與 created=false。
func (r *SQLRepository) SaveDraft(ctx context.Context, reportDate, model, promptVersion string, report Report) (int, bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	// Commit 成功後再 Rollback 不會有作用，所以可以無條件 defer。
	defer tx.Rollback()

	var reportID int
	err = tx.QueryRowContext(ctx, `
		INSERT INTO daily_reports (
			title, summary, content, is_premium, status, published_at,
			report_date, ai_model, prompt_version
		)
		VALUES ($1, $2, $3, false, 'draft', NULL, $4, $5, $6)
		ON CONFLICT (report_date) WHERE report_date IS NOT NULL DO NOTHING
		RETURNING id
	`, report.Title, report.Summary, RenderMarkdown(report), reportDate, model, promptVersion).Scan(&reportID)
	// ON CONFLICT DO NOTHING 時 RETURNING 不會有資料列，代表同一天已有日報。
	if err == sql.ErrNoRows {
		if err := tx.QueryRowContext(ctx, `SELECT id FROM daily_reports WHERE report_date = $1`, reportDate).Scan(&reportID); err != nil {
			return 0, false, fmt.Errorf("find concurrently created report: %w", err)
		}
		return reportID, false, nil
	}
	if err != nil {
		return 0, false, err
	}

	for itemIndex, item := range report.Items {
		var itemID int
		body := "### 焦點新聞總覽\n\n" + item.Overview + "\n\n### 多角度深入分析與長期影響\n\n" + item.Analysis
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO daily_report_items (report_id, position, headline, body)
			VALUES ($1, $2, $3, $4)
			RETURNING id
		`, reportID, itemIndex+1, item.Headline, body).Scan(&itemID); err != nil {
			return 0, false, err
		}

		for sourceIndex, source := range item.Sources {
			var publishedAt any
			if source.PublishedAt != "" {
				parsed, err := time.Parse(time.RFC3339, source.PublishedAt)
				if err != nil {
					return 0, false, err
				}
				publishedAt = parsed
			}

			// 同一篇新聞可能被不同日報引用，以 URL upsert 共用同一筆 news_sources，
			// 並只用非空的新值補齊舊資料，避免後來較不完整的資訊蓋掉原本內容。
			var sourceID int
			if err := tx.QueryRowContext(ctx, `
				INSERT INTO news_sources (url, title, publisher_name, source_published_at)
				VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), $4)
				ON CONFLICT (url) DO UPDATE SET
					title = COALESCE(EXCLUDED.title, news_sources.title),
					publisher_name = COALESCE(EXCLUDED.publisher_name, news_sources.publisher_name),
					source_published_at = COALESCE(EXCLUDED.source_published_at, news_sources.source_published_at)
				RETURNING id
			`, source.URL, source.Title, source.Publisher, publishedAt).Scan(&sourceID); err != nil {
				return 0, false, err
			}

			if _, err := tx.ExecContext(ctx, `
				INSERT INTO report_item_sources (report_item_id, source_id, position)
				VALUES ($1, $2, $3)
			`, itemID, sourceID, sourceIndex+1); err != nil {
				return 0, false, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return reportID, true, nil
}

// Publish 呼叫資料庫函式 publish_daily_report，由資料庫負責鎖定資料列與檢查發布條件，
// 確保狀態轉換規則只維護在一個地方。
func (r *SQLRepository) Publish(ctx context.Context, reportID int) (PublishResult, error) {
	var result PublishResult
	err := r.db.QueryRowContext(ctx, `
		SELECT id, status, published_at
		FROM public.publish_daily_report($1)
	`, reportID).Scan(&result.ID, &result.Status, &result.PublishedAt)
	if err == nil {
		return result, nil
	}

	var postgresError *pq.Error
	if errors.As(err, &postgresError) {
		// 錯誤碼對應 migration 中 publish_daily_report 的 RAISE ... USING ERRCODE。
		switch string(postgresError.Code) {
		case "P0002":
			return PublishResult{}, fmt.Errorf("%w: %v", ErrDailyReportNotFound, err)
		case "P0001":
			return PublishResult{}, fmt.Errorf("%w: %v", ErrDailyReportNotDraft, err)
		case "23514":
			return PublishResult{}, fmt.Errorf("%w: %v", ErrDailyReportNotPublishable, err)
		}
	}
	return PublishResult{}, err
}
