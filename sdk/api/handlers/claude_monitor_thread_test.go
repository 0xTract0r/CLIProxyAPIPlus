package handlers

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestClaudeMonitorHeaderSnapshot(t *testing.T) {
	const id = "abcdef01-0123-4567-8abc-123456789abc"
	for _, tc := range []struct {
		path  string
		count int
		want  string
	}{
		{"/v1/messages", 1, id}, {"/v1/messages", 2, ""}, {"/v1/messages/count_tokens", 1, ""}, {"/v1/responses", 1, ""},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", tc.path, nil)
		for i := 0; i < tc.count; i++ {
			c.Request.Header.Add("X-Claude-Code-Session-Id", id)
		}
		h := NewBaseAPIHandlers(&config.SDKConfig{}, nil)
		ctx, cancel := h.GetContextWithCancel(nil, c, context.Background())
		c.Request.Header.Del("X-Claude-Code-Session-Id")
		cancel()
		if got := coreusage.ClaudeCodeThread(ctx); got != tc.want {
			t.Errorf("path %s count %d: got %q", tc.path, tc.count, got)
		}
	}
}

func TestGetAltHidesInternalChannels(t *testing.T) {
	h := &BaseAPIHandler{}
	for query, want := range map[string]string{
		"alt=cpa-private-title":      "",
		"$alt=cpa-private-title":     "",
		"alt=cc-private-inspection":  "",
		"$alt=cc-private-inspection": "",
		"alt=sse":                    "",
		"alt=json":                   "json",
		"$alt=media":                 "media",
		"":                           "",
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/chat/completions?"+query, nil)
		if got := h.GetAlt(c); got != want {
			t.Fatalf("GetAlt(%q) = %q want %q", query, got, want)
		}
	}
}
