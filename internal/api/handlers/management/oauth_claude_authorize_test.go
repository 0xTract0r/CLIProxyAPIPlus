package management

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestClaudeOAuthV8CallbackPreservesURLSafeState(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, form := range []string{"json", "redirect_url", "query"} {
		t.Run(form, func(t *testing.T) {
			authDir := t.TempDir()
			handler := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil)
			router := gin.New()
			router.POST("/v8/management/oauth/callback", handler.PostOAuthCallbackV8)
			router.GET("/v8/management/oauth/callback", handler.GetOAuthCallbackV8)
			state := strings.Repeat("Ab9-_", 8) + "AbA"
			RegisterOAuthSession(state, "anthropic")
			defer CancelOAuthSession(state)

			callbackRequest := func(callbackState string) *http.Request {
				values := map[string]string{"provider": "claude", "code": "callback-code", "state": callbackState}
				query := url.Values{}
				for key, value := range values {
					query.Set(key, value)
				}
				if form == "query" {
					return httptest.NewRequest(http.MethodGet, "/v8/management/oauth/callback?"+query.Encode(), nil)
				}
				if form == "redirect_url" {
					values = map[string]string{"redirect_url": "http://localhost:54545/callback?" + query.Encode()}
				}
				doc := ojson.NewDocString(`{}`)
				for key, value := range values {
					if errSet := doc.Set(key, value); errSet != nil {
						t.Fatalf("set callback field %s: %v", key, errSet)
					}
				}
				request := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/callback", bytes.NewReader(doc.Bytes()))
				request.Header.Set("Content-Type", "application/json")
				return request
			}

			wrongState := httptest.NewRecorder()
			router.ServeHTTP(wrongState, callbackRequest(strings.ToLower(state)))
			if wrongState.Code != http.StatusNotFound {
				t.Fatalf("wrong-state callback status = %d, want 404: %s", wrongState.Code, wrongState.Body.String())
			}
			entries, errReadDir := os.ReadDir(authDir)
			if errReadDir != nil || len(entries) != 0 {
				t.Fatalf("wrong-state callback wrote a file: entries = %v, error = %v", entries, errReadDir)
			}

			response := httptest.NewRecorder()
			router.ServeHTTP(response, callbackRequest(state))
			if response.Code != http.StatusOK {
				t.Fatalf("callback status = %d, want 200: %s", response.Code, response.Body.String())
			}
			payload, errRead := os.ReadFile(filepath.Join(authDir, ".oauth-anthropic-"+state+".oauth"))
			if errRead != nil {
				t.Fatalf("read callback file: %v", errRead)
			}
			if got := ojson.GetBytesNoCopy(payload, "state").String(); got != state {
				t.Fatalf("callback file state = %q, want %q", got, state)
			}
			if got := ojson.GetBytesNoCopy(payload, "code").String(); got != "callback-code" {
				t.Fatalf("callback file code = %q, want callback-code", got)
			}
		})
	}
}

func TestStartOAuthV8ClaudeUsesNativeAuthorizationParameters(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// Fork fail-close (fix-oauth-egress-anticorr): a new claude OAuth start needs a
	// usable proxy to exchange through, so the start gate rejects a no-proxy start
	// before generating a URL. A valid (unreachable) global proxy-url lets the gate
	// pass so the real authorization URL is built; URL generation never dials, so
	// the proxy is never contacted. The authorization parameters are then read from
	// the start response body (status/url/state).
	cfg := &config.Config{AuthDir: t.TempDir()}
	cfg.SDKConfig.ProxyURL = "http://127.0.0.1:9"
	handler := NewHandlerWithoutConfigFilePath(cfg, nil)
	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", handler.StartOAuthV8)

	request := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(`{"provider":"claude"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("start status = %d, want 200: %s", response.Code, response.Body.String())
	}
	state := ojson.GetBytesNoCopy(response.Body.Bytes(), "state").String()
	authURL := ojson.GetBytesNoCopy(response.Body.Bytes(), "url").String()
	t.Cleanup(func() { CancelOAuthSession(state) })

	if len(state) != 43 {
		t.Errorf("state length = %d, want 43", len(state))
	}
	decoded, errDecode := base64.RawURLEncoding.DecodeString(state)
	if errDecode != nil || len(decoded) != 32 {
		t.Errorf("state must encode 32 random bytes as unpadded base64url: decoded length = %d, error = %v", len(decoded), errDecode)
	}
	if errValidate := ValidateOAuthState(state); errValidate != nil {
		t.Errorf("generated state cannot be used by the callback handler: %v", errValidate)
	}
	parsed, errParse := url.Parse(authURL)
	if errParse != nil {
		t.Fatalf("parse authorization URL: %v", errParse)
	}
	if got := parsed.Query().Get("state"); got != state {
		t.Error("authorization URL did not preserve the generated state")
	}
	// Production c6c3d3ab1 fixes the authorize scope to ClaudeOAuthScope with no
	// org:create_api_key by default; only an explicit OAuthIncludeCreateAPIKey=true
	// opts into the native Console scope (see TestStartOAuthV8ClaudeIncludesCreateAPIKeyScopeWhenEnabled-style config).
	wantScope := claude.ClaudeOAuthScope
	if got := parsed.Query().Get("scope"); got != wantScope {
		t.Errorf("authorization scope = %q, want %q", got, wantScope)
	}
}

func TestStartOAuthV8ClaudeOmitsCreateAPIKeyScopeWhenDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// See TestStartOAuthV8ClaudeUsesNativeAuthorizationParameters: a valid,
	// unreachable global proxy-url lets the fork fail-close start gate pass so the
	// authorization URL is generated (without dialing) and read from the response.
	cfg := &config.Config{
		AuthDir: t.TempDir(),
		Claude: config.ClaudeConfig{
			OAuthIncludeCreateAPIKey: new(false),
		},
	}
	cfg.SDKConfig.ProxyURL = "http://127.0.0.1:9"
	handler := NewHandlerWithoutConfigFilePath(cfg, nil)
	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", handler.StartOAuthV8)

	request := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(`{"provider":"claude"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("start status = %d, want 200: %s", response.Code, response.Body.String())
	}
	state := ojson.GetBytesNoCopy(response.Body.Bytes(), "state").String()
	authURL := ojson.GetBytesNoCopy(response.Body.Bytes(), "url").String()
	t.Cleanup(func() { CancelOAuthSession(state) })

	parsed, errParse := url.Parse(authURL)
	if errParse != nil {
		t.Fatalf("parse authorization URL: %v", errParse)
	}
	if got := parsed.Query().Get("scope"); got != claude.ClaudeOAuthScope {
		t.Errorf("authorization scope = %q, want %q", got, claude.ClaudeOAuthScope)
	}
}
