package dailyreport

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// 用真實的 http.Server 確認：透過 gin 的 ResponseWriter 也能延長單一請求的寫入期限。
func TestExtendWriteDeadlineOutlivesServerWriteTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name     string
		extend   bool
		wantBody bool
	}{
		{name: "without extension the response is cut", extend: false, wantBody: false},
		{name: "with extension the response arrives", extend: true, wantBody: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := gin.New()
			router.GET("/slow", func(c *gin.Context) {
				if tt.extend {
					extendWriteDeadline(c.Writer, 2*time.Second)
				}
				time.Sleep(300 * time.Millisecond)
				c.String(http.StatusOK, "done")
			})

			server := httptest.NewUnstartedServer(router)
			server.Config.WriteTimeout = 100 * time.Millisecond
			server.Start()
			defer server.Close()

			response, err := http.Get(server.URL + "/slow")
			gotBody := false
			if err == nil {
				body, readErr := io.ReadAll(response.Body)
				response.Body.Close()
				gotBody = readErr == nil && string(body) == "done"
			}
			if gotBody != tt.wantBody {
				t.Fatalf("got body = %v, want %v (err=%v)", gotBody, tt.wantBody, err)
			}
		})
	}
}
