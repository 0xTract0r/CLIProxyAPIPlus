package executor

// 真实 claude-cli 2.1.2xx 客户端出站与生产 c6c3d3ab1 的逐字节对拍(item 1)。
//
// 生产配置:claude-header-defaults {replay-wire-header-order: true,
// stabilize-device-profile: true},cloak-mode 未设置(auto)。生产
// helps.ShouldCloak("auto", ua) 只看 UA 前缀 claude-cli,真实 CLI 一律走原样透传路径;
// v8 的 DetectClaudeCodeRequest 曾把 2.1.321 以下的真实 CLI 判成未确认,改走 CLI 基线
// 重建(请求头 X-Stainless-*/Anthropic-Beta 等被替换),与生产出站不一致。
//
// golden 来源:在 tmp/prod-src(`git archive c6c3d3ab1`)里放入本文件(sed 把
// CLIProxyAPI/v8 换成 /v7),并把 v8 的 serving 测试 seam(helps/serving_transport_test_seam.go
// + newProxyAwareHTTPClient 开头的 override 分支)原样加到该临时副本,两边都走真实
// https://api.anthropic.com URL 与相同夹具;以 RCLI_PARITY_WRITE=<golden 路径> 运行
// TestClaudeRealCLIOutboundParityWithProductionC6C3D3AB1 生成,逐字未改。
//
// 比较范围:出站请求头全部名字与值(名字按小写比较;线上顺序/大小写由两边逐字相同的
// claudeHeaderWireOrder 重排表决定,见 helps/utlsclient/claude_header_order.go 与生产
// helps/claude_header_order.go)、Anthropic-Beta 逐项与顺序、body 的 system 块(含 billing
// header 全文,cc_version/cc_entrypoint/cch)、metadata.user_id、cc_version、完整出站 body。
// 生产本身随机的值(x-client-request-id)只比格式。

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	fileauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	rcliSaltHex      = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	rcliFarmDeviceID = "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee02"
	rcliClientDevice = "c11e47000000000000000000000000000000000000000000000000000000beef"
	rcliSessionID    = "5e55105e-0000-4000-8000-000000000252"
	rcliAccountUUID  = "acc00000-0000-4000-8000-000000000252"
	rcliModel        = "claude-sonnet-4-5-20250929"
	rcliGoldenFile   = "claude_real_cli_outbound_parity_c6c3d3ab1.golden"
	// rcliGoldenSHA256 锁定生产 c6c3d3ab1 真实 CLI 出站 golden 的内容哈希。golden 只能从
	// 生产源码树重建(见文件顶部"golden 来源"注释),任何改动都必须在同一提交里显式更新
	// 这个常量——把"改 golden"变成可审计动作,防止上游同步静默重写 golden 放过回归。
	rcliGoldenSHA256 = "78fe34f4ad9921315ba72bb1048b4427bc98a2aa6469392833d75195d186d752"
	// 真实 claude-cli 经 ANTHROPIC_BASE_URL 指向 CPA 时的 Anthropic-Beta(非第一方 base URL
	// 不带 prompt-caching-scope;API-key 方式登录 CPA,不带 oauth beta)。
	rcliInboundBetas = "claude-code-20250219,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,thinking-token-count-2026-05-13,context-management-2025-06-27,mid-conversation-system-2026-04-07,effort-2025-11-24"
)

// Haiku helper(配额探针 / 会话标题)入站:按 helps/claude_client_detection.go
// measuredClaudeCodeHelperHeadersMatch 注释记录的 Claude Code 2.1.258
// (@anthropic-ai/sdk 0.112.1)实测形状——无 X-Stainless-Async、Accept-Encoding 全集、
// 经 ANTHROPIC_BASE_URL 指向 CPA 时不带 x-client-request-id;beta 为
// measuredClaudeCodeHelperBetaProfiles 的实测序列(不含 claude-code-20250219)。
const (
	rcliHelperModel           = "claude-haiku-4-5-20251001"
	rcliHelperBetas           = "oauth-2025-04-20,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05"
	rcliHelperStructuredBetas = rcliHelperBetas + ",structured-outputs-2025-12-15"
)

var rcliUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type rcliCapture struct {
	Host   string
	Path   string
	Query  string
	Body   []byte
	Header http.Header
}

type rcliUpstream struct {
	mu   sync.Mutex
	caps []rcliCapture
}

func (u *rcliUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	u.mu.Lock()
	u.caps = append(u.caps, rcliCapture{Host: r.URL.Host, Path: r.URL.Path, Query: r.URL.RawQuery, Body: body, Header: r.Header.Clone()})
	u.mu.Unlock()
	rec := httptest.NewRecorder()
	switch {
	case strings.HasSuffix(r.URL.Path, "/count_tokens"):
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{"input_tokens":3}`)
	case gjson.GetBytes(body, "stream").Bool():
		rec.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(rec, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_r\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\""+rcliModel+"\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n"+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	default:
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{"id":"msg_r","type":"message","model":"` + rcliModel + `","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

func (u *rcliUpstream) captures() []rcliCapture {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]rcliCapture(nil), u.caps...)
}

type rcliFixture struct {
	manager  *cliproxyauth.Manager
	upstream *rcliUpstream
	authID   string
}

// newRCLIFixture 按生产配置注册单个 OAuth 账号(farm=true 时为农场纳管号)。
func newRCLIFixture(t *testing.T, farm bool) *rcliFixture {
	t.Helper()
	resetClaudeDeviceProfileCache()
	t.Cleanup(resetClaudeDeviceProfileCache)
	t.Setenv(cliproxyauth.FarmRequireContainerAliveEnvVar, "0")
	authDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(authDir, ".synthetic-device-salt"), []byte(rcliSaltHex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fileName := "claude-rcli-nonfarm.json"
	file := map[string]any{
		"type":          "claude",
		"email":         "rcli@example.invalid",
		"access_token":  "sk-ant-oat01-rcli-not-real",
		"refresh_token": "sk-ant-ort01-rcli-refresh-not-real",
		"last_refresh":  time.Now().UTC().Format(time.RFC3339),
		"expired":       time.Now().Add(6 * time.Hour).UTC().Format(time.RFC3339),
		"proxy_url":     "direct",
	}
	if farm {
		fileName = "claude-rcli-farm.json"
		file["claude_device_id"] = rcliFarmDeviceID
		file["farm_enrolled"] = true
	}
	raw, _ := json.MarshalIndent(file, "", "  ")
	if err := os.WriteFile(filepath.Join(authDir, fileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store := fileauth.NewFileTokenStore()
	store.SetBaseDir(authDir)
	on := true
	cfg := &config.Config{AuthDir: authDir}
	cfg.ClaudeHeaderDefaults.StabilizeDeviceProfile = &on
	cfg.ClaudeHeaderDefaults.ReplayWireHeaderOrder = &on
	manager := cliproxyauth.NewManager(store, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(NewClaudeExecutorWithManager(cfg, manager))
	listed, err := store.List(context.Background())
	if err != nil || len(listed) != 1 {
		t.Fatalf("List n=%d err=%v", len(listed), err)
	}
	auth := listed[0]
	if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
		t.Fatal(errReg)
	}
	// 与真实部署一致:注册静态目录里的模型定义(含 thinking 能力),否则 ApplyThinking
	// 会按"不支持 thinking"剥掉真实 CLI 的 thinking 字段,掩盖两边的真实差异。
	modelInfo := registry.LookupStaticModelInfo(rcliModel)
	if modelInfo == nil || modelInfo.Thinking == nil {
		t.Fatalf("static model info for %s missing thinking support", rcliModel)
	}
	helperInfo := registry.LookupStaticModelInfo(rcliHelperModel)
	if helperInfo == nil {
		t.Fatalf("static model info for %s missing", rcliHelperModel)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{modelInfo, helperInfo})
	id := auth.ID
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	helps.SeedClaudeObservedHighWaterFromAuth(auth)
	return &rcliFixture{manager: manager, upstream: &rcliUpstream{}, authID: auth.ID}
}

// rcliInboundHeaders 是真实 claude-cli(2.1.2xx,ANTHROPIC_BASE_URL 指向 CPA)的入站头。
// countTokens=true 时按上游 a2933c773 记录的真实 Claude Code count_tokens 抓包形状:4 项
// beta(含 token-counting)、无 X-Stainless-Timeout(21 个头而非 22 个)。
func rcliInboundHeaders(version, osName string, countTokens bool) http.Header {
	h := http.Header{}
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", "claude-cli/"+version+" (external, cli)")
	h.Set("X-Claude-Code-Session-Id", rcliSessionID)
	h.Set("X-Stainless-Arch", "x64")
	h.Set("X-Stainless-Lang", "js")
	h.Set("X-Stainless-Os", osName)
	h.Set("X-Stainless-Package-Version", "0.112.1")
	h.Set("X-Stainless-Retry-Count", "0")
	h.Set("X-Stainless-Runtime", "node")
	h.Set("X-Stainless-Runtime-Version", "v24.3.0")
	h.Set("X-Stainless-Timeout", "600")
	h.Set("Anthropic-Beta", rcliInboundBetas)
	h.Set("Anthropic-Dangerous-Direct-Browser-Access", "true")
	h.Set("Anthropic-Version", "2023-06-01")
	h.Set("X-App", "cli")
	h.Set("X-Api-Key", "sk-cpa-client-key-not-real")
	h.Set("Connection", "keep-alive")
	h.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	if countTokens {
		h.Set("Anthropic-Beta", "claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,token-counting-2024-11-01")
		h.Del("X-Stainless-Timeout")
	}
	return h
}

// rcliNoUAHeaders 是无 UA 的 API 客户端(SDK/curl 去掉 UA)入站头。
func rcliNoUAHeaders() http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("Anthropic-Version", "2023-06-01")
	h.Set("X-Api-Key", "sk-cpa-client-key-not-real")
	return h
}

// rcliPayload 按真实 CLI 形状构造:system[0] 自带 billing header,system[1] 身份块,
// metadata.user_id 为 JSON 字符串,thinking/context_management/tools 与真实 CLI 一致。
// count_tokens 按 a2933c773 抓包只带 model/messages/tools。
func rcliPayload(version string, stream, countTokens bool) []byte {
	userID, _ := json.Marshal(`{"device_id":"` + rcliClientDevice + `","account_uuid":"` + rcliAccountUUID + `","session_id":"` + rcliSessionID + `"}`)
	parts := []string{`"model":"` + rcliModel + `"`}
	parts = append(parts, `"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>\nAs you answer the user's questions, you can use the following context.\n</system-reminder>"},{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]`)
	if version != "" && !countTokens {
		parts = append(parts, `"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=`+version+`.e3b; cc_entrypoint=cli; cch=00000;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude.","cache_control":{"type":"ephemeral"}},{"type":"text","text":"You are an interactive agent that helps users with software engineering tasks.","cache_control":{"type":"ephemeral"}}]`)
	}
	parts = append(parts, `"tools":[{"name":"Bash","description":"Run a shell command","input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}]`)
	if !countTokens {
		parts = append(parts, `"metadata":{"user_id":`+string(userID)+`}`)
		parts = append(parts, `"max_tokens":32000`)
	}
	if !countTokens {
		parts = append(parts, `"thinking":{"type":"enabled","budget_tokens":31999}`)
		parts = append(parts, `"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}`)
	}
	if stream {
		parts = append(parts, `"stream":true`)
	}
	return []byte("{" + strings.Join(parts, ",") + "}")
}

// rcliHelperHeaders 是真实 claude-cli Haiku helper 的入站头(见 rcliHelperBetas 注释)。
func rcliHelperHeaders(version, osName, helper string) http.Header {
	h := rcliInboundHeaders(version, osName, false)
	if helper == "helper-title" {
		h.Set("Anthropic-Beta", rcliHelperStructuredBetas)
	} else {
		h.Set("Anthropic-Beta", rcliHelperBetas)
	}
	h.Del("X-Stainless-Async")
	h.Del("X-Client-Request-Id")
	return h
}

// rcliHelperPayload:helper-minimal 为配额探针(max_tokens=1、字符串 content、无 system);
// helper-title 为 2.1.258 会话标题 helper(三块 system、json_schema 输出、stream=true)。
func rcliHelperPayload(version, helper string) []byte {
	userID, _ := json.Marshal(`{"device_id":"` + rcliClientDevice + `","account_uuid":"` + rcliAccountUUID + `","session_id":"` + rcliSessionID + `"}`)
	if helper == "helper-title" {
		return []byte(`{"model":"` + rcliHelperModel + `","messages":[{"role":"user","content":[{"type":"text","text":"Fix the login redirect bug"}]}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=` + version + `.e3b; cc_entrypoint=cli; cch=00000;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"Return a short title."}],"tools":[],"metadata":{"user_id":` + string(userID) + `},"max_tokens":32000,"thinking":{"type":"disabled"},"temperature":1,"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"],"additionalProperties":false}}},"stream":true}`)
	}
	return []byte(`{"model":"` + rcliHelperModel + `","max_tokens":1,"messages":[{"role":"user","content":"quota"}],"metadata":{"user_id":` + string(userID) + `}}`)
}

func rcliGinContext(ctx context.Context, headers http.Header, path string) context.Context {
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginReq := httptest.NewRequest(http.MethodPost, "http://localhost"+path, nil)
	ginReq.Header = headers.Clone()
	ginCtx.Request = ginReq
	return context.WithValue(ctx, "gin", ginCtx)
}

func (f *rcliFixture) run(t *testing.T, endpoint string, headers http.Header, payload []byte) rcliCapture {
	t.Helper()
	before := len(f.upstream.captures())
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         headers,
		Metadata:        map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: f.authID},
	}
	model := gjson.GetBytes(payload, "model").String()
	if model == "" {
		model = rcliModel
	}
	req := cliproxyexecutor.Request{Model: model, Payload: payload}
	path := "/v1/messages"
	if endpoint == "count" {
		path = "/v1/messages/count_tokens"
	}
	ctx := helps.WithServingTransportOverrideForTest(rcliGinContext(context.Background(), headers, path), f.upstream)
	switch endpoint {
	case "execute":
		if _, err := f.manager.Execute(ctx, []string{"claude"}, req, opts); err != nil {
			t.Fatalf("Execute: %v", err)
		}
	case "stream":
		res, err := f.manager.ExecuteStream(ctx, []string{"claude"}, req, opts)
		if err != nil {
			t.Fatalf("ExecuteStream: %v", err)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk: %v", chunk.Err)
			}
		}
	case "count":
		if _, err := f.manager.ExecuteCount(ctx, []string{"claude"}, req, opts); err != nil {
			t.Fatalf("ExecuteCount: %v", err)
		}
	}
	caps := f.upstream.captures()
	if len(caps) != before+1 {
		t.Fatalf("captures %d -> %d, want +1", before, len(caps))
	}
	last := caps[len(caps)-1]
	if last.Host != "api.anthropic.com" {
		t.Fatalf("upstream host = %q, want api.anthropic.com", last.Host)
	}
	return last
}

// rcliSummarize 输出确定性的逐字段行;随机值只出格式类别。两棵树上逐字相同。
func rcliSummarize(name string, c rcliCapture) []string {
	var out []string
	emit := func(field, value string) { out = append(out, "RCLI|"+name+"|"+field+" "+value) }
	emit("url", c.Path+"?"+c.Query)
	names := make([]string, 0, len(c.Header))
	byLower := map[string][]string{}
	for k, vs := range c.Header {
		lower := strings.ToLower(k)
		if _, ok := byLower[lower]; !ok {
			names = append(names, lower)
		}
		byLower[lower] = append(byLower[lower], vs...)
	}
	sort.Strings(names)
	emit("header-names", strings.Join(names, ","))
	for _, n := range names {
		vals := byLower[n]
		v := strings.Join(vals, "\x1f")
		// 生产随机值只比格式:每请求 x-client-request-id,以及无客户端会话时进程级缓存的
		// X-Claude-Code-Session-Id(生产 helps.CachedSessionID 为 uuid.New())。
		if n == "x-client-request-id" && rcliUUIDPattern.MatchString(v) {
			v = "<uuid>"
		}
		if n == "x-claude-code-session-id" && v != rcliSessionID && rcliUUIDPattern.MatchString(v) {
			v = "<uuid>"
		}
		emit("h:"+n, v)
	}
	betas := strings.Split(strings.Join(byLower["anthropic-beta"], ","), ",")
	for i, b := range betas {
		emit(fmt.Sprintf("beta[%02d]", i), strings.TrimSpace(b))
	}
	emit("system", gjson.GetBytes(c.Body, "system").Raw)
	userID := gjson.GetBytes(c.Body, "metadata.user_id")
	if userID.Exists() {
		emit("metadata.user_id", userID.String())
	} else {
		emit("metadata.user_id", "ABSENT")
	}
	ccVersion := ""
	gjson.GetBytes(c.Body, "system").ForEach(func(_, v gjson.Result) bool {
		text := v.Get("text").String()
		if i := strings.Index(text, "cc_version="); strings.HasPrefix(text, "x-anthropic-billing-header:") && i >= 0 {
			rest := text[i+len("cc_version="):]
			if j := strings.Index(rest, ";"); j >= 0 {
				rest = rest[:j]
			}
			ccVersion = rest
			return false
		}
		return true
	})
	emit("cc_version", ccVersion)
	emit("body", string(c.Body))
	return out
}

type rcliCase struct {
	name     string
	farm     bool
	endpoint string
	version  string // 空 = 无 UA 的 API 客户端
	osName   string
	helper   string // 空 = 主线程请求;helper-minimal / helper-title = Haiku helper
}

func rcliCases(endpoints []string, versions []string) []rcliCase {
	var cases []rcliCase
	for _, version := range versions {
		for _, farm := range []bool{true, false} {
			for _, endpoint := range endpoints {
				kind, osName := "nonfarm", "MacOS"
				if farm {
					kind, osName = "farm", "Linux"
				}
				client := "client=" + version
				if version == "" {
					client = "client=no-ua"
				}
				cases = append(cases, rcliCase{name: client + "/" + kind + "/" + endpoint, farm: farm, endpoint: endpoint, version: version, osName: osName})
			}
		}
	}
	return cases
}

// rcliHelperCases:真实 claude-cli 2.1.252 / 2.1.319 的 Haiku helper(配额探针经 Execute,
// 会话标题经 ExecuteStream),农场号与非农场号各一份。
func rcliHelperCases() []rcliCase {
	var cases []rcliCase
	for _, version := range []string{"2.1.252", "2.1.319"} {
		for _, farm := range []bool{true, false} {
			kind, osName := "nonfarm", "MacOS"
			if farm {
				kind, osName = "farm", "Linux"
			}
			for _, h := range []struct{ helper, endpoint string }{{"helper-minimal", "execute"}, {"helper-title", "stream"}} {
				cases = append(cases, rcliCase{
					name:     "client=" + version + "/" + kind + "/" + h.helper + "/" + h.endpoint,
					farm:     farm,
					endpoint: h.endpoint,
					version:  version,
					osName:   osName,
					helper:   h.helper,
				})
			}
		}
	}
	return cases
}

func collectRCLIParityLines(t *testing.T, cases []rcliCase) []string {
	t.Helper()
	var lines []string
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			f := newRCLIFixture(t, tc.farm)
			headers := rcliNoUAHeaders()
			if tc.version != "" {
				headers = rcliInboundHeaders(tc.version, tc.osName, tc.endpoint == "count")
			}
			payload := rcliPayload(tc.version, tc.endpoint == "stream", tc.endpoint == "count")
			if tc.helper != "" {
				headers = rcliHelperHeaders(tc.version, tc.osName, tc.helper)
				payload = rcliHelperPayload(tc.version, tc.helper)
			}
			c := f.run(t, tc.endpoint, headers, payload)
			rcliAssertSessionHeaderMatchesBody(t, tc.name, c)
			lines = append(lines, rcliSummarize(tc.name, c)...)
		})
	}
	sort.Strings(lines)
	return lines
}

// rcliAssertSessionHeaderMatchesBody 是会话一致性不变量:只要出站 body 带
// metadata.user_id(JSON 形式)且其中有 session_id,出站 X-Claude-Code-Session-Id 就必须
// 等于它——无论该路径保留客户端会话还是改写成派生会话。两者不一致是真实 claude-cli
// 不会发出的形状(同一请求两个会话)。
func rcliAssertSessionHeaderMatchesBody(t *testing.T, name string, c rcliCapture) {
	t.Helper()
	raw := gjson.GetBytes(c.Body, "metadata.user_id").String()
	if raw == "" || !gjson.Valid(raw) {
		return
	}
	bodySession := gjson.Get(raw, "session_id").String()
	if bodySession == "" {
		return
	}
	headerSession := ""
	for k, vs := range c.Header {
		if strings.EqualFold(k, "X-Claude-Code-Session-Id") && len(vs) > 0 {
			headerSession = vs[0]
		}
	}
	if headerSession != bodySession {
		t.Errorf("%s: outbound X-Claude-Code-Session-Id = %q, body metadata.user_id session_id = %q (must be equal)", name, headerSession, bodySession)
	}
}

func rcliItem1Cases() []rcliCase {
	return rcliCases([]string{"execute", "stream"}, []string{"2.1.252", "2.1.260", "2.1.319", "2.1.321"})
}

func rcliHeaderSession(c rcliCapture) string {
	for k, vs := range c.Header {
		if strings.EqualFold(k, "X-Claude-Code-Session-Id") && len(vs) > 0 {
			return vs[0]
		}
	}
	return ""
}

func rcliBodySession(c rcliCapture) string {
	raw := gjson.GetBytes(c.Body, "metadata.user_id").String()
	if raw == "" || !gjson.Valid(raw) {
		return ""
	}
	return gjson.Get(raw, "session_id").String()
}

// TestClaudeRealCLICountTokensSessionMatchesMessages:同一账号、同一会话(同一入站会话头、
// 同一首轮对话)下,count_tokens 的出站 X-Claude-Code-Session-Id 必须与 Execute/ExecuteStream
// 相同——真机 2.1.319 第一方抓包 28 条 count_tokens 与 7 条 /v1/messages 用同一个会话头
// (umbrella .ai/private/realcli-capture/captures/A/sink/events.jsonl)。原生客户端的会话头还
// 必须等于 Messages body 中 metadata.user_id 解析出的 session_id(即客户端自己的会话)。
func TestClaudeRealCLICountTokensSessionMatchesMessages(t *testing.T) {
	for _, version := range []string{"", "2.1.319"} {
		for _, farm := range []bool{true, false} {
			name := fmt.Sprintf("client=%s/farm=%v", version, farm)
			if version == "" {
				name = fmt.Sprintf("client=no-ua/farm=%v", farm)
			}
			t.Run(name, func(t *testing.T) {
				f := newRCLIFixture(t, farm)
				osName := "MacOS"
				if farm {
					osName = "Linux"
				}
				headersFor := func(count bool) http.Header {
					if version == "" {
						return rcliNoUAHeaders()
					}
					return rcliInboundHeaders(version, osName, count)
				}
				exec := f.run(t, "execute", headersFor(false), rcliPayload(version, false, false))
				stream := f.run(t, "stream", headersFor(false), rcliPayload(version, true, false))
				count := f.run(t, "count", headersFor(true), rcliPayload(version, false, true))
				execSession := rcliHeaderSession(exec)
				if !rcliUUIDPattern.MatchString(execSession) {
					t.Fatalf("execute session header = %q, want a UUID", execSession)
				}
				if got := rcliHeaderSession(stream); got != execSession {
					t.Errorf("stream session header = %q, execute = %q (must be equal)", got, execSession)
				}
				if got := rcliHeaderSession(count); got != execSession {
					t.Errorf("count_tokens session header = %q, execute = %q (must be equal)", got, execSession)
				}
				if version != "" {
					if execSession != rcliSessionID {
						t.Errorf("native session header = %q, want the client's own session %q", execSession, rcliSessionID)
					}
					if body := rcliBodySession(exec); body != execSession {
						t.Errorf("native execute body session_id = %q, header = %q (must be equal)", body, execSession)
					}
					if body := rcliBodySession(stream); body != execSession {
						t.Errorf("native stream body session_id = %q, header = %q (must be equal)", body, execSession)
					}
				}
				t.Logf("session header=%s execute-body-session=%s stream-body-session=%s", execSession, rcliBodySession(exec), rcliBodySession(stream))
			})
		}
	}
}

func rcliItem2Cases() []rcliCase {
	return rcliCases([]string{"count"}, []string{"2.1.252", ""})
}

// 已登记、与客户端版本无关的 v8 差异(2.1.321 在 v8 修复前就已是"确认客户端",同样命中)。
// 每类逐字段约束、行数精确锁定;不在任何一类的差异一律失败。这些是 v8 对"确认的原生
// 客户端"的既有上游设计选择,不属于本次版本识别修复的范围,保持可见以便单独决策。
const (
	// 生产 applyClaudeHeaders 用 7 项固定 floor 与客户端 beta 做并集(floor 在前);v8 对确认
	// 原生客户端原样透传其 beta,仅插入 oauth-2025-04-20、追加 extended-cache-ttl-2025-04-11
	// (withClaudeOAuthCredentialBetas),并在 context-management-2025-06-27 之后插入
	// prompt-caching-scope-2026-01-05(withClaudePromptCachingScopeBeta;真机 2.1.319 第一方
	// 位置,见 umbrella .ai/private/realcli-capture/comparison.md §2)。期望见
	// rcliV8NativeOAuthMessagesBetas。
	rcliDivergenceNativeBetaPassthrough = "confirmed-native-beta-passthrough"
	// 生产对 stream=true 发 Accept: text/event-stream + Accept-Encoding: identity;v8 在
	// api.anthropic.com 上按真实客户端协商(application/json + gzip, deflate, br, zstd)。
	rcliDivergenceStreamTransport = "stream-transport-negotiation"
	// cch 摘要不同:生产 xxHash64 种子 0x6E52736AC806831E、对整个 body(cch 置零)求值;v8
	// 种子 0x4D659218E32A3268、按 Claude Code 2.1.220 规范化输入(剔除 model 值/max_tokens/
	// fallbacks 等)。system 行除 cch 外逐字相同,且 v8 的 cch 必须与 v8 自身签名器一致。
	rcliDivergenceCCHAlgorithm = "cch-digest-algorithm"
	// body 行:生产 ensureClaudeThinkingDisplay 给 thinking 补 "display":"summarized",v8 对确认
	// 原生客户端不补;非流式 Execute 另有 v8 显式 "stream":false(生产不写)。去掉这两处与
	// cch 后逐字相同。
	rcliDivergenceNativeBodyShape = "confirmed-native-body-thinking-display"
	// count_tokens 采用真机形状(用户定:谁更像真机用谁)。生产 c6c3d3ab1 的 OAuth count_tokens
	// 带 billing+身份+静态 system 三块(含 cch)、X-Stainless-Timeout: 600、7 项 floor 并集 beta;
	// 真实 Claude Code 2.1.319 第一方 count_tokens(28/28 条)body 只有 {model,messages,tools}、
	// 无 system、无 X-Stainless-Timeout,beta 为 rcliRealCLICountTokensBetas 的 5 项,会话头与
	// 同会话 /v1/messages 相同。证据:umbrella
	// .ai/private/realcli-capture/captures/A/sink/(events.jsonl + bodies/,全部假内容),
	// 报告 .ai/private/realcli-capture/comparison.md §2「count_tokens 请求头」、§3、§11。
	// 放行条件逐项见 rcliCountTokensRealCLIShapeCase;无 UA 客户端的 body 另允许 v8 既有的
	// 默认 MCP 工具别名(prepareClaudeOAuthToolNamesForUpstream 生成 mcp__<server>__<tool>,
	// 生产只做 bash->Bash 等固定改名;与 v8 Messages 路径一致),且必须恰好一处。
	rcliDivergenceCountTokensRealCLIShape = "count-tokens-real-cli-shape"
	// 真实 Claude Code 2.1.319 第一方 count_tokens 的 Anthropic-Beta(抓包 28/28 条逐字相同)。
	rcliRealCLICountTokensBetas = "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14,context-management-2025-06-27,token-counting-2024-11-01"
	// rcliInboundHeaders(countTokens=true) 的客户端入站 count_tokens beta。
	rcliInboundCountTokensBetas = "claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,token-counting-2024-11-01"

	// Haiku helper 的 beta:v8 对确认的原生 helper 逐字透传其 beta(实测 helper 序列,不含
	// claude-code-20250219);生产把 7 项固定 floor 前置后与客户端 beta 做并集。
	rcliDivergenceHelperBetaPassthrough = "helper-beta-passthrough"
	// 会话标题 helper:生产给最后一个 system 块补 cache_control {ephemeral},v8 原样透传
	// (真机 2.1.319 标题请求该块无 cache_control,见 umbrella
	// .ai/private/realcli-capture/comparison.md §8)。system 行另含 cch 算法差异。
	rcliDivergenceHelperTitleCacheControl = "helper-title-system-cache-control"

	rcliProdFloorUnionBetas = "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,mid-conversation-system-2026-04-07,redact-thinking-2026-02-12,effort-2025-11-24"
)

var rcliCCHDigits = regexp.MustCompile(`cch=[0-9a-f]{5};`)

// rcliV8NativeOAuthMessagesBetas 是 v8 对确认原生客户端 OAuth /v1/messages 的期望 beta:
// 客户端 beta 加 oauth(及 extended-cache-ttl),再在 context-management-2025-06-27 之后插入
// prompt-caching-scope-2026-01-05。用字符串独立拼出,不复用被测的插入函数。
func rcliV8NativeOAuthMessagesBetas() string {
	const cm = "context-management-2025-06-27"
	withOAuth := withClaudeOAuthCredentialBetas(rcliInboundBetas, true)
	if strings.Count(withOAuth, cm+",") != 1 || strings.Contains(withOAuth, "prompt-caching-scope-2026-01-05") {
		panic("rcliInboundBetas fixture changed: " + withOAuth)
	}
	return strings.Replace(withOAuth, cm+",", cm+",prompt-caching-scope-2026-01-05,", 1)
}

func rcliLineMap(lines []string) map[string]string {
	out := make(map[string]string, len(lines))
	for _, line := range lines {
		key, value, _ := strings.Cut(line, " ")
		out[key] = value
	}
	return out
}

// classifyRCLIDivergence 只放行上面四类,且逐字段约束;身份字段(UA、X-Stainless-*、
// session、metadata.user_id、cc_version、header 名集合)不在任何一类里,必须逐字相等。
// rcliProdFloorUnion 复刻生产 applyClaudeHeaders 的 beta 并集:7 项固定 floor 在前,
// 再按客户端顺序追加 floor 之外的项。
func rcliProdFloorUnion(inbound string) string {
	const floor = "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,mid-conversation-system-2026-04-07"
	out := strings.Split(floor, ",")
	seen := map[string]bool{}
	for _, b := range out {
		seen[b] = true
	}
	for _, b := range strings.Split(inbound, ",") {
		if b = strings.TrimSpace(b); b != "" && !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	return strings.Join(out, ",")
}

// classifyRCLIHelperDivergence 只放行 helper 的三类差异:beta 透传、流式传输协商、
// 标题 system[2] cache_control(含 cch);会话、UA、X-Stainless-*、metadata、cc_version
// 不在任何一类里,必须逐字相等。
func classifyRCLIHelperDivergence(caseKey, field, endpoint, prod, v8 string, prodLines, v8Lines map[string]string) (string, string) {
	inbound := rcliHelperBetas
	if strings.Contains(caseKey, "/helper-title/") {
		inbound = rcliHelperStructuredBetas
	}
	switch {
	case field == "h:anthropic-beta" || strings.HasPrefix(field, "beta["):
		if prodLines[caseKey+"|h:anthropic-beta"] != rcliProdFloorUnion(inbound) {
			return "", "production helper beta is not the floor union of the client betas"
		}
		if v8Lines[caseKey+"|h:anthropic-beta"] != inbound {
			return "", "v8 helper beta is not the verbatim client helper betas"
		}
		return rcliDivergenceHelperBetaPassthrough, ""
	case field == "h:accept" && endpoint == "stream":
		if prod == "text/event-stream" && v8 == "application/json" {
			return rcliDivergenceStreamTransport, ""
		}
	case field == "h:accept-encoding" && endpoint == "stream":
		if prod == "identity" && v8 == "gzip, deflate, br, zstd" {
			return rcliDivergenceStreamTransport, ""
		}
	case (field == "system" || field == "body") && strings.Contains(caseKey, "/helper-title/"):
		if field == "body" {
			signed, err := signAnthropicMessagesBody([]byte(v8))
			if err != nil || string(signed) != v8 {
				return "", "v8 helper cch is not self-consistent with the v8 signer"
			}
		}
		const prodBlock = `{"type":"text","text":"Return a short title.","cache_control":{"type":"ephemeral"}}`
		if strings.Count(prod, prodBlock) != 1 {
			return "", "production title helper lacks the added cache_control"
		}
		prodNorm := rcliCCHDigits.ReplaceAllString(strings.Replace(prod, prodBlock, `{"type":"text","text":"Return a short title."}`, 1), "cch=?;")
		if prodNorm == rcliCCHDigits.ReplaceAllString(v8, "cch=?;") {
			return rcliDivergenceHelperTitleCacheControl, ""
		}
	}
	return "", "unclassified helper difference"
}

// rcliCountTokensRealCLIShapeCase 对一个 count_tokens 用例整体核对真机形状;返回空串表示
// 满足,否则为不满足的原因。四项必须同时成立:
//  1. v8 body == 生产 body 删除 system 字段(无 UA 客户端另允许恰好一处 v8 默认 MCP 别名);
//  2. v8 beta == 客户端入站 beta 加 oauth(withClaudeOAuthCredentialBetas(inbound, false),
//     count_tokens 不加 extended-cache-ttl;无 UA 客户端无入站 beta,取 v8 的实测基线
//     claudeCountTokensBetasForCredential(true)),且等于真机 5 项;生产仍是 floor 并集;
//  3. v8 没有 x-stainless-timeout,header 名集合恰好比生产只少这一项;
//  4. v8 的 cc_version 与 system 行都为空(body 无 system)。
func rcliCountTokensRealCLIShapeCase(caseKey string, prodLines, v8Lines map[string]string) string {
	noUA := strings.Contains(caseKey, "client=no-ua/")
	prodBody, v8Body := prodLines[caseKey+"|body"], v8Lines[caseKey+"|body"]
	if !gjson.Get(prodBody, "system").Exists() {
		return "production count body has no system to strip"
	}
	stripped, err := sjson.Delete(prodBody, "system")
	if err != nil {
		return "strip production system: " + err.Error()
	}
	const v8Alias, prodName = `"name":"mcp__select_sight__term_Bash"`, `"name":"Bash"`
	if noUA && strings.Count(v8Body, v8Alias) == 1 {
		v8Body = strings.Replace(v8Body, v8Alias, prodName, 1)
	}
	if v8Body != stripped {
		return "v8 count body is not the production body without system"
	}
	inbound := rcliInboundCountTokensBetas
	wantV8Beta := withClaudeOAuthCredentialBetas(inbound, false)
	if noUA {
		inbound = ""
		wantV8Beta = claudeCountTokensBetasForCredential(true)
	}
	if prodLines[caseKey+"|h:anthropic-beta"] != rcliProdFloorUnion(inbound) {
		return "production count beta is not the floor union of the client betas"
	}
	if v8Beta := v8Lines[caseKey+"|h:anthropic-beta"]; v8Beta != wantV8Beta || v8Beta != rcliRealCLICountTokensBetas {
		return "v8 count beta is not the client betas plus oauth (real-cli 5-beta shape)"
	}
	if _, ok := v8Lines[caseKey+"|h:x-stainless-timeout"]; ok {
		return "v8 count still sends x-stainless-timeout"
	}
	var wantNames []string
	for _, name := range strings.Split(prodLines[caseKey+"|header-names"], ",") {
		if name != "x-stainless-timeout" {
			wantNames = append(wantNames, name)
		}
	}
	if v8Lines[caseKey+"|header-names"] != strings.Join(wantNames, ",") {
		return "v8 count header names are not production minus x-stainless-timeout"
	}
	if v8Lines[caseKey+"|cc_version"] != "" || v8Lines[caseKey+"|system"] != "" {
		return "v8 count still carries a system / cc_version"
	}
	return ""
}

// classifyRCLICountDivergence:count_tokens 用例只放行 rcliDivergenceCountTokensRealCLIShape
// 涉及的字段(beta、x-stainless-timeout、header 名集合、cc_version、system、body),且该用例
// 必须整体满足真机形状;会话、UA、X-Stainless-*、metadata 等其余字段必须逐字相等。
func classifyRCLICountDivergence(key, caseKey, field, prod string, prodLines, v8Lines map[string]string) (string, string) {
	if reason := rcliCountTokensRealCLIShapeCase(caseKey, prodLines, v8Lines); reason != "" {
		return "", reason
	}
	switch {
	case field == "h:anthropic-beta" || strings.HasPrefix(field, "beta["):
		return rcliDivergenceCountTokensRealCLIShape, ""
	case field == "h:x-stainless-timeout":
		if _, ok := v8Lines[key]; !ok && prod == "600" {
			return rcliDivergenceCountTokensRealCLIShape, ""
		}
	case field == "header-names", field == "cc_version", field == "system", field == "body":
		return rcliDivergenceCountTokensRealCLIShape, ""
	}
	return "", "unclassified count_tokens difference"
}

func classifyRCLIDivergence(key, prod, v8 string, prodLines, v8Lines map[string]string) (string, string) {
	caseKey := key[:strings.LastIndex(key, "|")]
	field := key[strings.LastIndex(key, "|")+1:]
	endpoint := caseKey[strings.LastIndex(caseKey, "/")+1:]
	if strings.Contains(caseKey, "/helper-") {
		return classifyRCLIHelperDivergence(caseKey, field, endpoint, prod, v8, prodLines, v8Lines)
	}
	if endpoint == "count" {
		return classifyRCLICountDivergence(key, caseKey, field, prod, prodLines, v8Lines)
	}
	switch {
	case field == "h:anthropic-beta" || strings.HasPrefix(field, "beta["):
		if prodLines[caseKey+"|h:anthropic-beta"] != rcliProdFloorUnionBetas {
			return "", "production beta is not the floor union"
		}
		if v8Lines[caseKey+"|h:anthropic-beta"] != rcliV8NativeOAuthMessagesBetas() {
			return "", "v8 beta is not the confirmed-native passthrough of the client betas"
		}
		return rcliDivergenceNativeBetaPassthrough, ""
	case field == "h:accept" && endpoint == "stream":
		if prod == "text/event-stream" && v8 == "application/json" {
			return rcliDivergenceStreamTransport, ""
		}
	case field == "h:accept-encoding" && endpoint == "stream":
		if prod == "identity" && v8 == "gzip, deflate, br, zstd" {
			return rcliDivergenceStreamTransport, ""
		}
	case field == "system":
		if rcliCCHDigits.ReplaceAllString(prod, "cch=?;") == rcliCCHDigits.ReplaceAllString(v8, "cch=?;") {
			return rcliDivergenceCCHAlgorithm, ""
		}
	case field == "body":
		signed, err := signAnthropicMessagesBody([]byte(v8))
		if err != nil || string(signed) != v8 {
			return "", "v8 cch is not self-consistent with the v8 signer"
		}
		const prodDisplay = `"thinking":{"type":"enabled","budget_tokens":31999,"display":"summarized"}`
		if strings.Count(prod, prodDisplay) != 1 {
			return "", "production body lacks the summarized thinking display"
		}
		prodNorm := rcliCCHDigits.ReplaceAllString(strings.Replace(prod, prodDisplay, `"thinking":{"type":"enabled","budget_tokens":31999}`, 1), "cch=?;")
		v8Norm := rcliCCHDigits.ReplaceAllString(v8, "cch=?;")
		if endpoint == "execute" && strings.HasSuffix(prodNorm, "}") {
			prodNorm = strings.TrimSuffix(prodNorm, "}") + `,"stream":false}`
		}
		if prodNorm == v8Norm {
			return rcliDivergenceNativeBodyShape, ""
		}
	}
	return "", "unclassified difference"
}

// rcliRequireProductionSourceTree 守护 golden 写入路径:golden 代表生产 c6c3d3ab1 的出站
// 形状,只能在生产源码树里用 RCLI_PARITY_WRITE 重建(见文件顶部"golden 来源"注释:
// git archive c6c3d3ab1 后把本文件 sed 成 module 路径 .../v7)。当前 v8 树的 module 路径
// 含 /v8——在 v8 树里执行写入会用当前 v8 输出覆盖生产 golden、静默放过回归,一律直接失败。
// 通过运行时包导入路径判断版本(sed 改写 module 路径后随之变化,比源码常量更可信)。
func rcliRequireProductionSourceTree(t *testing.T) {
	t.Helper()
	pkgPath := reflect.TypeOf(rcliCapture{}).PkgPath()
	if !strings.Contains(pkgPath, "/v7/") {
		t.Fatalf("RCLI_PARITY_WRITE 只允许在生产源码树(module 路径 .../v7)里重建 golden;"+
			"当前 module 路径=%q 不是生产树,拒绝用当前树输出覆盖生产 golden", pkgPath)
	}
}

// parityAssertGoldenSHA256 读取 testdata 下的 golden、计算 sha256,与写死在测试里的常量
// 比对。任何对 golden 的改动都会让断言失败,除非同一提交里显式更新常量——这样"改 golden"
// 就是一个可审计、不可静默的动作。被两份生产对照 golden 的锁定测试共用。
func parityAssertGoldenSHA256(t *testing.T, filename, want string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", filename))
	if err != nil {
		t.Fatalf("read golden %s: %v", filename, err)
	}
	got := fmt.Sprintf("%x", sha256.Sum256(raw))
	if got != want {
		t.Fatalf("golden %s sha256=%s, want %s;golden 代表生产 c6c3d3ab1 出站形状,"+
			"任何改动都必须显式可审计:若确为从生产源码树重建,请在测试常量里同步更新该 sha256",
			filename, got, want)
	}
}

// TestClaudeRealCLIOutboundParityGoldenContentLocked 锁定真实 CLI 出站 golden 的内容哈希,
// 防止上游同步在同一提交里悄悄重写 golden、改掉 wantDivergences 计数来静默放过回归。
func TestClaudeRealCLIOutboundParityGoldenContentLocked(t *testing.T) {
	parityAssertGoldenSHA256(t, rcliGoldenFile, rcliGoldenSHA256)
}

func rcliCompareWithGolden(t *testing.T, got []string, prefixFilter func(string) bool, wantDivergences map[string]int) {
	t.Helper()
	if path := os.Getenv("RCLI_PARITY_WRITE"); path != "" {
		rcliRequireProductionSourceTree(t)
		if err := os.WriteFile(path, []byte(strings.Join(got, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d lines to %s", len(got), path)
		return
	}
	raw, err := os.ReadFile(filepath.Join("testdata", rcliGoldenFile))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	var want []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "RCLI|") && prefixFilter(line) {
			want = append(want, line)
		}
	}
	if len(want) == 0 {
		t.Fatal("golden has no lines for this matrix")
	}
	prodLines, v8Lines := rcliLineMap(want), rcliLineMap(got)
	// 行键数不同只允许来自 beta 项数不同(多出/缺少的 beta[NN] 行在下面逐条按已登记
	// beta 类核对),以及 count_tokens 真机形状缺少的 h:x-stainless-timeout 行(下面逐条按
	// rcliDivergenceCountTokensRealCLIShape 核对);其余任何键缺失或多出都在下面单独报错。
	nonBetaCount := func(lines map[string]string) int {
		n := 0
		for key := range lines {
			if !strings.HasPrefix(key[strings.LastIndex(key, "|")+1:], "beta[") && !strings.HasSuffix(key, "/count|h:x-stainless-timeout") {
				n++
			}
		}
		return n
	}
	if nonBetaCount(prodLines) != nonBetaCount(v8Lines) {
		t.Errorf("non-beta line key count: production %d, v8 %d", nonBetaCount(prodLines), nonBetaCount(v8Lines))
	}
	exact := 0
	divergences := map[string]int{}
	keys := make([]string, 0, len(prodLines))
	for key := range prodLines {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		prod := prodLines[key]
		v8, ok := v8Lines[key]
		if !ok {
			if class, okBeta := rcliBetaIndexLineClass(key, prodLines, v8Lines); okBeta {
				divergences[class]++
				continue
			}
			if strings.HasSuffix(key, "/count|h:x-stainless-timeout") {
				if class, reason := classifyRCLIDivergence(key, prod, "", prodLines, v8Lines); class != "" {
					divergences[class]++
					continue
				} else {
					t.Errorf("v8 is missing production line (%s) %s", reason, rcliTruncate(key+" "+prod))
					continue
				}
			}
			t.Errorf("v8 is missing production line %s", rcliTruncate(key+" "+prod))
			continue
		}
		if prod == v8 {
			exact++
			continue
		}
		class, reason := classifyRCLIDivergence(key, prod, v8, prodLines, v8Lines)
		if class == "" {
			t.Errorf("real-cli outbound mismatch (%s) %s\n  prod: %s\n    v8: %s", reason, key, rcliTruncate(prod), rcliTruncate(v8))
			continue
		}
		divergences[class]++
	}
	for key := range v8Lines {
		if _, ok := prodLines[key]; !ok {
			if class, okBeta := rcliBetaIndexLineClass(key, prodLines, v8Lines); okBeta {
				divergences[class]++
				continue
			}
			t.Errorf("v8 line not in production golden: %s", rcliTruncate(key+" "+v8Lines[key]))
		}
	}
	for name, n := range wantDivergences {
		if divergences[name] != n {
			t.Errorf("known divergence %s lines = %d, want %d", name, divergences[name], n)
		}
	}
	for name, n := range divergences {
		if _, ok := wantDivergences[name]; !ok {
			t.Errorf("unregistered divergence %s lines = %d", name, n)
		}
	}
	t.Logf("real-cli outbound parity: %d/%d lines byte-equal to production c6c3d3ab1; known divergences %v", exact, len(prodLines), divergences)
}

// rcliBetaIndexLineClass:两边 beta 项数不同时,只出现在一边的 beta[NN] 行归入该用例
// h:anthropic-beta 行所属的已登记 beta 类(该行本身仍按类别逐字约束)。
func rcliBetaIndexLineClass(key string, prodLines, v8Lines map[string]string) (string, bool) {
	caseKey := key[:strings.LastIndex(key, "|")]
	if !strings.HasPrefix(key[strings.LastIndex(key, "|")+1:], "beta[") {
		return "", false
	}
	betaKey := caseKey + "|h:anthropic-beta"
	prod, okProd := prodLines[betaKey]
	v8, okV8 := v8Lines[betaKey]
	if !okProd || !okV8 || prod == v8 {
		return "", false
	}
	class, reason := classifyRCLIDivergence(betaKey, prod, v8, prodLines, v8Lines)
	return class, reason == "" && class != ""
}

// rcliAssertVersionIndependent:修复后 2.1.252/2.1.260/2.1.319 必须与已确认的 2.1.321 走同一
// 条出站路径——把版本号与 cch 归一化后,同一账号/端点的全部行必须逐字相同。
func rcliAssertVersionIndependent(t *testing.T, got []string) {
	t.Helper()
	versionPattern := regexp.MustCompile(`2\.1\.(252|260|319|321)`)
	byShape := map[string]map[string]string{}
	for _, line := range got {
		key, value, _ := strings.Cut(line, " ")
		parts := strings.Split(key, "|")
		if len(parts) != 3 {
			continue
		}
		caseParts := strings.Split(parts[1], "/")
		version, shape := caseParts[0], strings.Join(caseParts[1:], "/")+"|"+parts[2]
		normalized := rcliCCHDigits.ReplaceAllString(versionPattern.ReplaceAllString(value, "2.1.X"), "cch=?;")
		if byShape[shape] == nil {
			byShape[shape] = map[string]string{}
		}
		byShape[shape][version] = normalized
	}
	for shape, versions := range byShape {
		reference, ok := versions["client=2.1.321"]
		if !ok {
			continue
		}
		for version, value := range versions {
			if value != reference {
				t.Errorf("%s %s differs from the confirmed 2.1.321 client:\n  2.1.321: %s\n  %s: %s", version, shape, rcliTruncate(reference), version, rcliTruncate(value))
			}
		}
	}
}

func rcliTruncate(s string) string {
	if os.Getenv("RCLI_PARITY_FULL") != "" || len(s) <= 600 {
		return s
	}
	return s[:600] + "…"
}

// TestClaudeRealCLIOutboundParityWithProductionC6C3D3AB1 (item 1):真实 claude-cli
// 2.1.252/2.1.260/2.1.319(以及 2.1.321 对照)经农场号与非农场 OAuth 号的
// Execute/ExecuteStream 出站必须与生产 c6c3d3ab1 对同一入站逐字节一致。
func TestClaudeRealCLIOutboundParityWithProductionC6C3D3AB1(t *testing.T) {
	cases := rcliItem1Cases()
	if os.Getenv("RCLI_PARITY_WRITE") != "" {
		cases = append(cases, rcliItem2Cases()...)
		cases = append(cases, rcliHelperCases()...)
	}
	got := collectRCLIParityLines(t, cases)
	rcliCompareWithGolden(t, got, func(line string) bool {
		return !strings.Contains(line, "/count|") && !strings.Contains(line, "/helper-")
	}, map[string]int{
		// 96 -> 112:v8 在 context-management 后插入 prompt-caching-scope(9 -> 10 项),
		// 原本两边恰好同位的 beta[06](mid-conversation-system)错位,beta[09] 只在 v8 出现、
		// beta[08](effort)重新对齐;每用例 6 -> 7 行(beta[03..07]+beta[09]+h:anthropic-beta)x 16。
		rcliDivergenceNativeBetaPassthrough: 112,
		rcliDivergenceStreamTransport:       16,
		rcliDivergenceCCHAlgorithm:          16,
		rcliDivergenceNativeBodyShape:       16,
	})
	rcliAssertVersionIndependent(t, got)
}

// TestClaudeCountTokensOutboundParityWithProductionC6C3D3AB1 (item 2):OAuth 农场号与
// 非农场号在 api.anthropic.com 上的 count_tokens 出站,对真实 claude-cli 2.1.252 入站与无 UA
// 的 API 客户端入站:请求头全部名字与值、Anthropic-Beta 逐项与顺序、header 名集合、
// metadata(两边都无)、会话头、UA、X-Stainless-* 必须与生产 c6c3d3ab1 逐字节一致;
// beta / X-Stainless-Timeout / header 名集合 / cc_version / system / body 只按
// rcliDivergenceCountTokensRealCLIShape(真机形状,用户定:谁更像真机用谁)整体放行,行数锁定。
func TestClaudeCountTokensOutboundParityWithProductionC6C3D3AB1(t *testing.T) {
	got := collectRCLIParityLines(t, rcliItem2Cases())
	// 42 行 = 4 用例 x 6 字段(h:anthropic-beta、h:x-stainless-timeout、header-names、
	// cc_version、system、body)+ beta[NN] 行(2.1.252 生产 8 项 vs v8 5 项:03/04 不同 +
	// 05-07 缺失 = 5 行 x 2;无 UA 生产 7 项 vs v8 5 项:4 行 x 2)。
	rcliCompareWithGolden(t, got, func(line string) bool { return strings.Contains(line, "/count|") }, map[string]int{
		rcliDivergenceCountTokensRealCLIShape: 42,
	})
}

// TestRCLICountTokensRealCLIShapeClassifierIsStrict:真机形状类只在四项条件同时成立时放行;
// 任一条件被破坏(body 带回 system、仍发 timeout、beta 多一项、多一个 header 名)都必须
// 让该用例的全部差异行变成未登记。
func TestRCLICountTokensRealCLIShapeClassifierIsStrict(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", rcliGoldenFile))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	var want []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "RCLI|") && strings.Contains(line, "/count|") {
			want = append(want, line)
		}
	}
	prodLines := rcliLineMap(want)
	base := rcliLineMap(collectRCLIParityLines(t, rcliItem2Cases()))
	for _, caseKey := range []string{"RCLI|client=2.1.252/farm/count", "RCLI|client=no-ua/nonfarm/count"} {
		if reason := rcliCountTokensRealCLIShapeCase(caseKey, prodLines, base); reason != "" {
			t.Fatalf("%s: current v8 shape rejected: %s", caseKey, reason)
		}
		mutations := map[string]func(m map[string]string){
			"body keeps system": func(m map[string]string) { m[caseKey+"|body"] = prodLines[caseKey+"|body"] },
			"sends timeout":     func(m map[string]string) { m[caseKey+"|h:x-stainless-timeout"] = "600" },
			"extra beta":        func(m map[string]string) { m[caseKey+"|h:anthropic-beta"] += ",prompt-caching-scope-2026-01-05" },
			"extra header":      func(m map[string]string) { m[caseKey+"|header-names"] += ",x-extra" },
			"cc_version kept":   func(m map[string]string) { m[caseKey+"|cc_version"] = prodLines[caseKey+"|cc_version"] },
		}
		for name, mutate := range mutations {
			v8Lines := make(map[string]string, len(base))
			for k, v := range base {
				v8Lines[k] = v
			}
			mutate(v8Lines)
			if class, _ := classifyRCLIDivergence(caseKey+"|body", prodLines[caseKey+"|body"], v8Lines[caseKey+"|body"], prodLines, v8Lines); class != "" {
				t.Errorf("%s / %s: classified as %s, want unregistered", caseKey, name, class)
			}
		}
	}
}

// TestClaudeRealCLIHelperOutboundParityWithProductionC6C3D3AB1:真实 claude-cli 2.1.252 /
// 2.1.319(@anthropic-ai/sdk 0.112.1,与 2.1.321 基线三元组不同)的 Haiku helper(配额探针、
// 会话标题)经农场号与非农场 OAuth 号出站,必须与生产 c6c3d3ab1 对同一入站逐字节一致:
// 会话头透传客户端会话且与 body metadata.user_id 一致,Anthropic-Beta 不按 CLI 基线改写。
func TestClaudeRealCLIHelperOutboundParityWithProductionC6C3D3AB1(t *testing.T) {
	got := collectRCLIParityLines(t, rcliHelperCases())
	rcliCompareWithGolden(t, got, func(line string) bool { return strings.Contains(line, "/helper-") }, map[string]int{
		rcliDivergenceHelperBetaPassthrough:   52,
		rcliDivergenceStreamTransport:         8,
		rcliDivergenceHelperTitleCacheControl: 8,
	})
}
