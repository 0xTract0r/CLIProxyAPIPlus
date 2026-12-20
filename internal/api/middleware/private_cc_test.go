package middleware

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	"github.com/tidwall/gjson"
)

func TestCCDeferredLogging(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private")
	t.Setenv("CPA_CC_CONFIG", path)
	if err := os.WriteFile(path, []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf(`{"%x":true,"%x":true}`, sha256.Sum256([]byte("ds-retired")), sha256.Sum256([]byte("deepseek-former")))
	if err := os.WriteFile(path+".reserved", []byte(marker), 0600); err != nil {
		t.Fatal(err)
	}

	enc, _ := zstd.NewWriter(nil)
	defer enc.Close()
	for _, enabled := range []bool{false, true} {
		dir := t.TempDir()
		r := gin.New()
		r.Use(ServerRequestLoggingMiddleware(logging.NewFileRequestLogger(enabled, dir, "", 10)))
		r.POST("/v1/responses", func(c *gin.Context) {
			if c.GetHeader("Authorization") == "" {
				c.AbortWithStatus(401)
				return
			}
			data, err := handlers.ReadRequestBody(c)
			if err != nil || !gjson.GetBytes(data, "model").Exists() {
				t.Fatal("decode")
			}
			c.AbortWithStatus(400)
		})
		for _, model := range []string{"cc-1214-sol", "ds-retired", "prefix/deepseek-former(high)", "gpt-6.2-sol"} {
			raw := []byte(`{"input":"` + strings.Repeat("a", 2<<20) + `","model":"` + model + `"}`)
			for _, z := range []bool{false, true} {
				data := raw
				if z {
					data = enc.EncodeAll(raw, nil)
				}
				for _, auth := range []bool{false, true} {
					src := bytes.NewReader(data)
					req := httptest.NewRequest("POST", "/v1/responses", io.NopCloser(src))
					req.ContentLength = -1
					if z {
						req.Header.Set("Content-Encoding", "zstd")
					}
					if auth {
						req.Header.Set("Authorization", "Bearer fixture")
					}
					w := httptest.NewRecorder()
					r.ServeHTTP(w, req)
					if !auth && src.Len() != len(data) {
						t.Fatal("read before authentication")
					}
					if auth && w.Code != 400 {
						t.Fatal("unexpected response")
					}
					files, err := os.ReadDir(dir)
					if err != nil {
						t.Fatal(err)
					}
					if model != "gpt-6.2-sol" && len(files) != 0 {
						t.Fatal("persisted private request")
					}
					if auth && model == "gpt-6.2-sol" && len(files) == 0 {
						t.Fatal("ordinary error log lost")
					}
				}
			}
		}
	}
}
