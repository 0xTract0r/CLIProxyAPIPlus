package executor

// Claude 出站身份与生产 c6c3d3ab1 的逐字节对照(parity)测试。
//
// golden 来源:在 tmp/prod-src(`git archive c6c3d3ab1` 解出的生产源码)里用同一夹具
// 运行生产 oracle 测试,输出 PARITY 行后排序存入
// testdata/claude_oauth_identity_parity_c6c3d3ab1.golden(逐字未改)。两边夹具相同:
// 固定 .synthetic-device-salt、固定账号文件名、同一入站 headers/payload、生产启动期
// seedClaudeObservedHighWaterFromLoadedAuths 等价的 SeedClaudeObservedHighWaterFromAuth。
// 唯一差异是出站拦截方式:生产 v7 没有 serving 测试 seam,oracle 用 loopback base_url;
// 生产的身份字段(device_id / user_id / UA / X-Stainless-* / cc_version)不依赖 base_url
// (base_url 只决定鉴权头与 x-client-request-id),所以与 api.anthropic.com 上的真实
// 出站一致。v8 这边用 helps.WithServingTransportOverrideForTest 保持真实 URL
// https://api.anthropic.com,走生产真实路径(v8 有若干按 origin 区分的逻辑)。
//
// 入站经 gin 上下文携带(与真实 HTTP 入口相同,生产 cloak 判定读 gin UA),真实
// claude-cli 请求在 system[0] 自带 billing header。
//
// 随机值(生产 uuid.New() 生成的 session_id)只做格式断言:摘要里输出 <uuid>。
// 已知且有意保留的 v8 差异由 classifyClaudeOAuthParityDivergence 逐字段约束放行,
// 三类行数精确锁定;device_id / account_uuid / session / 平台在任何类里都必须与生产
// 完全相同。stabilize=true(生产配置)下 messages 路径全部逐字相等。
//
// 复现 golden:git archive c6c3d3ab1 解到 tmp/prod-src,把本文件夹具(去掉 v8 seam,
// 改为 auth.Attributes["base_url"]=httptest server)放进其 internal/runtime/executor
// 运行,grep '^PARITY|' | sort 覆盖 testdata。

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	fileauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	parityFixedSaltHex      = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	parityContainerDeviceID = "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee01"
	parityClientDeviceID    = "c11e47000000000000000000000000000000000000000000000000000000abcd"
	parityClientSessionID   = "5e55105e-0000-4000-8000-000000000001"
	parityClientAccountUUID = "acc00000-0000-4000-8000-000000000001"
	parityPollutedPoolID    = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	parityModel             = "claude-3-5-sonnet-20241022"
)

var parityUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type parityCapture struct {
	Host   string
	Path   string
	Body   []byte
	Header http.Header
}

// parityUpstream 进程内上游:经 serving 测试 seam 注入,从不拨号。
type parityUpstream struct {
	mu   sync.Mutex
	caps []parityCapture
}

func (u *parityUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	u.mu.Lock()
	u.caps = append(u.caps, parityCapture{Host: r.URL.Host, Path: r.URL.Path, Body: body, Header: r.Header.Clone()})
	u.mu.Unlock()
	rec := httptest.NewRecorder()
	switch {
	case strings.HasSuffix(r.URL.Path, "/count_tokens"):
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{"input_tokens":3}`)
	case gjson.GetBytes(body, "stream").Bool():
		rec.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(rec, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_p\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\""+parityModel+"\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n"+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	default:
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{"id":"msg_p","type":"message","model":"` + parityModel + `","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

func (u *parityUpstream) captures() []parityCapture {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]parityCapture(nil), u.caps...)
}

type parityAccount struct {
	file    string
	token   string
	farm    bool
	pool    []string
	persist string // 持久化高水位版本;空 = 无
}

type parityFixture struct {
	manager  *cliproxyauth.Manager
	upstream *parityUpstream
	authIDs  map[string]string
	authDir  string
}

func newParityFixture(t *testing.T, stabilize bool, accounts []parityAccount) *parityFixture {
	t.Helper()
	resetClaudeDeviceProfileCache()
	t.Cleanup(resetClaudeDeviceProfileCache)
	t.Setenv(cliproxyauth.FarmRequireContainerAliveEnvVar, "0")
	upstream := &parityUpstream{}
	authDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(authDir, ".synthetic-device-salt"), []byte(parityFixedSaltHex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, acct := range accounts {
		file := map[string]any{
			"type":          "claude",
			"email":         acct.file + "@example.invalid",
			"access_token":  acct.token,
			"refresh_token": "sk-ant-ort01-parity-refresh-not-real",
			"last_refresh":  time.Now().UTC().Format(time.RFC3339),
			"expired":       time.Now().Add(6 * time.Hour).UTC().Format(time.RFC3339),
			"proxy_url":     "direct",
		}
		if acct.farm {
			file["claude_device_id"] = parityContainerDeviceID
			file["farm_enrolled"] = true
		}
		if len(acct.pool) > 0 {
			file["claude_device_ids"] = acct.pool
		}
		if acct.persist != "" {
			file[cliproxyauth.ClaudeDeviceHighWaterMetadataKey] = map[string]string{
				"user_agent": "claude-cli/" + acct.persist + " (external, cli)", "version": acct.persist,
				"package_version": "0.80.0", "runtime_version": "v24.6.0", "os": "MacOS", "arch": "arm64", "source": "observed",
			}
		}
		raw, _ := json.MarshalIndent(file, "", "  ")
		if err := os.WriteFile(filepath.Join(authDir, acct.file), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store := fileauth.NewFileTokenStore()
	store.SetBaseDir(authDir)
	cfg := &config.Config{AuthDir: authDir}
	if stabilize {
		on := true
		cfg.ClaudeHeaderDefaults.StabilizeDeviceProfile = &on
	}
	manager := cliproxyauth.NewManager(store, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(NewClaudeExecutorWithManager(cfg, manager))
	listed, err := store.List(context.Background())
	if err != nil || len(listed) != len(accounts) {
		t.Fatalf("List n=%d err=%v", len(listed), err)
	}
	ids := map[string]string{}
	for _, auth := range listed {
		if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
			t.Fatal(errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: parityModel}})
		id := auth.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		ids[auth.FileName] = auth.ID
		// 生产启动期 seedClaudeObservedHighWaterFromLoadedAuths 的等价物。
		helps.SeedClaudeObservedHighWaterFromAuth(auth)
	}
	return &parityFixture{manager: manager, upstream: upstream, authIDs: ids, authDir: authDir}
}

func parityPayload(userIDMode, clientVersion string, stream bool) []byte {
	meta := ""
	switch userIDMode {
	case "full":
		inner := `{"device_id":"` + parityClientDeviceID + `","account_uuid":"` + parityClientAccountUUID + `","session_id":"` + parityClientSessionID + `"}`
		quoted, _ := json.Marshal(inner)
		meta = `,"metadata":{"user_id":` + string(quoted) + `}`
	case "flat":
		meta = `,"metadata":{"user_id":"user_` + parityClientDeviceID + `_account_` + parityClientAccountUUID + `_session_` + parityClientSessionID + `"}`
	case "missing":
	}
	streamField := ""
	if stream {
		streamField = `,"stream":true`
	}
	system := ""
	if clientVersion != "" {
		// 真实 claude-cli 每个请求都在 system[0] 自带 billing header。
		system = `,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=` + clientVersion + `.e3b; cc_entrypoint=cli; cch=00000;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."}]`
	}
	return []byte(`{"model":"` + parityModel + `","max_tokens":64` + streamField + system + `,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]` + meta + `}`)
}

func parityHeaders(version string) http.Header {
	if version == "" {
		// 非 claude-cli 客户端:无设备候选。
		return http.Header{"User-Agent": {"python-httpx/0.27.0"}}
	}
	h := versionedInboundHeaders(version)
	h.Set("X-App", "cli")
	h.Set("Anthropic-Beta", "claude-code-20250219,oauth-2025-04-20")
	h.Set("X-Claude-Code-Session-Id", parityClientSessionID)
	return h
}

func (f *parityFixture) run(t *testing.T, endpoint, file, userIDMode, version string) parityCapture {
	t.Helper()
	before := len(f.upstream.captures())
	payload := parityPayload(userIDMode, version, endpoint == "stream")
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         parityHeaders(version),
		Metadata:        map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: f.authIDs[file]},
	}
	req := cliproxyexecutor.Request{Model: parityModel, Payload: payload}
	ctx := helps.WithServingTransportOverrideForTest(parityGinContext(context.Background(), opts.Headers), f.upstream)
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
		t.Fatalf("captures %d -> %d, want +1 (paths=%v)", before, len(caps), parityPaths(caps))
	}
	last := caps[len(caps)-1]
	if last.Host != "api.anthropic.com" {
		t.Fatalf("upstream host = %q, want api.anthropic.com", last.Host)
	}
	return last
}

func parityPaths(caps []parityCapture) []string {
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		out = append(out, c.Path)
	}
	return out
}

// parityGinContext 模拟真实 HTTP 入口:入站头挂在 gin 请求上(生产 cloak 判定与设备
// 候选都读 gin 头),与 Options.Headers 一致。
func parityGinContext(ctx context.Context, headers http.Header) context.Context {
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginReq := httptest.NewRequest(http.MethodPost, "http://localhost/v1/messages", nil)
	ginReq.Header = headers.Clone()
	ginCtx.Request = ginReq
	return context.WithValue(ctx, "gin", ginCtx)
}

// parityHeader 大小写无关取头:v8 在出站前把部分头名改成真实客户端线上大小写
// (如 X-Stainless-OS),Header.Get 取不到非规范键。
func parityHeader(h http.Header, name string) string {
	if v := h.Get(name); v != "" {
		return v
	}
	for k, vs := range h {
		if strings.EqualFold(k, name) && len(vs) > 0 {
			return vs[0]
		}
	}
	return ""
}

// paritySummary 只输出与身份相关、确定性的字段;随机 session 只输出格式类别。
// 必须与生产 oracle 中的同名函数逐字一致(golden 由它产出)。
func paritySummary(c parityCapture) string {
	node := gjson.GetBytes(c.Body, "metadata.user_id")
	userID := "ABSENT"
	if node.Exists() {
		raw := node.String()
		if gjson.Valid(raw) && strings.HasPrefix(strings.TrimSpace(raw), "{") {
			sid := gjson.Get(raw, "session_id").String()
			sidClass := "session=" + sid
			if sid != parityClientSessionID {
				if parityUUIDPattern.MatchString(sid) {
					sidClass = "session=<uuid>"
				} else {
					sidClass = "session=<other:" + sid + ">"
				}
			}
			keys := []string{}
			gjson.Parse(raw).ForEach(func(k, _ gjson.Result) bool { keys = append(keys, k.String()); return true })
			userID = fmt.Sprintf("json{keys=%s device=%s account=%q %s}", strings.Join(keys, ","), gjson.Get(raw, "device_id").String(), gjson.Get(raw, "account_uuid").String(), sidClass)
		} else {
			userID = "string:" + raw
		}
	}
	billing := ""
	gjson.GetBytes(c.Body, "system").ForEach(func(_, v gjson.Result) bool {
		if text := v.Get("text").String(); strings.HasPrefix(text, "x-anthropic-billing-header:") {
			if i := strings.Index(text, "cc_version="); i >= 0 {
				rest := text[i+len("cc_version="):]
				if j := strings.Index(rest, ";"); j >= 0 {
					rest = rest[:j]
				}
				parts := strings.Split(rest, ".")
				if len(parts) >= 3 {
					billing = strings.Join(parts[:3], ".")
				}
			}
			return false
		}
		return true
	})
	return fmt.Sprintf("path=%s ua=%q pkg=%s rt=%s os=%s arch=%s cc_version=%s user_id=%s",
		c.Path, parityHeader(c.Header, "User-Agent"), parityHeader(c.Header, "X-Stainless-Package-Version"), parityHeader(c.Header, "X-Stainless-Runtime-Version"),
		parityHeader(c.Header, "X-Stainless-Os"), parityHeader(c.Header, "X-Stainless-Arch"), billing, userID)
}

func readParityPool(t *testing.T, dir, file string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		t.Fatal(err)
	}
	return gjson.GetBytes(raw, claudeauth.ClaudeDeviceIDsMetadataKey).Raw
}

func mustParityAuth(t *testing.T, f *parityFixture, file string) *cliproxyauth.Auth {
	t.Helper()
	auth, ok := f.manager.GetByID(f.authIDs[file])
	if !ok {
		t.Fatalf("auth %s missing", file)
	}
	return auth
}

// collectClaudeOAuthParityLines 运行与生产 oracle 完全相同的矩阵,返回 PARITY 行。
func collectClaudeOAuthParityLines(t *testing.T) []string {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	emit := func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	for _, stabilize := range []bool{true, false} {
		for _, version := range []string{"2.1.260", "2.1.321"} {
			for _, kind := range []string{"farm", "nonfarm", "apikey"} {
				for _, mode := range []string{"full", "missing", "flat"} {
					for _, endpoint := range []string{"execute", "stream", "count"} {
						name := fmt.Sprintf("stab=%v/client=%s/%s/user_id=%s/%s", stabilize, version, kind, mode, endpoint)
						t.Run(name, func(t *testing.T) {
							acct := parityAccount{file: "claude-" + kind + ".json", token: "sk-ant-oat01-parity-" + kind + "-not-real"}
							if kind == "farm" {
								acct.farm = true
							}
							if kind == "apikey" {
								acct.token = "sk-ant-api03-parity-apikey-not-real"
							}
							f := newParityFixture(t, stabilize, []parityAccount{acct})
							c1 := f.run(t, endpoint, acct.file, mode, version)
							c2 := f.run(t, endpoint, acct.file, mode, version)
							pool := readParityPool(t, f.authDir, acct.file)
							synthetic := helps.SyntheticDeviceID(f.authDir, mustParityAuth(t, f, acct.file), "")
							emit("PARITY|%s|req1 %s", name, paritySummary(c1))
							emit("PARITY|%s|req2 %s", name, paritySummary(c2))
							emit("PARITY|%s|pool %s", name, pool)
							emit("PARITY|%s|synthetic %s", name, synthetic)
							assertParityNoProfileFetch(t, f)
							assertParityDeviceConsistency(t, kind, synthetic, pool, c1, c2)
						})
					}
				}
			}
		}
	}
	for _, kind := range []string{"farm", "nonfarm"} {
		name := "polluted/" + kind
		t.Run(name, func(t *testing.T) {
			acct := parityAccount{file: "claude-polluted-" + kind + ".json", token: "sk-ant-oat01-parity-polluted-" + kind + "-not-real", farm: kind == "farm", pool: []string{parityPollutedPoolID}}
			f := newParityFixture(t, true, []parityAccount{acct})
			c := f.run(t, "execute", acct.file, "full", "2.1.260")
			pool := readParityPool(t, f.authDir, acct.file)
			emit("PARITY|%s|req1 %s", name, paritySummary(c))
			emit("PARITY|%s|pool %s", name, pool)
			assertParityNoProfileFetch(t, f)
			// 被历史随机路径污染的池:出站仍是生产值,且池被纠正为出站值并落盘。
			assertParityDeviceConsistency(t, kind, helps.SyntheticDeviceID(f.authDir, mustParityAuth(t, f, acct.file), ""), pool, c)
		})
	}
	t.Run("version/apus01", func(t *testing.T) {
		apus := parityAccount{file: "claude-apus-01.json", token: "sk-ant-oat01-parity-apus01-not-real", persist: "2.1.260"}
		peer := parityAccount{file: "claude-peer.json", token: "sk-ant-oat01-parity-peer-not-real", persist: "2.1.319"}
		f := newParityFixture(t, true, []parityAccount{apus, peer})
		emit("PARITY|version/apus01-client2.1.260|req1 %s", paritySummary(f.run(t, "execute", apus.file, "full", "2.1.260")))
		emit("PARITY|version/apus01-noclient|req1 %s", paritySummary(f.run(t, "execute", apus.file, "missing", "")))
	})
	t.Run("version/apus03", func(t *testing.T) {
		apus := parityAccount{file: "claude-apus-03.json", token: "sk-ant-oat01-parity-apus03-not-real", persist: "2.1.197"}
		peer := parityAccount{file: "claude-peer.json", token: "sk-ant-oat01-parity-peer-not-real", persist: "2.1.319"}
		f := newParityFixture(t, true, []parityAccount{apus, peer})
		emit("PARITY|version/apus03-client2.1.260|req1 %s", paritySummary(f.run(t, "execute", apus.file, "full", "2.1.260")))
	})
	t.Run("version/farm", func(t *testing.T) {
		farm := parityAccount{file: "claude-farm-v.json", token: "sk-ant-oat01-parity-farmv-not-real", farm: true}
		peer := parityAccount{file: "claude-peer.json", token: "sk-ant-oat01-parity-peer-not-real", persist: "2.1.321"}
		f := newParityFixture(t, true, []parityAccount{farm, peer})
		emit("PARITY|version/farm-container2.1.319|req1 %s", paritySummary(f.run(t, "execute", farm.file, "full", "2.1.319")))
	})
	t.Run("version/zero", func(t *testing.T) {
		acct := parityAccount{file: "claude-zero.json", token: "sk-ant-oat01-parity-zero-not-real"}
		f := newParityFixture(t, true, []parityAccount{acct})
		emit("PARITY|version/zero-noclient|req1 %s", paritySummary(f.run(t, "execute", acct.file, "missing", "")))
	})
	sort.Strings(lines)
	return lines
}

// assertParityDeviceConsistency 锁定 v8 自身的一致性:管理端 synthetic_device_id 的
// 来源(SyntheticDeviceID)== 每次出站 metadata.user_id.device_id;OAuth 号的
// claude_device_ids 落盘为 [该值](纠正任何随机/污染值);API key 不写池。
func assertParityDeviceConsistency(t *testing.T, kind, synthetic, pool string, caps ...parityCapture) {
	t.Helper()
	if !parityHexDevice.MatchString(synthetic) {
		t.Fatalf("synthetic device id %q is not 64-hex", synthetic)
	}
	if kind == "farm" && synthetic != parityContainerDeviceID {
		t.Fatalf("farm synthetic device id = %q, want container %q", synthetic, parityContainerDeviceID)
	}
	for i, c := range caps {
		raw := gjson.GetBytes(c.Body, "metadata.user_id").String()
		if raw == "" {
			continue // count_tokens 删除了 metadata
		}
		if got := gjson.Get(raw, "device_id").String(); got != synthetic {
			t.Fatalf("request #%d outbound device_id = %q, want management/synthetic %q", i+1, got, synthetic)
		}
	}
	switch kind {
	case "apikey":
		if pool != "" {
			t.Fatalf("API-key credential wrote claude_device_ids = %s, want none", pool)
		}
	default:
		if want := `["` + synthetic + `"]`; pool != want {
			t.Fatalf("persisted claude_device_ids = %s, want %s", pool, want)
		}
	}
}

// assertParityNoProfileFetch: 生产没有 /api/oauth/profile 前置,v8 也不得发出。
func assertParityNoProfileFetch(t *testing.T, f *parityFixture) {
	t.Helper()
	for _, c := range f.upstream.captures() {
		if c.Path == "/api/oauth/profile" || !strings.HasPrefix(c.Path, "/v1/messages") {
			t.Fatalf("unexpected upstream path %q (production never pre-fetches /api/oauth/profile)", c.Path)
		}
	}
}

func readClaudeOAuthParityGolden(t *testing.T) []string {
	t.Helper()
	fh, err := os.Open(filepath.Join("testdata", "claude_oauth_identity_parity_c6c3d3ab1.golden"))
	if err != nil {
		t.Fatalf("open golden: %v", err)
	}
	defer fh.Close()
	var out []string
	scanner := bufio.NewScanner(fh)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		if line := scanner.Text(); strings.HasPrefix(line, "PARITY|") {
			out = append(out, line)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestClaudeOAuthIdentityParityWithProductionC6C3D3AB1(t *testing.T) {
	got := collectClaudeOAuthParityLines(t)
	if os.Getenv("CLAUDE_PARITY_DUMP") != "" {
		for _, line := range got {
			fmt.Println(line)
		}
	}
	want := readClaudeOAuthParityGolden(t)
	if len(got) != len(want) {
		t.Fatalf("parity line count = %d, golden = %d", len(got), len(want))
	}
	exact := 0
	divergences := map[string]int{}
	for i := range want {
		wantKey, wantVal, _ := strings.Cut(want[i], " ")
		gotKey, gotVal, _ := strings.Cut(got[i], " ")
		if wantKey != gotKey {
			t.Fatalf("parity line %d key = %q, golden key %q", i, gotKey, wantKey)
		}
		if gotVal == wantVal {
			exact++
			continue
		}
		divergence, reason := classifyClaudeOAuthParityDivergence(wantKey, wantVal, gotVal)
		if divergence == "" {
			t.Errorf("parity mismatch (%s)\n prod: %s\n   v8: %s", reason, want[i], got[i])
			continue
		}
		divergences[divergence]++
	}
	// 已登记差异的行数精确锁定:任何新增或消失都要重新审查。一行同时命中版本三元组与
	// count_tokens metadata 时归入 legacy 类(先判版本)。
	//
	// 重新审查记录(真实 CLI 识别对齐生产,claude_real_cli_outbound_parity_test.go):
	// 2.1.x 全部补丁版本都判为确认客户端后,stab=false/client=2.1.260 的 10 行改走与
	// client=2.1.321 完全相同的既有确认 legacy 路径(归一版本号后 108/108 行逐字相同),
	// 于是 count-tokens 36->32、legacy 82->92。stab=true(生产配置)行一条未变;
	// device_id/account/session 仍逐字等于生产。
	wantDivergences := map[string]int{
		claudeParityDivergenceRandomPoolPersisted: 74,
		claudeParityDivergenceCountTokensMetadata: 32,
		claudeParityDivergenceLegacyFloorTriple:   92,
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
	t.Logf("parity: %d/%d lines byte-equal to production c6c3d3ab1; known divergences %v", exact, len(want), divergences)
}

// claudeOAuthParityGoldenSHA256 锁定生产 c6c3d3ab1 OAuth 出站身份 golden 的内容哈希。
// golden 只能从生产源码树重建(见文件顶部"golden 来源"注释),任何改动都必须在同一提交里
// 显式更新该常量——把"改 golden"变成可审计动作,防止上游同步静默重写 golden 放过身份回归。
const claudeOAuthParityGoldenSHA256 = "528040155429ad8ec64c685ecf16eea95090449ba280f01b8a12eeae58944dd5"

// TestClaudeOAuthIdentityParityGoldenContentLocked 读取 golden、计算 sha256,与写死的常量
// 比对,任何对 golden 的改动都会失败,除非同一提交里显式更新常量。本文件自带 sha256 断言,
// 不依赖其它文件,防止上游同步整文件删改时静默丢掉这份身份 golden 的保护。
func TestClaudeOAuthIdentityParityGoldenContentLocked(t *testing.T) {
	const filename = "claude_oauth_identity_parity_c6c3d3ab1.golden"
	raw, err := os.ReadFile(filepath.Join("testdata", filename))
	if err != nil {
		t.Fatalf("read golden %s: %v", filename, err)
	}
	got := fmt.Sprintf("%x", sha256.Sum256(raw))
	if got != claudeOAuthParityGoldenSHA256 {
		t.Fatalf("golden %s sha256=%s, want %s;golden 代表生产 c6c3d3ab1 出站身份形状,"+
			"任何改动都必须显式可审计:若确为从生产源码树重建,请在测试常量里同步更新该 sha256",
			filename, got, claudeOAuthParityGoldenSHA256)
	}
}

const (
	// v8 修复后把出站 device_id 钉进 claude_device_ids(池 == [出站值]);生产从不写该键。
	// 原因:v8 登录路径仍会生成随机池、其它旧代码仍读池,钉成出站值可纠正历史污染并
	// 让读池的任何路径与出站一致。只在 pool 行出现,出站字节不受影响。
	claudeParityDivergenceRandomPoolPersisted = "pool-pinned-to-outbound-device"
	// v8 count_tokens 对直连 Anthropic / claude-code-cli 凭据删除 metadata 与 billing
	// header 之外的形状字段(上游 a2933c773:api.anthropic.com 对 count_tokens 的
	// metadata 直接 400 "Extra inputs are not permitted",且真实 2.1.220 count_tokens
	// 不带 system/metadata)。生产仍发 metadata 与注入 billing,属上游兼容性修复,
	// 不在本次身份回归范围内。
	claudeParityDivergenceCountTokensMetadata = "count-tokens-metadata-removed"
	// stabilize-device-profile=false(legacy)路径:v8 对缺 X-Stainless 版本头/未确认客户端
	// 统一到 fallback 三元组(2.1.211 / 0.94.0 / v26.3.0),生产 legacy 路径逐字透传入站
	// UA/pkg/runtime。生产配置 stabilize=true,不走该路径;stabilize=true 的全部行逐字相等。
	claudeParityDivergenceLegacyFloorTriple = "stabilize-off-legacy-floor-triple"
)

var parityFieldPattern = regexp.MustCompile(`(\w+)=("[^"]*"|json\{[^}]*\}|\S*)`)

func parityFields(val string) map[string]string {
	out := map[string]string{}
	for _, m := range parityFieldPattern.FindAllStringSubmatch(val, -1) {
		out[m[1]] = m[2]
	}
	return out
}

// classifyClaudeOAuthParityDivergence 只放行三类已登记且有逐字段约束的差异;
// device_id / account_uuid / session 等身份字段在任何一类里都必须与生产完全相同。
func classifyClaudeOAuthParityDivergence(key, prod, v8 string) (string, string) {
	field := key[strings.LastIndex(key, "|")+1:]
	caseName := strings.TrimPrefix(key[:strings.LastIndex(key, "|")], "PARITY|")
	if field == "pool" {
		// 生产不写池(空)或保留被污染的随机值;v8 必须恰好是 [该账号出站 device_id]。
		var pool []string
		if err := json.Unmarshal([]byte(v8), &pool); err != nil || len(pool) != 1 || !parityHexDevice.MatchString(pool[0]) {
			return "", "v8 pool is not a single 64-hex device id"
		}
		if pool[0] == parityPollutedPoolID {
			return "", "v8 kept the polluted random pool value"
		}
		return claudeParityDivergenceRandomPoolPersisted, ""
	}
	if field == "synthetic" {
		return "", "synthetic device id differs from production"
	}
	pf, vf := parityFields(prod), parityFields(v8)
	diff := map[string]bool{}
	for k := range pf {
		if pf[k] != vf[k] {
			diff[k] = true
		}
	}
	for k := range vf {
		if pf[k] != vf[k] {
			diff[k] = true
		}
	}
	if diff["path"] || diff["os"] || diff["arch"] {
		return "", "path/os/arch differ"
	}
	isCount := strings.HasSuffix(caseName, "/count")
	if diff["user_id"] {
		// 只允许 count_tokens 上 v8 整体删除 metadata(ABSENT);任何 device/account/session
		// 改写差异都不放行。
		if !isCount || vf["user_id"] != "ABSENT" {
			return "", "user_id differs outside count_tokens metadata removal"
		}
	}
	if diff["cc_version"] && !isCount {
		return "", "billing cc_version differs on messages path"
	}
	if diff["cc_version"] && vf["cc_version"] != "" {
		return "", "count_tokens billing present but different version"
	}
	versionTriple := diff["ua"] || diff["pkg"] || diff["rt"]
	if versionTriple {
		if !strings.Contains(caseName, "stab=false/") {
			return "", "UA/X-Stainless version differs with stabilize=true"
		}
		legacyUA := vf["ua"] == `"claude-cli/2.1.211 (external, cli)"` || vf["ua"] == pf["ua"]
		legacyPkg := (vf["pkg"] == "0.94.0" && vf["rt"] == "v26.3.0") || (vf["pkg"] == pf["pkg"] && vf["rt"] == pf["rt"])
		if !legacyUA || !legacyPkg {
			return "", "stabilize-off version differs from the fallback triple"
		}
		return claudeParityDivergenceLegacyFloorTriple, ""
	}
	if isCount && (diff["user_id"] || diff["cc_version"]) {
		return claudeParityDivergenceCountTokensMetadata, ""
	}
	return "", "unclassified difference"
}

var parityHexDevice = regexp.MustCompile(`^[0-9a-f]{64}$`)
