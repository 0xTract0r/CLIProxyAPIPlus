package api

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/convtitle"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
	"gopkg.in/yaml.v3"
)

func TestConversationTitleSettingsRoutes(t *testing.T) {
	const admin = "title-admin-local"
	const path = "/v0/management/conversation-title-settings"
	const secret = "test-account-token"
	t.Setenv("MANAGEMENT_PASSWORD", admin)
	s := newTestServer(t)
	if err := os.WriteFile(s.configFilePath, []byte("# keep me\nport: 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	svc := convtitle.Default()
	svc.ApplyConfig(s.cfg)
	t.Cleanup(func() { svc.ApplyConfig(&config.Config{}) })
	up := &titleUpstream{}
	s.handlers.AuthManager.RegisterExecutor(up)
	for _, a := range []*auth.Auth{
		{ID: "title-oauth-private", Provider: "codex", Metadata: map[string]any{"access_token": secret, "email": "a@example.invalid"}},
		{ID: "no-proxy", Provider: "codex", Metadata: map[string]any{"access_token": secret}},
		{ID: "title-static-private", Provider: "codex", Attributes: map[string]string{"api_key": secret}},
		{ID: "title-gemini-private", Provider: "gemini", Attributes: map[string]string{"api_key": secret}},
	} {
		a.Status = auth.StatusActive
		if a.ID != "no-proxy" {
			a.ProxyURL = "direct"
		}
		if _, err := s.handlers.AuthManager.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		model := convtitle.Model
		if a.Provider == "gemini" {
			model = "gemini-demo"
		} else if a.Attributes["api_key"] != "" || a.ID == "no-proxy" {
			model = "hidden-key-model"
		}
		registry.GetGlobalRegistry().RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	}
	call := func(method, suffix, body, token string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(method, path+suffix, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1901"
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, r)
		for _, private := range []string{secret, "example.invalid", "hidden-key-model", "title-oauth-private", "整理回归测试"} {
			if strings.Contains(w.Body.String(), private) {
				t.Fatal("private data in response")
			}
		}
		return w.Code, w.Body.String()
	}
	for _, op := range [][2]string{{"GET", ""}, {"PUT", ""}, {"POST", "/test"}} {
		if n, _ := call(op[0], op[1], "{}", "wrong"); n != 401 && n != 403 {
			t.Fatalf("management guard: %d", n)
		}
	}
	if n, b := call("GET", "", "", admin); n != 200 || !strings.Contains(b, "gemini-demo") || gjson.Get(b, "interval_minutes").Int() != 30 || gjson.Get(b, "enabled").Bool() {
		t.Fatalf("GET %d %s", n, b)
	}
	const target = `{"provider":"codex","model":"gpt-6-luna"}`
	if n, b := call("POST", "/test", target, admin); n != 200 || !gjson.Get(b, "ok").Bool() {
		t.Fatalf("probe %d %s", n, b)
	}
	if len(up.title) != 1 || !strings.Contains(up.title[0], "图书馆") || svc.Enabled() {
		t.Fatal("probe must use a fixed sample without enabling titles")
	}
	if n, _ := call("POST", "/test", `{"provider":"codex","model":"gpt-6-luna","excerpt":"private"}`, admin); n != 400 {
		t.Fatal("user-controlled probe")
	}
	const valid = `{"enabled":true,"primary":` + target + `,"fallback":{"provider":"gemini","model":"gemini-demo"},"fallback_enabled":true,"interval_minutes":60}`
	for _, invalid := range []string{strings.Replace(valid, "gemini-demo", "unknown", 1), strings.Replace(valid, "60", "12", 1), strings.Replace(valid, "gemini-demo", "https://bad.example", 1)} {
		if n, _ := call("PUT", "", invalid, admin); n != 400 || svc.Enabled() {
			t.Fatal("invalid policy applied")
		}
	}
	if n, b := call("PUT", "", valid, admin); n != 200 || !svc.Enabled() || gjson.Get(b, "fallback.model").String() != "gemini-demo" {
		t.Fatalf("PUT %d %s", n, b)
	}
	check := func(want bool) {
		raw, err := os.ReadFile(s.configFilePath)
		var cfg config.Config
		if err != nil || yaml.Unmarshal(raw, &cfg) != nil || !strings.Contains(string(raw), "keep me") || cfg.ConversationTitles != want || cfg.ConversationTitleRouting.FallbackEnabled != want || (cfg.ConversationTitleRouting.Fallback.Model != "") != want || cfg.ConversationTitleRouting.IntervalMinutes != 60 {
			t.Fatalf("policy mismatch: %+v", cfg.ConversationTitleRouting)
		}
	}
	check(true)
	if n, _ := call("PUT", "", `{"enabled":false,"primary":`+target+`,"fallback":null,"fallback_enabled":false,"interval_minutes":60}`, admin); n != 200 || svc.Enabled() {
		t.Fatal("unable to disable")
	}
	check(false)
}

// Exercise the production manager's credential selection, including the case
// where an expired primary is no longer present in the registry.
type titleFallbackUpstream struct {
	codexSearchCaptureExecutor
	invoked chan bool
}

func (e *titleFallbackUpstream) Identifier() string { return "gemini" }
func (e *titleFallbackUpstream) Execute(ctx context.Context, a *auth.Auth, r executor.Request, o executor.Options) (executor.Response, error) {
	e.invoked <- executor.IsPrivateTitleContext(ctx) && executor.PrivateTitleMatches(o, "gemini", "flash", a.ID) &&
		a.ID == "qa-title-flash" && r.Model == "flash" && gjson.GetBytes(r.Payload, "messages.1.content").String() == "整理阅读计划"
	return executor.Response{Payload: []byte(`{"choices":[{"message":{"role":"assistant","content":"阅读计划"},"finish_reason":"stop"}]}`)}, nil
}
func TestGatewayConversationTitlesExpiredPrimary(t *testing.T) {
	m := auth.NewManager(nil, nil, nil)
	upstream := &titleFallbackUpstream{invoked: make(chan bool, 2)}
	m.RegisterExecutor(upstream)
	a := &auth.Auth{ID: "qa-title-flash", Provider: "gemini", Attributes: map[string]string{"api_key": "fixture"}, ProxyURL: "direct", Status: auth.StatusActive}
	if _, err := m.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, "gemini", []*registry.ModelInfo{{ID: "flash"}})
	defer registry.GetGlobalRegistry().UnregisterClient(a.ID)
	s := convtitle.New(convtitle.NewGenerator(m))
	defer s.Enable(false)
	cfg := &config.Config{ConversationTitles: true, ConversationTitleRouting: config.TitleRouting{FallbackEnabled: true, Fallback: config.TitleTarget{Provider: "gemini", Model: "flash"}}}
	s.ApplyConfig(cfg)
	const id = "claude:01234567-abcd-4000-8123-111222333444"
	s.Offer(id, "整理阅读计划")
	if s.Exchange(convtitle.ExchangeRequest{Approve: []string{id}}).Accepted != 1 {
		t.Fatal("not accepted")
	}
	select {
	case ok := <-upstream.invoked:
		if !ok {
			t.Fatal("wrong model, credential or excerpt")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("failed to reach approved fallback when no primary account remained")
	}
	for i := 0; i < 200; i++ {
		if res := s.Exchange(convtitle.ExchangeRequest{}); len(res.Titles) == 1 && res.Titles[0].Title == "阅读计划" {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no title recovered")
}
