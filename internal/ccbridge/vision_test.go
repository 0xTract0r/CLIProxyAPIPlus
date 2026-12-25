package ccbridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
	"golang.org/x/crypto/nacl/box"
)

const mainFixtureKey = "cck_privateMainKeySynthetic"
const visionFixtureKey = "private-image-fixture"
const visionFixtureURL = "https://vision.example.org/v1"

func visionFixture(t *testing.T) *Route {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private-config")
	t.Setenv("CPA_CC_CONFIG", path)
	data, _ := json.Marshal(gin.H{"api_key": mainFixtureKey, "caller_scope": session.CallerScope("fixture")})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return New(auth.NewManager(nil, nil, nil))
}

func visionManagement(t *testing.T, r *Route, p any, want int) gjson.Result {
	t.Helper()
	method := "GET"
	if p != nil {
		method = "PATCH"
	}
	body, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, "/v0/management/config/private-routes", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("X-Session-Id", "user-secret")
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), "gin", c))
	r.ManageRoutes(c)
	for _, field := range []string{"API_UPSTREAM_ATTEMPTS", "API_REQUEST", "API_RESPONSE", "DEFERRED_API_REQUEST_BYTES"} {
		if _, logged := c.Get(field); logged {
			t.Fatalf("vision exchange captured in %s", field)
		}
	}
	c.Writer.WriteHeaderNow()
	if w.Code != want {
		t.Fatalf("private routes returned %d, want %d", w.Code, want)
	}
	for _, secret := range []string{mainFixtureKey, visionFixtureKey, session.CallerScope("fixture"), "vision_api_key", "user-secret"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("credential leak")
		}
	}
	return gjson.ParseBytes(w.Body.Bytes())
}

func TestVisionSettingsLifecycle(t *testing.T) {
	r := visionFixture(t)
	current := visionManagement(t, r, nil, 200)
	if current.Get("routes.0.vision_source").String() != "codex" || current.Get("routes.0.vision_mode").String() != "auto" ||
		!current.Get("routes.0.vision_key_set").Exists() || current.Get("vision_sources.#").Int() < 4 {
		t.Fatal("legacy view")
	}
	fields := current.Get("routes.0").Value().(map[string]any)
	delete(fields, "id")
	fields["vision_source"], fields["vision_mode"], fields["vision_model"], fields["vision_base_url"] = customOpenAI, "quick", "vendor/vision-2026", visionFixtureURL
	change := func(key string) gin.H {
		t.Helper()
		revision := current.Get("revision").String()
		p := gin.H{"revision": revision, "id": legacyID, "action": "update", "settings": fields}
		if key != "" {
			pk, err := base64.StdEncoding.DecodeString(current.Get("key_public").String())
			if err != nil || len(pk) != 32 {
				t.Fatal("invalid public key")
			}
			pub, sk, err := box.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			var nonce [24]byte
			if _, err = rand.Read(nonce[:]); err != nil {
				t.Fatal(err)
			}
			label := strings.Join([]string{revision, "update", legacyID, "vision", fields["vision_source"].(string), fields["vision_base_url"].(string), key}, "\n")
			sealed := box.Seal(nil, []byte(label), &nonce, (*[32]byte)(pk), sk)
			p["vision_key_box"] = base64.StdEncoding.EncodeToString(append(append(pub[:], nonce[:]...), sealed...))
		}
		return p
	}
	visionManagement(t, r, change(""), 400)
	visionManagement(t, r, change(mainFixtureKey), 400)
	tampered := change(visionFixtureKey)
	tampered["action"] = "test_vision"
	visionManagement(t, r, tampered, 400)
	current = visionManagement(t, r, change(visionFixtureKey), 200)
	if !current.Get("routes.0.vision_key_set").Bool() {
		t.Fatal("key not bound")
	}
	fields["vision_base_url"] = "https://another.example.org/v1"
	visionManagement(t, r, change(""), 400)
	visionManagement(t, r, change(visionFixtureKey), 400)
	fields["vision_base_url"] = visionFixtureURL
	fields["vision_source"] = customAnthropic
	visionManagement(t, r, change(""), 400)
	fields["vision_base_url"] = "https://127.0.0.1"
	visionManagement(t, r, change(visionFixtureKey), 400)
	for _, k := range []string{"vision_source", "vision_mode", "vision_base_url", "vision_key_set"} {
		delete(fields, k)
	}
	fields["vision_model"] = "off"
	current = visionManagement(t, r, change(""), 200)
	file, err := loadRoutes(r.path)
	if err != nil {
		t.Fatal(err)
	}
	rec := file.Routes[0]
	if rec.VisionSource != customOpenAI || rec.VisionMode != "quick" || rec.VisionKey != visionFixtureKey || rec.Vision != "vendor/vision-2026" ||
		rec.Key != mainFixtureKey || rec.Upstream != upstream || rec.BaseURL != defaultURL || rec.Mode != standardMode {
		t.Fatal("older client or vision update changed unrelated state")
	}
	fields["vision_source"] = codexVision
	current = visionManagement(t, r, change(""), 200)
	if current.Get("routes.0.vision_key_set").Bool() || current.Get("routes.0.vision_model").String() != "off" {
		t.Fatal("disable did not revoke key")
	}
}

func TestCustomVisionProtocols(t *testing.T) {
	for _, source := range []string{customOpenAI, customAnthropic} {
		t.Run(source, func(t *testing.T) {
			rec := routeRecord{Key: mainFixtureKey, VisionKey: visionFixtureKey}
			rec.VisionSource, rec.Vision, rec.VisionBaseURL = source, "vendor/image", visionFixtureURL
			anthropic := source == customAnthropic
			payload, err := visionPayload(anthropic, rec.Vision, visionSample(), "inspect")
			if err != nil {
				t.Fatal(err)
			}
			client := providerClient("")
			status, calls := 200, 0
			client.Transport = sendFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				data, _ := io.ReadAll(req.Body)
				if gjson.GetBytes(data, "messages.#").Int() != 1 || gjson.GetBytes(data, "messages.0.content.#").Int() != 2 || strings.Contains(string(data), mainFixtureKey) {
					t.Fatal("unexpected conversation")
				}
				resp := reply
				if anthropic {
					if req.URL.String() != visionFixtureURL+"/messages" || req.Header.Get("X-Api-Key") != visionFixtureKey || req.Header.Get("Authorization") != "" || gjson.GetBytes(data, "messages.0.content.1.source.media_type").String() != "image/png" {
						t.Fatal("invalid Anthropic request")
					}
					resp = `{"content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn"}`
				} else if req.URL.String() != visionFixtureURL+completions || req.Header.Get("Authorization") != "Bearer "+visionFixtureKey || req.Header.Get("X-Api-Key") != "" || gjson.GetBytes(data, "messages.0.content.1.image_url.url").String() != visionSample() {
					t.Fatal("invalid OpenAI request")
				}
				return &http.Response{Request: req, StatusCode: status, Header: http.Header{"Location": {"https://unexpected.example.org"}}, Body: io.NopCloser(strings.NewReader(resp))}, nil
			})
			raw, err := customVisionRequest(t.Context(), client, rec, payload)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := readVisionText(anthropic, raw); err != nil || got != "OK" {
				t.Fatal("failed to decode vision text")
			}
			truncated := strings.NewReplacer("end_turn", "max_tokens", "stop", "length").Replace(string(raw))
			if _, err = readVisionText(anthropic, []byte(truncated)); err == nil {
				t.Fatal("accepted truncation")
			}
			status = 307
			if _, err = customVisionRequest(t.Context(), client, rec, payload); err != errVision || calls != 2 {
				t.Fatal("redirect allowed")
			}
		})
	}
}

type visionTransport struct {
	t *testing.T
	http.RoundTripper
}

func (v visionTransport) RoundTripperFor(a *auth.Auth) http.RoundTripper {
	if a.ProxyURL != "" || helps.RuntimeTransportProfileCacheKeyForHost("", "api.anthropic.com", a) != "" {
		v.t.Fatal("test must use injected transport")
	}
	return v.RoundTripper
}

func TestManagedVisionRoutes(t *testing.T) {
	r := visionFixture(t)
	const model = "claude-sonnet-4-6"
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name: "fixture", BaseURL: visionFixtureURL, APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: visionFixtureKey}},
		Models: []config.OpenAICompatibilityModel{{Name: model, InputModalities: []string{"image", "text"}}},
	}}}
	cfg.RequestLog = true
	channel := util.OpenAICompatibleProviderKey("fixture")
	// Keep the scheduler eligible. The executors use the injected test
	// transport and never connect to a proxy or an external endpoint.
	schedulerConfig := *cfg
	schedulerConfig.ProxyURL = "http://proxy.example.invalid"
	r.manager.SetConfig(&schedulerConfig)
	r.manager.RegisterExecutor(runtimeexecutor.NewClaudeExecutor(cfg))
	r.manager.RegisterExecutor(runtimeexecutor.NewOpenAICompatExecutor(channel, cfg))
	for _, provider := range []string{"claude", channel} {
		a := &auth.Auth{ID: "vision-fixture-" + provider, Provider: provider, Attributes: map[string]string{"api_key": visionFixtureKey}}
		// Opt the fixture out of the native provider transport, which would
		// otherwise take precedence over the mock round tripper.
		a.Metadata = map[string]any{"account_settings": map[string]any{"transport_profile": map[string]any{"profile_id": "test-transport"}}}
		if provider == channel {
			a.Attributes["compat_name"] = "fixture"
			a.Attributes["base_url"] = visionFixtureURL
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(a.ID, provider, []*registry.ModelInfo{{ID: model, SupportedInputModalities: []string{"image", "text"}}, {ID: "claude-text", SupportedInputModalities: []string{"text"}}})
		t.Cleanup(func() { reg.UnregisterClient(a.ID) })
		if _, err := r.manager.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	current := visionManagement(t, r, nil, 200)
	if current.Get(`vision_sources.#(id=="channel:fixture").models.0`).String() != model || current.Get(`vision_sources.#(id=="claude").models.#`).Int() != 1 {
		t.Fatal("incomplete provider catalog")
	}
	t.Run("changed channel destination", func(t *testing.T) {
		for _, action := range []string{"test_vision", "update"} {
			item := routeRecord{VisionTarget: "https://previous.example.org/v1"}
			item.VisionSource, item.Vision = "channel:fixture", model
			fields := item.routeFields
			f := routeFile{Scope: session.CallerScope("owner")}
			if err := r.prepareVision(&f, &item, routeChange{Action: action, Fields: &fields}); err != errSettings {
				t.Fatalf("%s accepted a different endpoint", action)
			}
		}
	})
	for _, source := range []string{"claude", "channel:fixture"} {
		t.Run(source, func(t *testing.T) {
			calls := 0
			r.manager.SetRoundTripperProvider(visionTransport{t, sendFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if !r.lock.TryLock() {
					t.Fatal("management lock held during dispatch")
				}
				r.lock.Unlock()
				body, _ := io.ReadAll(req.Body)
				if strings.Contains(string(body), mainFixtureKey) || strings.Contains(string(body), "user-secret") || req.Header.Get("X-Session-Id") != "" || gjson.GetBytes(body, "messages.#").Int() != 1 || gjson.GetBytes(body, "tools").Exists() {
					t.Fatal("conversation leaked")
				}
				response := `{"choices":[{"finish_reason":"stop","message":{"content":"red, blue"}}]}`
				if source == "claude" {
					if req.URL.Host != "api.anthropic.com" || req.URL.Path != "/v1/messages" || gjson.GetBytes(body, "messages.0.content.1.source.data").String() != strings.TrimPrefix(visionSample(), "data:image/png;base64,") {
						t.Error("wrong Claude destination or image")
					}
					response = `{"role":"assistant","content":[{"type":"text","text":"red, blue"}],"stop_reason":"end_turn"}`
				} else if req.URL.String() != visionFixtureURL+completions || req.Header.Get("Authorization") != "Bearer "+visionFixtureKey || gjson.GetBytes(body, "messages.0.content.1.image_url.url").String() != visionSample() {
					t.Error("wrong channel or image")
				}
				return &http.Response{Request: req, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
			})})
			p := gin.H{"revision": current.Get("revision").String(), "id": legacyID, "action": "test_vision", "settings": gin.H{"vision_source": source, "vision_model": model, "vision_mode": "auto"}}
			result := visionManagement(t, r, p, 200)
			if calls != 1 || result.Get("model").String() != model || result.Get("text").String() != "red, blue" || !result.Get("elapsed_ms").Exists() {
				t.Fatal("wrong test result")
			}
			if visionManagement(t, r, nil, 200).Get("revision").String() != current.Get("revision").String() {
				t.Fatal("test mutated config")
			}
		})
	}
}

func TestVisionPrecisionAndHistory(t *testing.T) {
	b := desktopFixture(t, func([]byte) string { t.Fatal("unexpected chat"); return "" })
	calls, details := 0, 0
	b.vision = func(_ context.Context, _ string, prompt string) (string, error) {
		calls++
		if strings.Contains(prompt, "bounding boxes") {
			details++
			return "coordinates", nil
		}
		if strings.Contains(prompt, "compact notes") {
			return "[NEED_DETAIL]", nil
		}
		return "", errVision
	}
	run := func(text string) {
		t.Helper()
		root, err := decodeRoot([]byte(toolReplayFixture(t, 1, 1, 1)), Alias)
		if err != nil {
			t.Fatal(err)
		}
		items := root["input"].([]any)
		root["input"] = append([]any{map[string]any{"role": "user", "content": text}}, items...)
		if err = b.sanitize(t.Context(), root, "history", false); err != nil {
			t.Fatal(err)
		}
	}
	run("操作已全部完成了吗")
	run("操作已全部完成了吗")
	if calls != 2 || details != 1 {
		t.Fatal("expected a single upgrade, old screenshots must not be re-read")
	}
	b.visionTarget = "new-target"
	run("点击精确坐标")
	if calls != 3 || details != 2 {
		t.Fatal("missed targeted precision request or reused another provider")
	}
	b.visionMode = "detail"
	run("操作已全部完成了吗")
	if calls != 4 || details != 3 {
		t.Fatal("manual detail ignored")
	}
	b.visionMode = "quick"
	b.vision = func(_ context.Context, _ string, prompt string) (string, error) {
		if !strings.Contains(prompt, "compact notes") {
			t.Error("manual quick mode ignored")
		}
		calls++
		return "state", nil
	}
	run("点击精确坐标")
	if calls != 5 {
		t.Fatal("quality mode reused another cache entry")
	}
}

func TestManagedVisionChannelWithoutCatalog(t *testing.T) {
	r := visionFixture(t)
	const model = "deepseek-v4.1-flash-abliterated-fast"
	const source = "channel:unlid-ai"
	channel := util.OpenAICompatibleProviderKey("unlid-ai")
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name: "unlid-ai", BaseURL: visionFixtureURL, APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: visionFixtureKey}},
	}}}
	r.manager.SetConfig(cfg)
	r.manager.RegisterExecutor(runtimeexecutor.NewOpenAICompatExecutor(channel, cfg))
	a := &auth.Auth{ID: "unlisted-vision-fixture", Provider: channel, Attributes: map[string]string{
		"compat_name": "unlid-ai", "provider_key": channel, "api_key": visionFixtureKey, "base_url": visionFixtureURL,
	}}
	a.Metadata = map[string]any{"account_settings": map[string]any{"transport_profile": map[string]any{"profile_id": "test-transport"}}}
	if _, err := r.manager.Register(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	current := visionManagement(t, r, nil, 200)
	src := current.Get(`vision_sources.#(id=="channel:unlid-ai")`)
	if !src.Get("manual_model").Bool() || src.Get("models").Raw != "[]" || !src.Get("egress_missing").Bool() || strings.Contains(src.Raw, visionFixtureURL) {
		t.Fatalf("missing safe manual channel %s", src.Raw)
	}
	fields := current.Get("routes.0").Value().(map[string]any)
	delete(fields, "id")
	fields["vision_source"], fields["vision_model"] = source, model
	change := gin.H{"revision": current.Get("revision").String(), "id": legacyID, "action": "test_vision", "settings": fields}
	if got := visionManagement(t, r, change, 502).Get("error").String(); got != "vision_proxy" {
		t.Fatal(got)
	}
	if _, err := r.manager.SelectAuth(t.Context(), channel, model, executor.Options{}); err == nil {
		t.Fatal("private model became globally selectable")
	}
	calls := 0
	r.manager.SetRoundTripperProvider(visionTransport{t, sendFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		body, _ := io.ReadAll(req.Body)
		if req.URL.String() != visionFixtureURL+completions || req.Header.Get("Authorization") != "Bearer "+visionFixtureKey || gjson.GetBytes(body, "model").String() != model || gjson.GetBytes(body, "messages.0.content.1.image_url.url").String() != visionSample() || bytes.Contains(body, []byte(mainFixtureKey)) {
			t.Fatal("unbound image request")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"finish_reason":"stop","message":{"reasoning_content":"ignore","content":"Red, blue"}}]}`))}, nil
	})})
	result := visionManagement(t, r, change, 200)
	if calls != 1 || result.Get("text").String() != "Red, blue" || visionManagement(t, r, nil, 200).Get("revision").String() != current.Get("revision").String() {
		t.Fatal("sample mutated configuration or was not recognized")
	}
	change["action"] = "update"
	saved := visionManagement(t, r, change, 200)
	stored, err := loadRoutes(r.path)
	if err != nil || stored.Routes[0].VisionTarget != visionFixtureURL || stored.Routes[0].VisionKey != "" || saved.Get("routes.0.vision_source").String() != source {
		t.Fatal("key copied or channel not bound")
	}
	restore := stored.Routes[0]
	if _, err := r.bridge(restore, stored.Scope).vision(t.Context(), visionSample(), "describe"); err != nil || calls != 2 {
		t.Fatalf("saved channel: %v calls=%d", err, calls)
	}
	// Adding an allowlist revokes manual entry, even with stale registry data.
	cfg2 := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{cfg.OpenAICompatibility[0]}}
	cfg2.OpenAICompatibility[0].Models = []config.OpenAICompatibilityModel{{Name: "another-model"}}
	r.manager.SetConfig(cfg2)
	if _, err := r.bridge(restore, stored.Scope).vision(t.Context(), visionSample(), "describe"); err == nil || calls != 2 {
		t.Fatal("stale registration sent an image")
	}
}

func TestVisionFailureCategories(t *testing.T) {
	if got := visionRequestFailure(fmt.Errorf("redacted: %w", errDestination)); got != visionFailure("vision_destination") {
		t.Fatal(got)
	}
	for code, want := range map[int]string{401: "vision_auth", 403: "vision_auth", 404: "vision_not_found", 429: "vision_rate_limit", 504: "vision_timeout", 502: "vision_upstream", 400: "vision_rejected"} {
		if got := visionHTTPFailure(code); got != visionFailure(want) {
			t.Fatal(got)
		}
	}
	for _, item := range []struct {
		modalities []string
		allowed    bool
	}{{nil, true}, {[]string{"text"}, false}, {[]string{"text", "image"}, true}} {
		if got := visionImageModel(&registry.ModelInfo{ID: "vision-fixture", SupportedInputModalities: item.modalities}, false); got != item.allowed {
			t.Fatal("unexpected modality filter")
		}
	}
	if visionImageModel(&registry.ModelInfo{ID: "draw", Type: registry.OpenAIImageModelType}, false) {
		t.Fatal("image generation endpoint allowed")
	}
}

func TestPrivateVisionProxyAndUndeclaredModel(t *testing.T) {
	r := visionFixture(t)
	const model = "unverified-model"
	const source = "channel:example"
	channel := util.OpenAICompatibleProviderKey("example")
	seen := make(chan string, 8)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodConnect || req.Header.Get("Authorization") != "" {
			t.Error("unexpected proxy request")
		}
		seen <- req.Host
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name: "example", BaseURL: visionFixtureURL, APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: visionFixtureKey, ProxyURL: proxy.URL}, {APIKey: "missing-proxy-fixture"}},
		Models: []config.OpenAICompatibilityModel{{Name: model}, {Name: "text-only", InputModalities: []string{"text"}}},
	}}}
	r.manager.SetConfig(cfg)
	r.manager.RegisterExecutor(runtimeexecutor.NewOpenAICompatExecutor(channel, cfg))
	a := &auth.Auth{ID: "vision-proxy-fixture", Provider: channel, ProxyURL: proxy.URL, Attributes: map[string]string{
		"compat_name": "example", "provider_key": channel, "api_key": visionFixtureKey, "base_url": visionFixtureURL,
	}}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(a.ID, channel, []*registry.ModelInfo{{ID: model}, {ID: "text-only", SupportedInputModalities: []string{"text"}}})
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	if _, err := r.manager.Register(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	// A higher-priority credential with no proxy must not shadow the usable one.
	bad := a.Clone()
	bad.ID = "vision-without-proxy"
	bad.ProxyURL = ""
	bad.Attributes["api_key"] = "missing-proxy-fixture"
	bad.Attributes["priority"] = "100"
	reg.RegisterClient(bad.ID, channel, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(bad.ID) })
	if _, err := r.manager.Register(t.Context(), bad); err != nil {
		t.Fatal(err)
	}
	current := visionManagement(t, r, nil, 200)
	src := current.Get(`vision_sources.#(id=="channel:example")`)
	if src.Get("manual_model").Bool() || src.Get("models.#").Int() != 1 || src.Get("unverified_models.0").String() != model {
		t.Fatal("missing model capability status")
	}
	fields := gin.H{"vision_source": source, "vision_model": "text-only", "vision_mode": "auto"}
	p := gin.H{"revision": current.Get("revision").String(), "id": legacyID, "action": "test_vision", "settings": fields}
	visionManagement(t, r, p, 400)
	fields["vision_model"] = "not-listed"
	visionManagement(t, r, p, 400)
	if len(seen) != 0 {
		t.Fatal("unknown or text-only model reached proxy")
	}
	fields["vision_model"] = model
	res := visionManagement(t, r, p, 502)
	if res.Get("error").String() != "vision_connection" || len(seen) != 1 || <-seen != "vision.example.org:443" {
		t.Fatalf("expected one channel proxy connection, got %s", res.Raw)
	}
}
