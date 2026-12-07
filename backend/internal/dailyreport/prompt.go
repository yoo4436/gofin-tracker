package dailyreport

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"index-system-backend/backend/internal/grounding"
	"text/template"
)

// prompt 放在獨立檔案並在編譯時嵌入，修改內容時不用處理 Go 字串跳脫，
// 部署時也不必另外附帶檔案。修改後請記得遞增 PromptVersion。
//
//go:embed prompts/format_report.tmpl
var formatPromptSource string

// 使用 template.Must 讓 prompt 語法錯誤在程式啟動時就失敗，而不是等到產生日報時才發現。
var formatPromptTemplate = template.Must(template.New("daily-report-format").Parse(formatPromptSource))

type formatPromptData struct {
	ReportDate  string
	Research    string
	SourcesJSON string
}

// buildFormatPrompt 把研究結果與可引用來源清單填入 prompt。
// 來源清單是 validateReport 檢查 URL 的依據，兩者必須來自同一份 metadata。
// 這裡刻意使用 text/template：輸出是給模型的純文字，不需要 HTML 跳脫。
func buildFormatPrompt(reportDate, research string, metadata grounding.Metadata) (string, error) {
	sourcesJSON, err := json.Marshal(metadata.Sources)
	if err != nil {
		return "", fmt.Errorf("encode grounded sources: %w", err)
	}
	data := formatPromptData{
		ReportDate:  reportDate,
		Research:    research,
		SourcesJSON: string(sourcesJSON),
	}
	return executePrompt(formatPromptTemplate, data)
}

func executePrompt(prompt *template.Template, data any) (string, error) {
	var output bytes.Buffer
	if err := prompt.Execute(&output, data); err != nil {
		return "", fmt.Errorf("render daily report prompt: %w", err)
	}
	return output.String(), nil
}
