package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	runtimehelps "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// TestGetAuthFileAccountSettings_SyntheticDeviceIDMatchesOAuthOutbound 锁定:管理端
// account-settings 展示的 synthetic_device_id(掩码前 16 hex)与 Claude OAuth 出站
// metadata.user_id.device_id 同源 —— 即生产 c6c3d3ab1 的 SyntheticDeviceID 规则
// (容器 claude_device_id 优先,否则加盐派生),且不受 claude_device_ids 随机池影响。
// v8 修复前出站取随机池值,而管理端仍显示派生值,两者不一致。
func TestGetAuthFileAccountSettings_SyntheticDeviceIDMatchesOAuthOutbound(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	gin.SetMode(gin.TestMode)

	const container = "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee01"
	const pollutedPool = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	authDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(authDir, ".synthetic-device-salt"), []byte("00112233445566778899aabbccddeeff\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		attrs map[string]string
	}{
		{name: "farm-container", attrs: map[string]string{coreauth.ClaudeDeviceIDAttributeKey: container}},
		{name: "salted-synthetic", attrs: map[string]string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fileName := "claude-" + tc.name + ".json"
			attrs := map[string]string{"path": filepath.Join(authDir, fileName)}
			for k, v := range tc.attrs {
				attrs[k] = v
			}
			metadata := map[string]any{
				"type":              "claude",
				"access_token":      "sk-ant-oat01-management-parity-not-real",
				"claude_device_ids": []string{pollutedPool},
			}
			// 账号文件形态:claude_device_id 存在 metadata,注册时水合进 Attributes。
			if v, ok := tc.attrs[coreauth.ClaudeDeviceIDAttributeKey]; ok {
				metadata[coreauth.ClaudeDeviceIDAttributeKey] = v
			}
			record := &coreauth.Auth{
				ID:         fileName,
				FileName:   fileName,
				Provider:   "claude",
				Attributes: attrs,
				Metadata:   metadata,
			}
			manager := coreauth.NewManager(&memoryAuthStore{}, nil, nil)
			if _, err := manager.Register(context.Background(), record); err != nil {
				t.Fatal(err)
			}
			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/auth-files/account-settings?name="+fileName, nil)
			h.GetAuthFileAccountSettings(ctx)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
			}
			var resp authFileAccountSettingsResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}

			stored, _ := manager.GetByID(fileName)
			outbound := runtimehelps.ClaudeOAuthDeviceID(authDir, stored, "sk-ant-oat01-management-parity-not-real")
			if outbound == pollutedPool {
				t.Fatalf("outbound OAuth device id came from the polluted random pool")
			}
			if tc.name == "farm-container" && outbound != container {
				t.Fatalf("farm outbound device id = %q, want container %q", outbound, container)
			}
			if want := outbound[:16] + "…"; resp.AccountSettings.SyntheticDeviceID != want {
				t.Fatalf("management synthetic_device_id = %q, want outbound prefix %q", resp.AccountSettings.SyntheticDeviceID, want)
			}
		})
	}
}
