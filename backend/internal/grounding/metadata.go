// Package grounding 定義新聞研究結果的來源資訊，
// 讓新聞搜尋（newssearch）與日報產生（dailyreport）共用同一種格式，又不互相依賴。
package grounding

// Metadata 記錄研究階段使用的查詢字串與取得的來源，會隨產生結果回傳，方便人工檢查日報依據。
type Metadata struct {
	SearchQueries []string `json:"search_queries"`
	Sources       []Source `json:"sources"`
}

// Source 是研究階段取得的一筆來源。ObservedAt 是索引服務看到文章的時間，
// 不一定等於文章實際發布時間。
type Source struct {
	Title      string `json:"title"`
	Publisher  string `json:"publisher,omitempty"`
	URL        string `json:"url"`
	ObservedAt string `json:"observed_at,omitempty"`
}
