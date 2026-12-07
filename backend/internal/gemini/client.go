// Package gemini 是 Google Gemini generateContent API 的精簡客戶端，
// 只實作日報需要的 structured output（JSON Schema）功能。
package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	defaultModel   = "gemini-3.6-flash"
	// 限制讀取上限，避免異常的大型回應耗盡記憶體；正常的日報回應遠小於此值。
	maxResponseBytes = 4 << 20
)

// Config 中空白的欄位會使用預設值；HTTPClient 主要供測試注入。
type Config struct {
	APIKey     string
	Model      string
	BaseURL    string
	HTTPClient *http.Client
}

// Client 可被多個 goroutine 共用。
type Client struct {
	apiKey     string
	model      string
	baseURL    string
	httpClient *http.Client
}

func NewClient(config Config) *Client {
	model := strings.TrimSpace(config.Model)
	if model == "" {
		model = defaultModel
	}

	baseURL := strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	httpClient := config.HTTPClient
	if httpClient == nil {
		// 產生長篇結構化內容可能需要數十秒，逾時設得比一般 API 寬鬆。
		httpClient = &http.Client{Timeout: 2 * time.Minute}
	}

	return &Client{
		apiKey:     strings.TrimSpace(config.APIKey),
		model:      model,
		baseURL:    baseURL,
		httpClient: httpClient,
	}
}

// ModelName 回傳實際使用的模型名稱，會記錄在日報草稿中以利追查。
func (c *Client) ModelName() string {
	return c.model
}

type generateRequest struct {
	Contents         []content      `json:"contents"`
	GenerationConfig map[string]any `json:"generationConfig,omitempty"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type part struct {
	Text string `json:"text,omitempty"`
}

type generateResponse struct {
	Candidates []struct {
		Content      content `json:"content"`
		FinishReason string  `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
}

type apiErrorResponse struct {
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// GenerateJSON performs the formatting stage without tools and decodes JSON
// that conforms to the supplied schema.
func (c *Client) GenerateJSON(ctx context.Context, prompt string, schema map[string]any, destination any) error {
	if destination == nil {
		return errors.New("destination must not be nil")
	}
	payload := generateRequest{
		Contents: []content{{Role: "user", Parts: []part{{Text: prompt}}}},
		GenerationConfig: map[string]any{
			"responseMimeType":   "application/json",
			"responseJsonSchema": schema,
		},
	}

	result, err := c.generate(ctx, payload)
	if err != nil {
		return err
	}
	text := responseText(result)
	if text == "" {
		return errors.New("Gemini formatting returned empty content")
	}
	if err := json.Unmarshal([]byte(text), destination); err != nil {
		return fmt.Errorf("decode Gemini structured output: %w", err)
	}
	return nil
}

// generate 送出請求並檢查回應是否含有內容。安全機制擋下請求時，
// Gemini 會回 200 但沒有 candidates，這裡把它轉成帶有 BlockReason 的錯誤。
func (c *Client) generate(ctx context.Context, payload generateRequest) (generateResponse, error) {
	if c.apiKey == "" {
		return generateResponse{}, errors.New("Gemini API key is not configured")
	}
	if len(payload.Contents) == 0 || len(payload.Contents[0].Parts) == 0 || strings.TrimSpace(payload.Contents[0].Parts[0].Text) == "" {
		return generateResponse{}, errors.New("prompt must not be empty")
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return generateResponse{}, fmt.Errorf("encode Gemini request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/models/%s:generateContent", c.baseURL, url.PathEscape(c.model))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return generateResponse{}, fmt.Errorf("create Gemini request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// API key 放在標頭而不是網址參數，避免出現在代理伺服器或錯誤訊息記錄的 URL 中。
	req.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return generateResponse{}, fmt.Errorf("call Gemini API: %w", err)
	}
	defer resp.Body.Close()

	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return generateResponse{}, fmt.Errorf("read Gemini response: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		var apiError apiErrorResponse
		if json.Unmarshal(responseBody, &apiError) == nil && apiError.Error.Message != "" {
			return generateResponse{}, fmt.Errorf("Gemini API returned %d: %s", resp.StatusCode, apiError.Error.Message)
		}
		return generateResponse{}, fmt.Errorf("Gemini API returned %d", resp.StatusCode)
	}

	var result generateResponse
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return generateResponse{}, fmt.Errorf("decode Gemini response: %w", err)
	}
	if len(result.Candidates) == 0 || len(result.Candidates[0].Content.Parts) == 0 {
		if result.PromptFeedback.BlockReason != "" {
			return generateResponse{}, fmt.Errorf("Gemini blocked the request: %s", result.PromptFeedback.BlockReason)
		}
		return generateResponse{}, errors.New("Gemini returned no content")
	}
	return result, nil
}

// responseText 串接第一個候選回應的所有文字片段；模型有時會把 JSON 拆成多段回傳。
func responseText(result generateResponse) string {
	var output strings.Builder
	for _, responsePart := range result.Candidates[0].Content.Parts {
		output.WriteString(responsePart.Text)
	}
	return output.String()
}
