// Package dailyreport 負責 AI 日報的產生、驗證、儲存與發布。
//
// 產生流程分兩階段：先由 Researcher 取得新聞索引（目前為 GDELT），
// 再交給 Generator（目前為 Gemini）依 JSON Schema 整理成結構化日報，
// 最後經 validateReport 檢查後才以草稿寫入資料庫，需另外呼叫發布 API 才會公開。
package dailyreport

import (
	"time"

	"index-system-backend/backend/internal/grounding"
)

// PromptVersion 會隨草稿一起存進資料庫，日後調整 prompt 時需同步遞增，
// 才能追查某篇日報是用哪一版 prompt 產生的。
const PromptVersion = "2026-08-10-v3-gdelt"

// Source 是日報項目引用的單一新聞來源。PublishedAt 為 RFC3339 字串，
// 取不到發布時間時保持空字串，而不是猜一個時間。
type Source struct {
	Title       string `json:"title"`
	Publisher   string `json:"publisher"`
	URL         string `json:"url"`
	PublishedAt string `json:"published_at"`
}

// Item 是日報中的一則焦點新聞，對應資料表 daily_report_items 的一列。
type Item struct {
	Category string   `json:"category"`
	Headline string   `json:"headline"`
	Overview string   `json:"overview"`
	Analysis string   `json:"analysis"`
	Sources  []Source `json:"sources"`
}

// Report 是 Gemini 依 reportSchema 回傳的結構化日報，欄位名稱需與 schema 保持一致。
type Report struct {
	ReportDate string `json:"report_date"`
	Title      string `json:"title"`
	Summary    string `json:"summary"`
	Items      []Item `json:"items"`
}

// GenerateOptions 控制單次產生。AsOf 為零值時使用目前時間；
// DryRun 只回傳預覽，不讀寫資料庫，方便調整 prompt 時避免產生多餘草稿。
type GenerateOptions struct {
	AsOf   time.Time
	DryRun bool
}

// 型別別名讓 handler 與測試不必直接依賴 grounding 套件。
type GroundingMetadata = grounding.Metadata
type GroundingSource = grounding.Source

// GenerateResult 是產生 API 的回應。當天已有日報時 Created 為 false 且不附 Report，
// 呼叫端可依 ID 與 Status 判斷要不要接著發布。
type GenerateResult struct {
	ID            int               `json:"id,omitempty"`
	Created       bool              `json:"created"`
	Status        string            `json:"status"`
	ReportDate    string            `json:"report_date"`
	Model         string            `json:"model"`
	PromptVersion string            `json:"prompt_version"`
	Report        *Report           `json:"report,omitempty"`
	Grounding     GroundingMetadata `json:"grounding"`
}

// PublishResult 是發布 API 的回應，PublishedAt 由資料庫函式 publish_daily_report 寫入。
type PublishResult struct {
	ID          int       `json:"id"`
	Status      string    `json:"status"`
	PublishedAt time.Time `json:"published_at"`
}
