package main

import (
	"database/sql"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestNewHTTPServerSetsTimeouts(t *testing.T) {
	server := newHTTPServer(":0", nil)

	if server.ReadHeaderTimeout != readHeaderTimeout || server.ReadTimeout != readTimeout ||
		server.WriteTimeout != writeTimeout || server.IdleTimeout != idleTimeout {
		t.Fatalf("unexpected timeouts: %+v", server)
	}
	if server.MaxHeaderBytes != maxHeaderBytes {
		t.Fatalf("MaxHeaderBytes = %d, want %d", server.MaxHeaderBytes, maxHeaderBytes)
	}
}

func TestConfigureGinMode(t *testing.T) {
	t.Cleanup(func() { gin.SetMode(gin.TestMode) })

	t.Setenv(gin.EnvGinMode, "")
	gin.SetMode(gin.DebugMode)
	configureGinMode()
	if gin.Mode() != gin.ReleaseMode {
		t.Fatalf("mode = %q, want release when GIN_MODE is unset", gin.Mode())
	}

	t.Setenv(gin.EnvGinMode, gin.DebugMode)
	gin.SetMode(gin.DebugMode)
	configureGinMode()
	if gin.Mode() != gin.DebugMode {
		t.Fatalf("mode = %q, want explicit GIN_MODE to be kept", gin.Mode())
	}
}

func TestConfigureDBPool(t *testing.T) {
	tests := []struct {
		name        string
		maxOpen     string
		maxIdle     string
		wantMaxOpen int
	}{
		{name: "defaults", wantMaxOpen: defaultDBMaxOpenConns},
		{name: "override", maxOpen: "4", maxIdle: "2", wantMaxOpen: 4},
		{name: "invalid falls back", maxOpen: "abc", maxIdle: "-1", wantMaxOpen: defaultDBMaxOpenConns},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DB_MAX_OPEN_CONNS", tt.maxOpen)
			t.Setenv("DB_MAX_IDLE_CONNS", tt.maxIdle)

			// sql.Open 不會連線，可在沒有資料庫的環境檢查連線池設定。
			db, err := sql.Open("postgres", "postgres://user:pass@127.0.0.1:1/db?sslmode=disable")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			configureDBPool(db)
			if got := db.Stats().MaxOpenConnections; got != tt.wantMaxOpen {
				t.Fatalf("MaxOpenConnections = %d, want %d", got, tt.wantMaxOpen)
			}
		})
	}
}

func TestEnvPositiveInt(t *testing.T) {
	t.Setenv("GOFIN_TEST_INT", "8")
	if got := envPositiveInt("GOFIN_TEST_INT", 1); got != 8 {
		t.Fatalf("envPositiveInt = %d, want 8", got)
	}
	t.Setenv("GOFIN_TEST_INT", "0")
	if got := envPositiveInt("GOFIN_TEST_INT", 1); got != 1 {
		t.Fatalf("envPositiveInt = %d, want fallback 1", got)
	}
}
