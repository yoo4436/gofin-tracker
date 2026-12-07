package dailyreport

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const adminTokenHeader = "X-Daily-Report-Token"

// generateWriteTimeout 需涵蓋最壞情況：GDELT 最多三次請求（各 75 秒加重試等待）
// 再加上 Gemini 最長 2 分鐘，因此高於伺服器全域的 WriteTimeout。
const generateWriteTimeout = 7 * time.Minute

type GenerateService interface {
	Generate(ctx context.Context, options GenerateOptions) (GenerateResult, error)
}

type PublishService interface {
	Publish(ctx context.Context, reportID int) (PublishResult, error)
}

type generateRequest struct {
	AsOf   string `json:"as_of"`
	DryRun bool   `json:"dry_run"`
}

func NewGenerateHandler(service GenerateService, adminToken string) gin.HandlerFunc {
	adminToken = strings.TrimSpace(adminToken)

	return func(c *gin.Context) {
		if service == nil || adminToken == "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "daily_report_service_unavailable"})
			return
		}
		if subtle.ConstantTimeCompare([]byte(c.GetHeader(adminTokenHeader)), []byte(adminToken)) != 1 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		// 驗證通過後才延長寫入期限，避免未授權請求藉此長時間佔用連線。
		extendWriteDeadline(c.Writer, generateWriteTimeout)

		var request generateRequest
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil && err != io.EOF {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request", "message": "body must be valid JSON"})
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request", "message": "body must contain one JSON object"})
			return
		}

		var asOf time.Time
		if request.AsOf != "" {
			parsed, err := time.Parse(time.RFC3339, request.AsOf)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request", "message": "as_of must use RFC3339 format"})
				return
			}
			asOf = parsed
		}

		result, err := service.Generate(c.Request.Context(), GenerateOptions{AsOf: asOf, DryRun: request.DryRun})
		if err != nil {
			log.Printf("generate daily report: %v", err)
			status := http.StatusBadGateway
			code := "daily_report_generation_failed"
			if errors.Is(err, ErrInvalidAIResponse) {
				code = "invalid_ai_response"
			}
			c.JSON(status, gin.H{"error": code})
			return
		}

		status := http.StatusOK
		if result.Created {
			status = http.StatusCreated
		}
		c.JSON(status, result)
	}
}

func NewPublishHandler(service PublishService, adminToken string) gin.HandlerFunc {
	adminToken = strings.TrimSpace(adminToken)

	return func(c *gin.Context) {
		if service == nil || adminToken == "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "daily_report_service_unavailable"})
			return
		}
		if subtle.ConstantTimeCompare([]byte(c.GetHeader(adminTokenHeader)), []byte(adminToken)) != 1 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}

		reportID, err := strconv.Atoi(c.Param("id"))
		if err != nil || reportID <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_report_id"})
			return
		}

		result, err := service.Publish(c.Request.Context(), reportID)
		if err != nil {
			log.Printf("publish daily report %d: %v", reportID, err)
			switch {
			case errors.Is(err, ErrDailyReportNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "daily_report_not_found"})
			case errors.Is(err, ErrDailyReportNotDraft):
				c.JSON(http.StatusConflict, gin.H{"error": "daily_report_not_draft"})
			case errors.Is(err, ErrDailyReportNotPublishable):
				c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "daily_report_not_publishable"})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": "daily_report_publish_failed"})
			}
			return
		}

		c.JSON(http.StatusOK, result)
	}
}

// extendWriteDeadline 只放寬目前這個請求的寫入期限，其他端點仍受伺服器全域逾時保護。
// 測試用的 ResponseRecorder 不支援設定期限，此時直接略過。
func extendWriteDeadline(writer http.ResponseWriter, timeout time.Duration) {
	err := http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(timeout))
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		log.Printf("extend write deadline: %v", err)
	}
}
