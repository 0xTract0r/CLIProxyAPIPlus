//go:build farmdeviceid_repro

package executor

// 农场 Claude OAuth 账号出站 metadata.user_id.device_id 实证测试(回归复现)。
//
// 背景:生产 c6c3d3ab1 的 applyCloaking 无条件调用 helps.InjectAccountDeviceID,
// 经 SyntheticDeviceID → explicitClaudeDeviceID 读 auth.Attributes["claude_device_id"]
// (由 ApplyRuntimeFieldsFromMetadata 从账号文件 metadata 水合),所以农场号出站
// device_id == 容器 userID。这是 fork 不变量"serving == 遥测 == 容器 userID"。
//
// v8 把该注入改成 `if !policy.ProfileClaudeCodeCLI && !claudeAuthIsKimiUpstream(auth)`,
// 而 sk-ant-oat OAuth 令牌令 ProfileClaudeCodeCLI=true,于是 OAuth 账号跳过注入,
// device_id 改由 ApplyClaudeCredentialMetadataDoc → EnsureDeviceIDPoolFor/SelectDeviceID
// 决定:读 metadata["claude_device_ids"] 池,为空则随机生成,完全不看 claude_device_id。
//
// 本文件是"回归复现测试":FarmDeviceID 断言期望 = 容器值 (a)。在修复前于 v8 上
// 预期 FAIL —— 失败本身就是证据。因此用构建标签 farmdeviceid_repro 隔离出常规
// 测试集/CI,只在显式加 -tags farmdeviceid_repro 时编译运行:
//
//	go test -tags farmdeviceid_repro ./internal/runtime/executor/ -run 'FarmDeviceID' -count=1 -v
//
// 不联网:serving 出站与 /api/oauth/profile 前置都由同一个进程内 RoundTripper
// (httptest.ResponseRecorder)服务,URL 保持生产的 https://api.anthropic.com,不拨号。
//   - serving 经测试专用 seam helps.WithServingTransportOverrideForTest 注入;
//   - profile 前置经 ClaudeExecutor.oauthProfileFetcher seam,但内部仍调用真实
//     claudeauth.ClaudeAuth.FetchOAuthProfile(真实请求构造、状态码判定、JSON 解析、
//     "failed with status 403" 错误文本 → isClaudeOAuthScope403),只把 HTTP client
//     换成进程内 transport,绕开 proxy_url=direct 会构造的直连 transport。
// 账号文件写在 t.TempDir()。建议用 umbrella scripts/ci/run-loopback-only.sh 包裹执行,
// 从内核层兜底禁外连。
//
// 走真实路径:
//   - 账号文件按生产形态写盘,经 sdk/auth.FileTokenStore.List 读出
//     (含 ApplyRuntimeFieldsFromMetadata 水合 claude_device_id → Attributes);
//   - 经 Manager.Load / Manager.Execute 走真实 prepareRequestAuth
//     (ClaudeExecutor.PrepareRequestAuth,即首请求前的 /api/oauth/profile 前置)
//     与 UpdatePreparedAuth → store.Save 回写盘。
//
// 入站客户端两档:2.1.260 低于 v8 指纹基线 2.1.321 → DetectClaudeCodeRequest
// Confirmed=false(走 cloak 分支);基线版本 → Confirmed=true(原生透传分支)。
// 两档都测,证明 device_id 结论不依赖客户端识别分支(门控只看凭据类型)。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	// 模拟容器 userID(= 账号文件 claude_device_id),64 位小写十六进制假值。
	farmContainerDeviceID = "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee01"
	// 模拟真实 claude-cli 客户端自带的原始 device_id(入站 metadata.user_id 内)。
	farmClientDeviceID = "c11e47000000000000000000000000000000000000000000000000000000abcd"
	// 客户端原始 session/account,便于识别是否被改写。
	farmClientSessionID   = "5e55105e-0000-4000-8000-000000000001"
	farmClientAccountUUID = "acc00000-0000-4000-8000-000000000001"
	// profile 前置返回的假账号 UUID。
	farmProfileAccountUUID = "facc0000-0000-4000-8000-0000000000aa"
	farmTestModel          = "claude-3-5-sonnet-20241022"
)

// farmDeviceIDClass 把出站 device_id 归类为 (a)/(b)/(c)。
func farmDeviceIDClass(got, container, client string) string {
	switch got {
	case container:
		return "(a) container claude_device_id"
	case client:
		return "(b) client original device_id"
	case "":
		return "(c) other: EMPTY / missing"
	default:
		return "(c) other: random-pool / synthetic value"
	}
}

// farmUpstream 是进程内上游:serving transport 被测试 seam
// (helps.WithServingTransportOverrideForTest)替换为直接调用 handler 的 RoundTripper,
// profile 前置的真实 FetchOAuthProfile 也用它作 transport;从不拨号,
// 出站 URL 保持生产的 https://api.anthropic.com(不改 base_url)。
type farmUpstream struct {
	handler     http.Handler
	profileMode string // "ok" 返回最小合法 profile;"forbidden" 返回 403 permission_error
	mu          sync.Mutex
	bodies      [][]byte
	paths       []string
	hosts       []string
}

// RoundTrip 在进程内用 httptest.ResponseRecorder 服务请求,不发生任何网络 I/O。
func (u *farmUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	u.mu.Lock()
	u.hosts = append(u.hosts, r.URL.Host)
	u.mu.Unlock()
	rec := httptest.NewRecorder()
	u.handler.ServeHTTP(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

func newFarmUpstream(t *testing.T, profileMode string) *farmUpstream {
	t.Helper()
	u := &farmUpstream{profileMode: profileMode}
	u.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 进程内 RoundTripper 直接拿客户端请求调 handler:GET(profile)的 Body 为 nil。
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		u.mu.Lock()
		u.paths = append(u.paths, r.URL.Path)
		if strings.HasPrefix(r.URL.Path, "/v1/messages") {
			u.bodies = append(u.bodies, body)
		}
		u.mu.Unlock()
		if r.URL.Path == "/api/oauth/profile" {
			w.Header().Set("Content-Type", "application/json")
			switch u.profileMode {
			case "ok":
				_, _ = w.Write([]byte(`{"account":{"uuid":"` + farmProfileAccountUUID + `","email":"farm-test@example.invalid"},"organization":{"uuid":"f0f00000-0000-4000-8000-0000000000bb","name":"Farm Test Org"}}`))
			default:
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement user:profile"}}`))
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_farm","type":"message","model":"` + farmTestModel + `","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	})
	return u
}

func (u *farmUpstream) messageBodies() [][]byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([][]byte, len(u.bodies))
	copy(out, u.bodies)
	return out
}

func (u *farmUpstream) allPaths() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.paths...)
}

func (u *farmUpstream) allHosts() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.hosts...)
}

// extractFarmOutboundUserID 解析出站 metadata.user_id。v8/生产都把它写成
// "JSON 文本的字符串";兼容旧扁平格式 user_<hex>_account_<uuid>_session_<uuid>。
func extractFarmOutboundUserID(t *testing.T, body []byte) (raw, deviceID, accountUUID, sessionID string) {
	t.Helper()
	node := gjson.GetBytes(body, "metadata.user_id")
	if !node.Exists() {
		return "", "", "", ""
	}
	raw = node.String()
	if node.Type == gjson.JSON {
		// 意外的嵌套对象形态。
		raw = node.Raw
	}
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") {
		return raw, gjson.Get(trimmed, "device_id").String(), gjson.Get(trimmed, "account_uuid").String(), gjson.Get(trimmed, "session_id").String()
	}
	// 旧格式 user_<hex>_account_<uuid>_session_<uuid>
	if strings.HasPrefix(trimmed, "user_") {
		rest := strings.TrimPrefix(trimmed, "user_")
		if idx := strings.Index(rest, "_account_"); idx >= 0 {
			deviceID = rest[:idx]
			rest = rest[idx+len("_account_"):]
			if j := strings.Index(rest, "_session_"); j >= 0 {
				accountUUID = rest[:j]
				sessionID = rest[j+len("_session_"):]
			}
		}
	}
	return raw, deviceID, accountUUID, sessionID
}

// farmAccountFile 构造与生产农场号同形态的账号文件 JSON:
// type=claude、sk-ant-oat01- 访问令牌、claude_device_id=容器值,
// 不含 claude_device_ids / account_uuid。
func farmAccountFile(accessToken string) map[string]any {
	return map[string]any{
		"type":             "claude",
		"email":            "farm-test@example.invalid",
		"access_token":     accessToken,
		"refresh_token":    "sk-ant-ort01-farm-test-refresh-token-not-real",
		"id_token":         "",
		"last_refresh":     time.Now().UTC().Format(time.RFC3339),
		"expired":          time.Now().Add(6 * time.Hour).UTC().Format(time.RFC3339),
		"proxy_url":        "direct", // operator sentinel:允许 fail-close 直连(实际由测试 transport 在进程内处理)
		"claude_device_id": farmContainerDeviceID,
		"farm_enrolled":    true,
	}
}

type farmFixture struct {
	authDir  string
	filePath string
	authID   string
	manager  *cliproxyauth.Manager
	executor *ClaudeExecutor
	upstream *farmUpstream
	store    *fileauth.FileTokenStore
	profiles *atomic.Int32
}

// newFarmFixture 写盘 → FileTokenStore.List 读出(真实水合)→ Manager.Load。
// profileMode: "ok" 返回最小合法 profile;"forbidden" 返回 403 风格错误。
func newFarmFixture(t *testing.T, accessToken, profileMode string) *farmFixture {
	t.Helper()
	resetClaudeDeviceProfileCache()
	t.Cleanup(resetClaudeDeviceProfileCache)
	// 测试不依赖农场"已开通"门;显式保持默认武装态与生产一致(未设置=武装),
	// 账号带合法 claude_device_id 所以不会被拦。
	t.Setenv(cliproxyauth.FarmRequireContainerAliveEnvVar, "0")

	upstream := newFarmUpstream(t, profileMode)
	authDir := t.TempDir()
	fileName := "claude-farm-" + strings.ReplaceAll(strings.ToLower(t.Name()), "/", "-") + ".json"
	filePath := filepath.Join(authDir, fileName)
	raw, errMarshal := json.MarshalIndent(farmAccountFile(accessToken), "", "  ")
	if errMarshal != nil {
		t.Fatalf("marshal account file: %v", errMarshal)
	}
	if errWrite := os.WriteFile(filePath, raw, 0o600); errWrite != nil {
		t.Fatalf("write account file: %v", errWrite)
	}

	store := fileauth.NewFileTokenStore()
	store.SetBaseDir(authDir)

	cfg := &config.Config{AuthDir: authDir}
	manager := cliproxyauth.NewManager(store, nil, nil)
	manager.SetConfig(cfg)
	executor := NewClaudeExecutorWithManager(cfg, manager)
	profiles := &atomic.Int32{}
	profileErrs := &sync.Map{}
	// 只替换 HTTP client(生产是 NewClaudeAuthWithProxyURL(cfg, auth.ProxyURL),proxy_url=direct
	// 会直连拨号);请求构造/状态码/解析仍走真实 FetchOAuthProfile,由进程内 handler 应答。
	executor.oauthProfileFetcher = func(ctx context.Context, _ *cliproxyauth.Auth, token string) (*claudeauth.OAuthProfile, error) {
		n := profiles.Add(1)
		if token != accessToken {
			t.Errorf("profile fetch token = %q, want selected credential token", token)
		}
		profile, errFetch := claudeauth.NewClaudeAuthWithHTTPClient(&http.Client{Transport: upstream}).FetchOAuthProfile(ctx, token)
		if errFetch != nil {
			profileErrs.Store(n, errFetch.Error())
		}
		return profile, errFetch
	}
	t.Cleanup(func() {
		profileErrs.Range(func(k, v any) bool {
			t.Logf("profile fetch #%v real FetchOAuthProfile error: %v (isClaudeOAuthScope403=%v)", k, v, isClaudeOAuthScope403(errors.New(v.(string))))
			return true
		})
	})
	manager.RegisterExecutor(executor)

	if errLoad := manager.Load(context.Background()); errLoad != nil {
		t.Fatalf("manager.Load: %v", errLoad)
	}
	loaded := manager.List()
	if len(loaded) != 1 {
		t.Fatalf("loaded auths = %d, want 1", len(loaded))
	}
	authID := loaded[0].ID
	registry.GetGlobalRegistry().RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: farmTestModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })

	return &farmFixture{
		authDir:  authDir,
		filePath: filePath,
		authID:   authID,
		manager:  manager,
		executor: executor,
		upstream: upstream,
		store:    store,
		profiles: profiles,
	}
}

// farmInboundPayload 模拟真实 claude-cli 入站:metadata.user_id 为 JSON 文本字符串,
// 其 device_id 为客户端原始值。
func farmInboundPayload() []byte {
	userID := `{"device_id":"` + farmClientDeviceID + `","account_uuid":"` + farmClientAccountUUID + `","session_id":"` + farmClientSessionID + `"}`
	quoted, _ := json.Marshal(userID)
	return []byte(`{"model":"` + farmTestModel + `","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],"metadata":{"user_id":` + string(quoted) + `}}`)
}

// farmDefaultClientVersion 低于 v8 指纹基线(2.1.321),入站会被判 Confirmed=false。
const farmDefaultClientVersion = "2.1.260"

// farmClientVersions 两档入站客户端:低于基线(cloak 分支)与等于基线(Confirmed=true 原生分支)。
func farmClientVersions() []string {
	return []string{farmDefaultClientVersion, helps.DefaultClaudeVersion(nil)}
}

func farmInboundHeaders(version string) http.Header {
	h := versionedInboundHeaders(version)
	h.Set("X-App", "cli")
	h.Set("Anthropic-Beta", "claude-code-20250219,oauth-2025-04-20")
	h.Set("X-Claude-Code-Session-Id", farmClientSessionID)
	return h
}

func (f *farmFixture) execute(t *testing.T, clientVersion string) error {
	t.Helper()
	payload := farmInboundPayload()
	ctx := helps.WithServingTransportOverrideForTest(context.Background(), f.upstream)
	_, err := f.manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{
		Model:   farmTestModel,
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         farmInboundHeaders(clientVersion),
	})
	return err
}

func (f *farmFixture) readFile(t *testing.T) map[string]any {
	t.Helper()
	raw, errRead := os.ReadFile(f.filePath)
	if errRead != nil {
		t.Fatalf("read account file: %v", errRead)
	}
	out := map[string]any{}
	if errUnmarshal := json.Unmarshal(raw, &out); errUnmarshal != nil {
		t.Fatalf("unmarshal account file: %v", errUnmarshal)
	}
	return out
}

func (f *farmFixture) logHydration(t *testing.T) {
	t.Helper()
	loaded, ok := f.manager.GetByID(f.authID)
	if !ok || loaded == nil {
		t.Fatalf("auth %q not registered", f.authID)
	}
	t.Logf("hydration: Attributes[claude_device_id]=%q (expect container value via ApplyRuntimeFieldsFromMetadata)", loaded.Attributes[cliproxyauth.ClaudeDeviceIDAttributeKey])
	t.Logf("hydration: Metadata[claude_device_ids]=%v Metadata[account_uuid]=%v", loaded.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey], loaded.Metadata["account_uuid"])
	if got := loaded.Attributes[cliproxyauth.ClaudeDeviceIDAttributeKey]; got != farmContainerDeviceID {
		t.Fatalf("fixture invalid: hydrated claude_device_id = %q, want container value (real hydration path broken)", got)
	}
}

// TestFarmDeviceID_OAuthFarmAccountEgress 回归复现:农场 OAuth 号出站 device_id
// 应等于容器 claude_device_id。v8 修复前预期 FAIL(出站为随机池值)。
// 子用例 = /api/oauth/profile 前置(返回合法 profile / 403)× 入站客户端版本两档。
func TestFarmDeviceID_OAuthFarmAccountEgress(t *testing.T) {
	for _, mode := range []string{"ok", "forbidden"} {
		for _, clientVersion := range farmClientVersions() {
			mode, clientVersion := mode, clientVersion
			t.Run("profile_"+mode+"/client_"+clientVersion, func(t *testing.T) {
				runFarmOAuthEgressCase(t, mode, clientVersion)
			})
		}
	}
}

func runFarmOAuthEgressCase(t *testing.T, mode, clientVersion string) {
	t.Helper()
	const token = "sk-ant-oat01-farm-device-id-egress-test-token-not-real"
	f := newFarmFixture(t, token, mode)
	f.logHydration(t)
	// 记录夹具是否被判为真实 CLI;device_id 门控只看 ProfileClaudeCodeCLI(凭据类型),与此无关。
	t.Logf("client=%s DetectClaudeCodeRequest=%+v", clientVersion, helps.DetectClaudeCodeRequest(farmInboundHeaders(clientVersion), farmInboundPayload(), false))

	errExec := f.execute(t, clientVersion)
	bodies := f.upstream.messageBodies()
	t.Logf("profile_mode=%s profile_fetch_calls=%d upstream_hosts=%v upstream_paths=%v execute_err=%v", mode, f.profiles.Load(), f.upstream.allHosts(), f.upstream.allPaths(), errExec)
	if errExec != nil {
		t.Fatalf("Execute returned error (profile mode %s): %v", mode, errExec)
	}
	if len(bodies) != 1 {
		t.Fatalf("captured /v1/messages bodies = %d, want 1", len(bodies))
	}
	raw, deviceID, accountUUID, sessionID := extractFarmOutboundUserID(t, bodies[0])
	class := farmDeviceIDClass(deviceID, farmContainerDeviceID, farmClientDeviceID)
	t.Logf("OUTBOUND metadata.user_id=%s", raw)
	t.Logf("OUTBOUND device_id=%s => %s", deviceID, class)
	t.Logf("OUTBOUND account_uuid=%s session_id=%s", accountUUID, sessionID)

	persisted := f.readFile(t)
	t.Logf("PERSISTED file claude_device_ids=%v account_uuid=%v claude_device_id=%v", persisted[claudeauth.ClaudeDeviceIDsMetadataKey], persisted["account_uuid"], persisted["claude_device_id"])
	if pool := claudeauth.NormalizeDeviceIDPool(persisted[claudeauth.ClaudeDeviceIDsMetadataKey]); len(pool) == 1 {
		t.Logf("PERSISTED pool[0]==outbound device_id: %v; pool[0]==container: %v", pool[0] == deviceID, pool[0] == farmContainerDeviceID)
	}

	// 不变量:serving == 遥测 == 容器 userID。修复前于 v8 预期失败。
	if deviceID != farmContainerDeviceID {
		t.Errorf("REGRESSION: farm OAuth outbound device_id = %q (%s), want container claude_device_id %q (production c6c3d3ab1 invariant serving==telemetry==container userID)", deviceID, class, farmContainerDeviceID)
	}
}

// TestFarmDeviceID_APIKeyControl 对照:非 OAuth (sk-ant-api03-) 令牌、其余同形态。
// 预期走 InjectAccountDeviceIDDoc → SyntheticDeviceID → explicitClaudeDeviceID,
// 即出站 = 容器值,说明 v8 门控只拦 OAuth。
func TestFarmDeviceID_APIKeyControl(t *testing.T) {
	for _, clientVersion := range farmClientVersions() {
		clientVersion := clientVersion
		t.Run("client_"+clientVersion, func(t *testing.T) {
			runFarmAPIKeyControlCase(t, clientVersion)
		})
	}
}

func runFarmAPIKeyControlCase(t *testing.T, clientVersion string) {
	t.Helper()
	const token = "sk-ant-api03-farm-device-id-control-key-not-real"
	f := newFarmFixture(t, token, "ok")
	f.logHydration(t)

	errExec := f.execute(t, clientVersion)
	bodies := f.upstream.messageBodies()
	t.Logf("api-key control client=%s: profile_fetch_calls=%d upstream_hosts=%v upstream_paths=%v execute_err=%v", clientVersion, f.profiles.Load(), f.upstream.allHosts(), f.upstream.allPaths(), errExec)
	if errExec != nil {
		t.Fatalf("Execute returned error: %v", errExec)
	}
	if len(bodies) != 1 {
		t.Fatalf("captured /v1/messages bodies = %d, want 1", len(bodies))
	}
	raw, deviceID, accountUUID, sessionID := extractFarmOutboundUserID(t, bodies[0])
	class := farmDeviceIDClass(deviceID, farmContainerDeviceID, farmClientDeviceID)
	t.Logf("OUTBOUND metadata.user_id=%s", raw)
	t.Logf("OUTBOUND device_id=%s => %s", deviceID, class)
	t.Logf("OUTBOUND account_uuid=%s session_id=%s", accountUUID, sessionID)
	persisted := f.readFile(t)
	t.Logf("PERSISTED file claude_device_ids=%v account_uuid=%v", persisted[claudeauth.ClaudeDeviceIDsMetadataKey], persisted["account_uuid"])
	if f.profiles.Load() != 0 {
		t.Errorf("api-key control triggered %d OAuth profile fetches, want 0", f.profiles.Load())
	}
	if deviceID != farmContainerDeviceID {
		t.Errorf("api-key control outbound device_id = %q (%s), want container claude_device_id %q", deviceID, class, farmContainerDeviceID)
	}
}

// TestFarmDeviceID_OAuthStabilityAndPersistence 连续两次请求:记录 device_id 是否稳定,
// 以及随机池值是否被持久化进账号文件 claude_device_ids(上线后即污染账号文件)。
// 稳定性用 t.Errorf 断言(同号两次不同 = 更严重);是否等于容器值同样按回归断言,
// 修复前于 v8 预期 FAIL。
func TestFarmDeviceID_OAuthStabilityAndPersistence(t *testing.T) {
	const token = "sk-ant-oat01-farm-device-id-stability-test-token-not-real"
	f := newFarmFixture(t, token, "ok")
	f.logHydration(t)

	before := f.readFile(t)
	t.Logf("BEFORE file has claude_device_ids=%v account_uuid=%v", before[claudeauth.ClaudeDeviceIDsMetadataKey] != nil, before["account_uuid"] != nil)

	var deviceIDs []string
	for i := 1; i <= 2; i++ {
		if errExec := f.execute(t, farmDefaultClientVersion); errExec != nil {
			t.Fatalf("Execute #%d returned error: %v", i, errExec)
		}
		bodies := f.upstream.messageBodies()
		if len(bodies) != i {
			t.Fatalf("captured bodies after request #%d = %d, want %d", i, len(bodies), i)
		}
		_, deviceID, accountUUID, _ := extractFarmOutboundUserID(t, bodies[i-1])
		deviceIDs = append(deviceIDs, deviceID)
		t.Logf("request #%d OUTBOUND device_id=%s => %s account_uuid=%s", i, deviceID, farmDeviceIDClass(deviceID, farmContainerDeviceID, farmClientDeviceID), accountUUID)
		afterFile := f.readFile(t)
		t.Logf("request #%d PERSISTED file claude_device_ids=%v account_uuid=%v", i, afterFile[claudeauth.ClaudeDeviceIDsMetadataKey], afterFile["account_uuid"])
	}
	t.Logf("profile_fetch_calls=%d (expect 1: second request should skip prepare once pool+account_uuid are present)", f.profiles.Load())

	live, _ := f.manager.GetByID(f.authID)
	livePool := claudeauth.NormalizeDeviceIDPool(live.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey])
	after := f.readFile(t)
	filePool := claudeauth.NormalizeDeviceIDPool(after[claudeauth.ClaudeDeviceIDsMetadataKey])
	t.Logf("LIVE manager Metadata[claude_device_ids]=%v", livePool)
	t.Logf("FILE claude_device_ids=%v (persisted=%v)", filePool, len(filePool) == 1)
	if len(filePool) == 1 {
		t.Logf("FILE pool[0]==container claude_device_id: %v; FILE pool[0]==outbound: %v", filePool[0] == farmContainerDeviceID, filePool[0] == deviceIDs[0])
	}
	t.Logf("FILE claude_device_id unchanged: %v", after["claude_device_id"] == farmContainerDeviceID)

	// 用磁盘文件重新走一次真实加载,确认重启后出站的仍是同一个持久化池值。
	reloaded, errList := f.store.List(context.Background())
	if errList != nil || len(reloaded) != 1 {
		t.Fatalf("reload via FileTokenStore.List: n=%d err=%v", len(reloaded), errList)
	}
	reloadedPool := claudeauth.NormalizeDeviceIDPool(reloaded[0].Metadata[claudeauth.ClaudeDeviceIDsMetadataKey])
	t.Logf("RELOADED (restart simulation) claude_device_ids=%v Attributes[claude_device_id]=%q", reloadedPool, reloaded[0].Attributes[cliproxyauth.ClaudeDeviceIDAttributeKey])

	if deviceIDs[0] != deviceIDs[1] {
		t.Errorf("device_id unstable across two requests on same account: %q then %q", deviceIDs[0], deviceIDs[1])
	}
	for i, got := range deviceIDs {
		if got != farmContainerDeviceID {
			t.Errorf("REGRESSION: request #%d outbound device_id = %q (%s), want container claude_device_id %q", i+1, got, farmDeviceIDClass(got, farmContainerDeviceID, farmClientDeviceID), farmContainerDeviceID)
		}
	}
	if len(filePool) == 1 && filePool[0] != farmContainerDeviceID {
		t.Errorf("POLLUTION: account file now persists claude_device_ids=[%s] (a random pool value != container claude_device_id); this survives restart and diverges from telemetry userID", filePool[0])
	}

	// 交叉核对:helps.SyntheticDeviceID 在 v8 上仍会返回容器值(说明 helper 正常,只是没被调用)。
	if synthetic := helps.SyntheticDeviceID(f.authDir, live, token); synthetic != farmContainerDeviceID {
		t.Logf("NOTE: helps.SyntheticDeviceID(live auth) = %q (not container value)", synthetic)
	} else {
		t.Logf("NOTE: helps.SyntheticDeviceID(live auth) == container value -> helper intact, the OAuth gate skips its call site")
	}
}
