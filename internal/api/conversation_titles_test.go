package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/convtitle"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

// requestScopedFailure simulates an upstream failure that belongs to the single
// request rather than the credential. v8 intentionally cools a credential on a
// non-lifecycle 5xx / statusless upstream error (guarded by
// connection_lifecycle_cooldown_test.go and conductor_cooldown_monotonic_test.go),
// so a bare error here would mark both test codex accounts unavailable and 503 the
// later turns. A request-scoped failure keeps the "a failed call is never captured
// for a title" contract without changing credential availability (see
// executor.RequestScopedError).
type requestScopedFailure struct{}

func (requestScopedFailure) Error() string         { return "upstream failed" }
func (requestScopedFailure) IsRequestScoped() bool { return true }

// titleUpstream serves both the client's own request (any model) and the
// internal title call, recording which credential and model each used.
type titleUpstream struct {
	codexSearchCaptureExecutor
	mu     sync.Mutex
	title  []string
	client int
	fail   bool
}

func (e *titleUpstream) Execute(_ context.Context, a *auth.Auth, req executor.Request, opts executor.Options) (executor.Response, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if opts.Alt == executor.PrivateTitleAlt {
		e.title = append(e.title, a.ID+"|"+req.Model+"|"+gjson.GetBytes(req.Payload, "input.0.content.0.text").String())
		return executor.Response{Payload: []byte(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"整理回归测试"}]}]}`)}, nil
	}
	e.client++
	if e.fail {
		return executor.Response{}, requestScopedFailure{}
	}
	return executor.Response{Payload: []byte(`{"id":"resp","object":"response","status":"completed","output":[]}`)}, nil
}

func TestGatewayConversationTitles(t *testing.T) {
	const admin = "admin-fixture"
	const sid = "00000000-0000-4000-8000-0000000000AA"
	const id = "codex:00000000-0000-4000-8000-0000000000AA"
	t.Setenv("MANAGEMENT_PASSWORD", admin)
	s := newTestServer(t)
	s.cfg.APIKeys = []string{"test-key"}
	s.applyAccessConfig(nil, s.cfg)
	up := &titleUpstream{}
	s.handlers.AuthManager.RegisterExecutor(up)
	for _, a := range []*auth.Auth{
		{ID: "static-key", Provider: "codex", Status: auth.StatusActive, ProxyURL: "direct", Attributes: map[string]string{"api_key": "sk-fixture"}},
		{ID: "subscription", Provider: "codex", Status: auth.StatusActive, ProxyURL: "direct", Metadata: map[string]any{"access_token": "fixture", "email": "fixture@example.invalid"}},
	} {
		if _, err := s.handlers.AuthManager.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "gpt-6-luna"}, {ID: "gpt-6.2-sol"}})
		id := a.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	svc := convtitle.Default()
	t.Cleanup(func() { svc.Enable(false) })

	send := func(method, path, key, body string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:9527"
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, r)
		return w
	}
	exchange := func(req convtitle.ExchangeRequest) convtitle.ExchangeResponse {
		t.Helper()
		raw, _ := json.Marshal(req)
		w := send("POST", "/v0/management/conversation-titles", admin, string(raw), nil)
		if w.Code != 200 {
			t.Fatalf("exchange status %d", w.Code)
		}
		if strings.Contains(w.Body.String(), "PRIVATE") || strings.Contains(w.Body.String(), "整理测试计划") {
			t.Fatal("excerpt leaked to management")
		}
		var out convtitle.ExchangeResponse
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	body := `{"model":"gpt-6.2-sol","instructions":"PRIVATE system","input":[{"role":"user","content":"PRIVATE history"},{"role":"user","content":"整理测试计划 alice@example.org"}]}`
	session := map[string]string{"Session_id": sid}

	if w := send("GET", "/v0/management/conversation-titles", "test-key", "", nil); w.Code != 401 {
		t.Fatalf("client key reached management: %d", w.Code)
	}
	// Disabled by default: successful traffic is not retained.
	if w := send("POST", "/v1/responses", "test-key", body, session); w.Code != 200 {
		t.Fatalf("responses status %d", w.Code)
	}
	if r := exchange(convtitle.ExchangeRequest{}); r.Enabled || len(r.Candidates) != 0 {
		t.Fatal("captured while disabled")
	}
	svc.Enable(true)
	// Failed upstream calls and requests without a reliable ID never qualify.
	up.fail = true
	send("POST", "/v1/responses", "test-key", body, session)
	up.fail = false
	send("POST", "/v1/responses", "test-key", body, nil)
	send("POST", "/v1/responses", "test-key", body, map[string]string{"X-Session-ID": sid})
	if r := exchange(convtitle.ExchangeRequest{}); len(r.Candidates) != 0 {
		t.Fatalf("unexpected candidates %+v", r.Candidates)
	}
	// The title model's own traffic is never captured.
	send("POST", "/v1/responses", "test-key", strings.Replace(body, "gpt-6.2-sol", "gpt-6-luna", 1), session)
	if r := exchange(convtitle.ExchangeRequest{}); len(r.Candidates) != 0 {
		t.Fatal("captured title model traffic")
	}
	if w := send("POST", "/v1/responses", "test-key", body, session); w.Code != 200 {
		t.Fatalf("responses status %d", w.Code)
	}
	r := exchange(convtitle.ExchangeRequest{})
	if len(r.Candidates) != 1 || r.Candidates[0].SessionID != id {
		t.Fatalf("candidates %+v", r.Candidates)
	}
	if len(up.title) != 0 {
		t.Fatal("inferred before approval")
	}
	exchange(convtitle.ExchangeRequest{Approve: []string{id}})
	var titles []convtitle.Title
	for i := 0; i < 200 && len(titles) == 0; i++ {
		time.Sleep(5 * time.Millisecond)
		titles = exchange(convtitle.ExchangeRequest{}).Titles
	}
	if len(titles) != 1 || titles[0].Title != "整理回归测试" {
		t.Fatalf("titles %+v", titles)
	}
	exchange(convtitle.ExchangeRequest{Ack: []string{id}})
	// Claude Messages: only the single inbound Claude Code header qualifies,
	// and the monitor ID form (lower-cased claude:UUID) is used.
	claudeBody := `{"model":"gpt-6.2-sol","max_tokens":16,"system":"PRIVATE","messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>PRIVATE</system-reminder>"},{"type":"text","text":"修复登录页面样式"}]}]}`
	if w := send("POST", "/v1/messages", "test-key", claudeBody, map[string]string{"X-Claude-Code-Session-Id": sid}); w.Code != 200 {
		t.Fatalf("messages status %d", w.Code)
	}
	// Chat Completions with an explicit Codex session header.
	chatBody := `{"model":"gpt-6.2-sol","messages":[{"role":"system","content":"PRIVATE"},{"role":"user","content":"优化对话搜索"}]}`
	if w := send("POST", "/v1/chat/completions", "test-key", chatBody, map[string]string{"Session_id": "00000000-0000-4000-8000-0000000000bb"}); w.Code != 200 {
		t.Fatalf("chat status %d", w.Code)
	}
	got := map[string]bool{}
	for _, c := range exchange(convtitle.ExchangeRequest{}).Candidates {
		got[c.SessionID] = true
	}
	if !got["claude:00000000-0000-4000-8000-0000000000aa"] || !got["codex:00000000-0000-4000-8000-0000000000bb"] || got[id] {
		t.Fatalf("protocol candidates %v", got)
	}
	// A client cannot select the internal title channel through ?alt / ?$alt.
	for _, q := range []string{"?alt=cpa-private-title", "?$alt=cpa-private-title"} {
		send("POST", "/v1/chat/completions"+q, "test-key", strings.Replace(chatBody, "gpt-6.2-sol", "gpt-6-luna", 1), nil)
	}
	// Nil UUIDs never qualify.
	send("POST", "/v1/messages", "test-key", claudeBody, map[string]string{"X-Claude-Code-Session-Id": "00000000-0000-0000-0000-000000000000"})
	for _, c := range exchange(convtitle.ExchangeRequest{}).Candidates {
		if strings.Contains(c.SessionID, "00000000-0000-0000-0000-000000000000") {
			t.Fatal("nil UUID captured")
		}
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	if len(up.title) != 1 || up.title[0] != "subscription|gpt-6-luna|整理测试计划" {
		t.Fatalf("title call %v", up.title)
	}
	if bytes.Contains([]byte(up.title[0]), []byte("PRIVATE")) {
		t.Fatal("system or history reached the title model")
	}
}

// Free OAuth accounts are excluded by default and admitted only after the
// explicit conversation-titles-allow-free switch, through the real server,
// auth manager selection and config reload path.
func TestGatewayConversationTitlesFreeOptIn(t *testing.T) {
	const admin = "admin-fixture"
	const sid = "00000000-0000-4000-8000-0000000000DD"
	const id = "codex:" + sid
	t.Setenv("MANAGEMENT_PASSWORD", admin)
	s := newTestServer(t)
	s.cfg.APIKeys = []string{"test-key"}
	s.applyAccessConfig(nil, s.cfg)
	up := &titleUpstream{}
	s.handlers.AuthManager.RegisterExecutor(up)
	for _, a := range []*auth.Auth{
		{ID: "static-key", Provider: "codex", Status: auth.StatusActive, ProxyURL: "direct", Attributes: map[string]string{"api_key": "sk-fixture"}},
		{ID: "free-oauth", Provider: "codex", Status: auth.StatusActive, ProxyURL: "direct", Attributes: map[string]string{"plan_type": "free"}, Metadata: map[string]any{"access_token": "fixture", "email": "free@example.invalid"}},
	} {
		if _, err := s.handlers.AuthManager.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "gpt-6-luna"}, {ID: "gpt-6.2-sol"}})
		authID := a.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	}
	svc := convtitle.Default()
	t.Cleanup(func() { svc.Configure(false, false) })
	send := func(method, path, key, body string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:9527"
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, r)
		return w
	}
	exchange := func(req convtitle.ExchangeRequest) convtitle.ExchangeResponse {
		t.Helper()
		raw, _ := json.Marshal(req)
		w := send("POST", "/v0/management/conversation-titles", admin, string(raw), nil)
		var out convtitle.ExchangeResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("exchange status %d", w.Code)
		}
		return out
	}
	turn := func() {
		t.Helper()
		body := `{"model":"gpt-6.2-sol","input":"整理免费账号命名"}`
		if w := send("POST", "/v1/responses", "test-key", body, map[string]string{"Session_id": sid}); w.Code != 200 {
			t.Fatalf("responses status %d", w.Code)
		}
	}
	waitTitle := func() []convtitle.Title {
		t.Helper()
		var titles []convtitle.Title
		for i := 0; i < 100 && len(titles) == 0; i++ {
			time.Sleep(5 * time.Millisecond)
			titles = exchange(convtitle.ExchangeRequest{}).Titles
		}
		return titles
	}
	reload := func(on, allowFree bool) {
		t.Helper()
		next := *s.cfg
		next.ConversationTitles, next.ConversationTitlesAllowFree = on, allowFree
		s.UpdateClients(&next)
	}

	// Defaults: both switches off in config, and allow-free alone never enables naming.
	if s.cfg.ConversationTitles || s.cfg.ConversationTitlesAllowFree {
		t.Fatal("conversation title switches must default to false")
	}
	reload(false, true)
	if svc.Enabled() {
		t.Fatal("allow-free enabled naming without the main switch")
	}

	// Main switch only: the Free OAuth account is skipped and the static key is never used.
	reload(true, false)
	turn()
	if r := exchange(convtitle.ExchangeRequest{Approve: []string{id}}); r.Accepted != 1 {
		t.Fatalf("approval not accepted: %+v", r)
	}
	if titles := waitTitle(); len(titles) != 0 {
		t.Fatalf("free account used by default: %+v", titles)
	}
	up.mu.Lock()
	if len(up.title) != 0 {
		t.Fatalf("title call reached upstream by default: %v", up.title)
	}
	up.mu.Unlock()

	// Explicit opt-in through config reload: the entitled Free OAuth account is used.
	reload(true, true)
	if !svc.AllowFree() {
		t.Fatal("reload did not apply allow-free")
	}
	// A new 30-minute cooldown protects the previous attempt; use a fresh conversation.
	const fresh = "00000000-0000-4000-8000-0000000000DE"
	body := `{"model":"gpt-6.2-sol","input":"整理免费账号命名"}`
	if w := send("POST", "/v1/responses", "test-key", body, map[string]string{"Session_id": fresh}); w.Code != 200 {
		t.Fatalf("responses status %d", w.Code)
	}
	if r := exchange(convtitle.ExchangeRequest{Approve: []string{"codex:" + fresh}}); r.Accepted != 1 {
		t.Fatalf("opt-in approval not accepted: %+v", r)
	}
	titles := waitTitle()
	if len(titles) != 1 || titles[0].SessionID != "codex:"+fresh || titles[0].Title != "整理回归测试" {
		t.Fatalf("opt-in titles %+v", titles)
	}
	up.mu.Lock()
	if len(up.title) != 1 || up.title[0] != "free-oauth|gpt-6-luna|整理免费账号命名" {
		t.Fatalf("title call %v", up.title)
	}
	up.mu.Unlock()

	// Tightening the policy drops unacknowledged results of the looser period.
	reload(true, false)
	if r := exchange(convtitle.ExchangeRequest{}); len(r.Titles) != 0 {
		t.Fatalf("results survived policy tightening: %+v", r.Titles)
	}
}
