package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	neturl "net/url"
	"runtime"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const (
	codexUserAgent             = "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)"
	codexOriginator            = "codex-tui"
	codexDefaultImageToolModel = "gpt-image-2"
	codexResponsesLiteHeader   = "X-OpenAI-Internal-Codex-Responses-Lite"
)

var dataTag = []byte("data:")

func translateCodexRequestPair(from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool, preserveEmptyThinkingBlocks ...bool) ([]byte, []byte) {
	original, body, _, _ := translateCodexRequestPairWithUpdateIntent(from, to, model, originalPayload, payload, stream, preserveEmptyThinkingBlocks...)
	return original, body
}

func translateCodexRequestPairWithUpdateIntent(from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool, preserveEmptyThinkingBlocks ...bool) ([]byte, []byte, bool, error) {
	return translateCodexRequestPairWithUpdateIntentContext(context.Background(), from, to, model, originalPayload, payload, stream, preserveEmptyThinkingBlocks...)
}

func translateCodexRequestPairWithUpdateIntentContext(ctx context.Context, from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool, preserveEmptyThinkingBlocks ...bool) ([]byte, []byte, bool, error) {
	isCompat := len(preserveEmptyThinkingBlocks) > 0 && preserveEmptyThinkingBlocks[0]
	if ctx == nil {
		ctx = context.Background()
	}
	translate := func(raw []byte) ([]byte, bool, error) {
		if isCompat && from == sdktranslator.FormatClaude && to == sdktranslator.FormatCodex {
			body, err := helps.TranslateRequestReturningError(ctx, nil, nil, from, to, model, raw, stream, true)
			return body, false, err
		}
		translated := sdktranslator.TranslateRequestEnvelope(ctx, from, to, sdktranslator.RequestEnvelope{Format: from, Model: model, Stream: stream, Body: raw})
		body := translated.Body
		// OpenAI translators omit ultrafast. Preserve the explicit request before the
		// payload filters run; only the final account policy (applyCodexServiceTierPolicy)
		// can authorize it, and it downgrades an ineligible account back to default.
		if translated.Err == nil && to == sdktranslator.FormatCodex &&
			(from == sdktranslator.FormatOpenAIResponse || from == sdktranslator.FormatOpenAI) &&
			ojson.GetBytesNoCopy(raw, "service_tier").String() == "ultrafast" {
			body = helps.SetStringIfDifferent(body, "service_tier", "ultrafast")
		}
		return body, translated.ConfigurationUpdatesChanged, translated.Err
	}
	if bytes.Equal(originalPayload, payload) {
		body, changed, err := translate(payload)
		return body, body, changed, err
	}
	originalTranslated, _, _ := translate(originalPayload)
	body, changed, err := translate(payload)
	return originalTranslated, body, changed, err
}

// codexMinOutputTokens is the smallest integer max_output_tokens value the ChatGPT
// Codex backend accepts; smaller integers are rejected with invalid_request_error.
const codexMinOutputTokens = 16

// shouldPreserveFullCodexOpenAIInclude reports whether the target Codex upstream
// is a non-ChatGPT OpenAI Responses API endpoint (SIWC or custom codex-api-key)
// that should preserve the full official OpenAI ResponseIncludable set in
// addition to Codex's opt-in output.encrypted_content.
func shouldPreserveFullCodexOpenAIInclude(ctx context.Context, auth *cliproxyauth.Auth, baseURL string, headers http.Header) bool {
	if !codexUseSIWCForRequest(ctx, auth, headers) && !codexAuthUsesAPIKey(auth) {
		return false
	}
	return !helps.IsChatGPTCodexBackendBaseURL(baseURL)
}

// normalizeCodexOutputBudgetDoc raises small positive integer output budgets to the
// Codex minimum. It judges the translated payload (max_output_tokens) rather than the
// client payload so every source format and budget field (max_tokens,
// max_completion_tokens, generation_config, ...) is covered uniformly. Budgets that
// are missing, non-numeric, non-integral, or <= 0 are left untouched for the upstream
// to reject. This runs before user payload rules so overrides and filters stay final.
func normalizeCodexOutputBudgetDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	translated := doc.Get("max_output_tokens")
	if translated.Type != ojson.Number {
		return
	}
	tokens, errFloat := strconv.ParseFloat(translated.Raw, 64)
	if errFloat != nil || tokens < 1 || tokens >= codexMinOutputTokens || tokens != math.Trunc(tokens) {
		return
	}
	_ = doc.Set("max_output_tokens", codexMinOutputTokens)
}

// PrepareRequest injects Codex credentials into the outgoing HTTP request.
func (e *CodexExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	apiKey, _ := codexCredsForRequest(req.Context(), auth, req.Header)
	if codexUseSIWCForRequest(req.Context(), auth, req.Header) && req.URL != nil && req.URL.Scheme == "https" &&
		req.URL.Host == "chatgpt.com" && req.URL.Path == "/backend-api/codex/alpha/search" {
		// ChatGPT Alpha Search requires the original OAuth partition, not SIWC.
		apiKey, _ = auth.Metadata["access_token"].(string)
		if strings.TrimSpace(apiKey) == "" {
			return statusErr{code: http.StatusUnauthorized, msg: "codex executor: original OAuth access_token is required for ChatGPT Alpha Search"}
		}
	} else if errSIWC := ensureCodexSIWCCredentialsForRequest(req.Context(), auth, apiKey, req.Header); errSIWC != nil {
		return errSIWC
	}
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	} else {
		req.Header.Del("Authorization")
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	alignCodexContentEncoding(req)
	return nil
}

// HttpRequest injects Codex credentials into the request and executes it.
func (e *CodexExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("codex executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

// ManagedIdentityHeaders returns the account's serving-managed codex client
// identity headers (User-Agent, Originator, profile-specific client headers)
// for a sessionless management request aimed at target. It reuses the serving
// header builder (applyCodexHeaders) on a clean probe request without an
// inbound gin context, so the per-account client profile / version high-water
// decides the identity and caller-supplied headers cannot override it. Business
// and per-conversation headers are stripped: the caller owns them. Returns nil
// when no identity can be derived.
func (e *CodexExecutor) ManagedIdentityHeaders(target *url.URL, auth *cliproxyauth.Auth) http.Header {
	if e == nil || target == nil || auth == nil {
		return nil
	}
	probe, errProbe := http.NewRequestWithContext(context.Background(), http.MethodGet, target.String(), nil)
	if errProbe != nil {
		return nil
	}
	applyCodexHeaders(probe, auth, "", false, e.cfg)
	return helps.ManagementIdentityHeaders(probe.Header)
}

type codexIdentityConfuseState struct {
	// enabled 表示 identity-confuse 开关分支生效（受 codexIdentityConfuseEnabled
	// 门控），仅驱动 prompt_cache_key / window_id 这两个字段的混淆。
	enabled bool
	// identityNormalize 表示真机身份字段（installation_id / turn_id /
	// session_id / thread_id）的无条件归一生效。它与 enabled 解耦：只要 authID
	// 有效就为 true，无论 identity-confuse 开关如何，都对这 4 个字段做归一，
	// 避免生产关掉 identity-confuse 时裸泄漏真机指纹（anticorr 方案A）。
	identityNormalize      bool
	authID                 string
	originalPromptCacheKey string
	promptCacheKey         string
	// installationID 是本请求派生出的混淆 installation_id（与 body
	// client_metadata.x-codex-installation-id 同一个派生值）。turn-metadata
	// header/body 副本里的 installation_id 都用它改写，保证处处一致、且不泄漏真机值。
	installationID string
	turnIDs        []codexIdentityReplacement
}

type codexIdentityReplacement struct {
	original string
	confused string
}

func (e *CodexExecutor) cacheHelper(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, rawJSON []byte, auth *cliproxyauth.Auth, headerSets ...http.Header) (*http.Request, []byte, error) {
	doc := ojson.NewDoc(rawJSON)
	return e.cacheHelperDoc(ctx, from, url, req, doc, auth, headerSets...)
}

func (e *CodexExecutor) cacheHelperDoc(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, doc *ojson.Doc, auth *cliproxyauth.Auth, headerSets ...http.Header) (*http.Request, []byte, error) {
	var headers http.Header
	if len(headerSets) > 0 {
		headers = headerSets[0]
	}
	var cache helps.CodexCache
	if sourceFormatEqual(from, sdktranslator.FormatClaude) {
		modelName := ""
		if doc != nil {
			modelName = strings.TrimSpace(doc.Get("model").String())
		}
		if modelName == "" {
			modelName = thinking.ParseSuffix(req.Model).ModelName
		}
		cached, ok, errCache := helps.ClaudeCodePromptCache(ctx, modelName, req.Payload, headers)
		if errCache != nil {
			return nil, nil, errCache
		}
		if ok {
			cache = cached
		}
	} else if sourceFormatEqual(from, sdktranslator.FormatOpenAIResponse) {
		promptCacheKey := ojson.GetBytesNoCopy(req.Payload, "prompt_cache_key")
		if promptCacheKey.Exists() {
			cache.ID = strings.Clone(promptCacheKey.String())
		}
	} else if sourceFormatEqual(from, sdktranslator.FormatOpenAI) {
		if promptCacheKey := ojson.GetBytesNoCopy(req.Payload, "prompt_cache_key"); promptCacheKey.Exists() {
			cache.ID = strings.Clone(strings.TrimSpace(promptCacheKey.String()))
		}
		// fork(anticorr item6): do NOT seed prompt_cache_key from the
		// account-independent derived-session UUID (helps.ProviderSessionUUID). It is
		// keyed on downstream request metadata, not on the account, so the same
		// conversation context routed through two accounts would collide on one
		// prompt_cache_key and cross-link them. The per-account apiKey seed below is
		// the only fallback; with neither a client key nor an apiKey present, cache.ID
		// stays empty and no prompt_cache_key / session header is written.
		if cache.ID == "" {
			if apiKey := strings.TrimSpace(helps.APIKeyFromContext(ctx)); apiKey != "" {
				cache.ID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api:codex:prompt-cache:"+apiKey)).String()
			}
		}
	}

	if cache.ID != "" {
		helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", cache.ID)
	}
	helps.SanitizeCodexInputItemIDsDoc(doc)
	helps.FinalizePayloadDoc(ctx, doc)
	var rawJSON []byte
	if doc != nil {
		rawJSON = doc.Bytes()
	}
	if errMarker := helps.ValidateCodexSessionInstructionMarker(rawJSON, from); errMarker != nil {
		return nil, nil, errMarker
	}
	wireBody := rawJSON
	if e.cfg != nil && e.cfg.Codex.UpstreamRequestCompression && auth != nil &&
		!codexAuthUsesAPIKey(auth) && !codexUseSIWCForRequest(ctx, auth, headers) &&
		len(rawJSON) >= e.cfg.Codex.RequestCompressionMinBytes() {
		parsedURL, errParse := neturl.Parse(url)
		if errParse == nil && strings.EqualFold(parsedURL.Hostname(), "chatgpt.com") && strings.HasPrefix(parsedURL.Path, "/backend-api/codex/") {
			encoder, errNewWriter := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
			if errNewWriter == nil {
				compressed := encoder.EncodeAll(rawJSON, nil)
				if errClose := encoder.Close(); errClose != nil {
					log.Errorf("codex executor: close request encoder error: %v", errClose)
				} else if len(compressed) < len(rawJSON) {
					wireBody = compressed
				}
			}
		}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(wireBody))
	if err != nil {
		return nil, nil, err
	}
	if len(wireBody) < len(rawJSON) {
		httpReq.Header.Set("Content-Encoding", "zstd")
	}
	alignCodexContentEncoding(httpReq)
	if httpReq.Header.Get("Accept-Encoding") == "" {
		httpReq.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	}
	if cache.ID != "" {
		// fork(anticorr): 出站 session 头名对齐真实 codex 的 session-id（小写连字符）；
		// http.Header.Set 会规范化成 Session-Id，故用 case-preserved 直写 map key。
		setHeaderCasePreserved(httpReq.Header, "session-id", cache.ID)
	}
	return httpReq, rawJSON, nil
}

func applyCodexIdentityConfuseBody(cfg *config.Config, auth *cliproxyauth.Auth, userPayload []byte, rawJSON []byte) ([]byte, codexIdentityConfuseState) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" || len(rawJSON) == 0 {
		return rawJSON, codexIdentityConfuseState{}
	}

	// identityNormalize 永远生效（与 identity-confuse 开关解耦）：只要 authID 有效，
	// 就对真机身份字段做无条件归一。enabled 仅在 identity-confuse 门控通过时为 true，
	// 额外驱动 prompt_cache_key / window_id 的混淆。
	state := codexIdentityConfuseState{
		identityNormalize: true,
		enabled:           codexIdentityConfuseEnabled(cfg),
		authID:            strings.TrimSpace(auth.ID),
	}

	// prompt_cache_key（受 identity-confuse 门控，保持开关语义）。
	if state.enabled {
		if promptCacheKey := strings.TrimSpace(ojson.GetBytesNoCopy(userPayload, "prompt_cache_key").String()); promptCacheKey != "" {
			state.originalPromptCacheKey = promptCacheKey
			state.promptCacheKey = codexIdentityConfuseUUID(auth.ID, "prompt-cache", promptCacheKey)
			rawJSON = helps.SetStringIfDifferent(rawJSON, "prompt_cache_key", state.promptCacheKey)
		}
	}

	// fork(anticorr 方案A): installation_id 真机身份字段无条件归一（与开关解耦）。
	// fork(anticorr A-3): installation_id 缺省每账号稳定派生兜底。
	// 旧逻辑仅当 body 已带 x-codex-installation-id 时才改写；客户端没传则字段缺失/空，
	// 出站缺这个字段（与真实 codex 客户端不一致，且无法做到每账号稳定）。现在缺失/空时
	// 用固定种子 "default" 按 auth.ID 派生兜底注入，保证同账号跨请求稳定、跨账号不同；
	// 客户端有传时仍按原值派生，行为不变。
	if installationID := strings.TrimSpace(ojson.GetBytesNoCopy(userPayload, "client_metadata.x-codex-installation-id").String()); installationID != "" {
		state.installationID = codexIdentityConfuseUUID(auth.ID, "installation", installationID)
	} else {
		state.installationID = codexIdentityConfuseUUID(auth.ID, "installation", "default")
	}
	rawJSON, _ = ojson.SetBytes(rawJSON, "client_metadata.x-codex-installation-id", state.installationID)

	// turn-metadata（body client_metadata 副本）：installation_id / turn_id /
	// session_id / thread_id 无条件归一；prompt_cache_key / window_id 仅在门控开时。
	if turnMetadata := strings.TrimSpace(ojson.GetBytesNoCopy(rawJSON, "client_metadata.x-codex-turn-metadata").String()); turnMetadata != "" {
		rawJSON, _ = ojson.SetBytes(rawJSON, "client_metadata.x-codex-turn-metadata", applyCodexTurnMetadataIdentityConfuse(turnMetadata, &state))
	}

	// window_id（受 identity-confuse 门控，保持开关语义）。
	if state.enabled && state.promptCacheKey != "" {
		if windowID := strings.TrimSpace(ojson.GetBytesNoCopy(rawJSON, "client_metadata.x-codex-window-id").String()); windowID != "" {
			rawJSON, _ = ojson.SetBytes(rawJSON, "client_metadata.x-codex-window-id", state.promptCacheKey+":0")
		}
	}
	return rawJSON, state
}

// alignCodexContentEncoding inspects a replay copy without consuming the live request body.
func alignCodexContentEncoding(req *http.Request) {
	if req == nil || req.GetBody == nil {
		return
	}
	body, errGetBody := req.GetBody()
	if errGetBody != nil || body == nil {
		return
	}
	defer func() {
		if errClose := body.Close(); errClose != nil {
			log.Errorf("codex executor: close request body copy error: %v", errClose)
		}
	}()
	prefix, errRead := io.ReadAll(io.LimitReader(body, 512))
	if errRead != nil {
		return
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	plain := bytes.TrimSpace(prefix)
	jsonPlaintext := len(plain) > 0 && (plain[0] == '{' || plain[0] == '[')
	multipartPlaintext := strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type"))), "multipart/") && bytes.HasPrefix(plain, []byte("--"))
	if jsonPlaintext || multipartPlaintext {
		req.Header.Del("Content-Encoding")
		return
	}
	encodingCount := 0
	for _, value := range req.Header.Values("Content-Encoding") {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token != "" && !strings.EqualFold(token, "identity") {
				encodingCount++
			}
		}
	}
	// Magic identifies only the outermost layer, so trust declared encoding chains.
	if encodingCount > 1 {
		return
	}
	switch {
	case bytes.HasPrefix(prefix, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		req.Header.Set("Content-Encoding", "zstd")
	case bytes.HasPrefix(prefix, []byte{0x1f, 0x8b}):
		req.Header.Set("Content-Encoding", "gzip")
	default:
		// Our zstd encoder always emits its magic; preserve opaque non-zstd encodings.
		var remaining []string
		removedZstd := false
		for _, value := range req.Header.Values("Content-Encoding") {
			for _, token := range strings.Split(value, ",") {
				token = strings.TrimSpace(token)
				if strings.EqualFold(token, "zstd") {
					removedZstd = true
				} else if token != "" {
					remaining = append(remaining, token)
				}
			}
		}
		if removedZstd {
			req.Header.Del("Content-Encoding")
			if len(remaining) > 0 {
				req.Header.Set("Content-Encoding", strings.Join(remaining, ", "))
			}
		}
	}
}

// MERGE-REVIEW: fork identity-confuse header helper. Signature reconstructed from
// call sites (applyCodexIdentityConfuseHeaders(httpReq.Header, &identityState)) because
// the merge diff3 interleaved it with alignCodexContentEncoding and dropped the func header.
// Verify against the fork source (0xTract0r a8ac0c20) before prod.
func applyCodexIdentityConfuseHeaders(headers http.Header, state *codexIdentityConfuseState) {
	if state == nil {
		return
	}

	// header X-Codex-Turn-Metadata 里的真机身份字段无条件归一（与开关解耦）；
	// 内部 applyCodexTurnMetadataIdentityConfuse 会按 identityNormalize / enabled
	// 分别处理身份字段与 prompt_cache_key / window_id。
	if state.identityNormalize && strings.TrimSpace(state.authID) != "" {
		if rawTurnMetadata := strings.TrimSpace(headers.Get("X-Codex-Turn-Metadata")); rawTurnMetadata != "" {
			headers.Set("X-Codex-Turn-Metadata", applyCodexTurnMetadataIdentityConfuse(rawTurnMetadata, state))
		}
	}
	if !state.enabled || state.promptCacheKey == "" {
		return
	}

	// fork(anticorr): 出站头名对齐真实 codex —— session-id / thread-id 均为
	// 小写连字符（旧实现是 Session_id 下划线 + Thread-Id 大写）。Header.Set 会
	// 规范化成 Session-Id / Thread-Id，故对这两个头用 case-preserved 直写 map key。
	setCodexOutboundLowerSessionHeader(headers, state.promptCacheKey)
	if headerValueCaseInsensitive(headers, "Conversation_id") != "" {
		setHeaderCasePreserved(headers, "Conversation_id", state.promptCacheKey)
	}
	headers.Set("X-Client-Request-Id", state.promptCacheKey)
	setHeaderCasePreserved(headers, "thread-id", state.promptCacheKey)
	headers.Set("X-Codex-Window-Id", state.promptCacheKey+":0")
}

// setCodexOutboundLowerSessionHeader forces the codex session header onto the
// real-codex lowercase-hyphen "session-id" form, deleting any Session_id /
// Session-Id case variants first (http.Header.Set would canonicalize to Session-Id).
// This is the fork anti-corr equivalent of the codex-websocket setCodexLowerSessionHeader,
// defined locally so this executor family does not depend on the WS executor file.
func setCodexOutboundLowerSessionHeader(headers http.Header, value string) {
	if headers == nil {
		return
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	for existingKey := range headers {
		if codexSessionHeaderKey(existingKey) {
			delete(headers, existingKey)
		}
	}
	headers["session-id"] = []string{value}
}

// ensureCodexOutboundLowerSessionHeader injects a lowercase-hyphen "session-id"
// when the outbound request carries no session header variant yet (source-first,
// else fallback), and collapses any existing variant onto "session-id" without
// changing its value. Fork anti-corr equivalent of the WS ensureCodexLowerSessionHeader.
func ensureCodexOutboundLowerSessionHeader(target http.Header, source http.Header, fallbackValue string) {
	if target == nil {
		return
	}
	if existing := strings.TrimSpace(codexSessionHeaderValue(target)); existing != "" {
		setCodexOutboundLowerSessionHeader(target, existing)
		return
	}
	value := ""
	if source != nil {
		value = strings.TrimSpace(codexSessionHeaderValue(source))
	}
	if value == "" {
		value = strings.TrimSpace(fallbackValue)
	}
	if value != "" {
		setCodexOutboundLowerSessionHeader(target, value)
	}
}

func applyCodexTurnMetadataIdentityConfuse(rawTurnMetadata string, state *codexIdentityConfuseState) string {
	updatedTurnMetadata := rawTurnMetadata
	if state == nil {
		return updatedTurnMetadata
	}

	// 真机身份字段（installation_id / turn_id / session_id / thread_id）无条件归一，
	// 与 identity-confuse 开关解耦（anticorr 方案A）。只要 identityNormalize 且
	// authID 有效就改写，避免生产关掉 identity-confuse 时这些字段裸泄漏真机指纹。
	if state.identityNormalize && strings.TrimSpace(state.authID) != "" {
		// installation_id 与 client_metadata.x-codex-installation-id 用同一个派生值改写，
		// 避免 turn-metadata（header + body 副本）里残留真机 installation_id 或与
		// client_metadata 那个混淆值发散。
		if state.installationID != "" && ojson.Get(updatedTurnMetadata, "installation_id").Exists() {
			updatedTurnMetadata, _ = ojson.Set(updatedTurnMetadata, "installation_id", state.installationID)
		}
		// turn_id 存在才改写（缺失不注入），并登记到 turnIDs 供上游 SSE 回换真值。
		if turnID := strings.TrimSpace(ojson.Get(rawTurnMetadata, "turn_id").String()); turnID != "" {
			updatedTurnMetadata, _ = ojson.Set(updatedTurnMetadata, "turn_id", state.confuseTurnID(turnID))
		}
		// session_id / thread_id：request 单向、不回显 → 只改写、不回换。存在才改、缺失不注入。
		if sessionID := strings.TrimSpace(ojson.Get(rawTurnMetadata, "session_id").String()); sessionID != "" {
			updatedTurnMetadata, _ = ojson.Set(updatedTurnMetadata, "session_id", codexIdentityConfuseUUID(state.authID, "session", sessionID))
		}
		if threadID := strings.TrimSpace(ojson.Get(rawTurnMetadata, "thread_id").String()); threadID != "" {
			updatedTurnMetadata, _ = ojson.Set(updatedTurnMetadata, "thread_id", codexIdentityConfuseUUID(state.authID, "thread", threadID))
		}
	}

	// prompt_cache_key / window_id 仍受 identity-confuse 门控（保持开关语义）。
	if !state.enabled {
		return updatedTurnMetadata
	}
	if state.promptCacheKey != "" && ojson.Get(rawTurnMetadata, "prompt_cache_key").Exists() {
		updatedTurnMetadata, _ = ojson.Set(updatedTurnMetadata, "prompt_cache_key", state.promptCacheKey)
	} else if state.promptCacheKey != "" && state.originalPromptCacheKey != "" {
		updatedTurnMetadata = strings.ReplaceAll(updatedTurnMetadata, state.originalPromptCacheKey, state.promptCacheKey)
	}
	if state.promptCacheKey != "" && ojson.Get(rawTurnMetadata, "window_id").Exists() {
		updatedTurnMetadata, _ = ojson.Set(updatedTurnMetadata, "window_id", state.promptCacheKey+":0")
	}
	return updatedTurnMetadata
}

func applyCodexIdentityConfuseResponsePayload(payload []byte, state codexIdentityConfuseState) []byte {
	payload = replaceCodexIdentityResponsePayload(payload, state.originalPromptCacheKey, state.promptCacheKey)
	for _, turnID := range state.turnIDs {
		payload = replaceCodexIdentityResponsePayload(payload, turnID.original, turnID.confused)
	}
	return payload
}

func applyCodexIdentityExposeResponsePayload(payload []byte, state codexIdentityConfuseState) []byte {
	payload = replaceCodexIdentityResponsePayload(payload, state.promptCacheKey, state.originalPromptCacheKey)
	for _, turnID := range state.turnIDs {
		payload = replaceCodexIdentityResponsePayload(payload, turnID.confused, turnID.original)
	}
	return payload
}

func (state *codexIdentityConfuseState) confuseTurnID(turnID string) string {
	turnID = strings.TrimSpace(turnID)
	// turn_id 归一与 identity-confuse 开关解耦：identityNormalize 生效即处理（anticorr 方案A）。
	if state == nil || !state.identityNormalize || strings.TrimSpace(state.authID) == "" || turnID == "" {
		return turnID
	}
	for _, replacement := range state.turnIDs {
		if replacement.original == turnID || replacement.confused == turnID {
			return replacement.confused
		}
	}
	// MERGE-REVIEW: confuseTurnID tail reconstructed (diff3 dropped it). Registers the
	// original->confused turn_id mapping in state.turnIDs so the SSE back-translation in
	// applyCodexIdentityConfuseResponsePayload / applyCodexIdentityExposeResponsePayload can
	// restore the real turn_id. Verify against the fork source (0xTract0r a8ac0c20) before prod.
	confused := codexIdentityConfuseUUID(state.authID, "turn", turnID)
	state.turnIDs = append(state.turnIDs, codexIdentityReplacement{original: turnID, confused: confused})
	return confused
}

func replaceCodexIdentityResponsePayload(payload []byte, from string, to string) []byte {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if len(payload) == 0 || from == "" || to == "" || from == to || !bytes.Contains(payload, []byte(from)) {
		return payload
	}
	return bytes.ReplaceAll(payload, []byte(from), []byte(to))
}

func codexIdentityConfuseEnabled(cfg *config.Config) bool {
	if cfg == nil || !cfg.Codex.IdentityConfuse {
		return false
	}
	strategy := strings.ToLower(strings.TrimSpace(cfg.Routing.Strategy))
	return cfg.Routing.SessionAffinity || strategy == "fill-first" || strategy == "fillfirst" || strategy == "ff"
}

func codexIdentityConfuseUUID(authID string, kind string, value string) string {
	name := strings.Join([]string{"cli-proxy-api", "codex", "identity-confuse", kind, strings.TrimSpace(authID), strings.TrimSpace(value)}, ":")
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String()
}

func decodeCodexUpstreamResponse(resp *http.Response) error {
	if resp == nil || resp.Body == nil {
		return nil
	}
	decoded, errDecode := helps.DecodeResponseBody(resp.Body, resp.Header)
	if errDecode != nil {
		return fmt.Errorf("codex executor: decode upstream response: %w", errDecode)
	}
	resp.Body = decoded
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	return nil
}

// doCodexRequest retries a rejected zstd body once without rerunning payload rules.
func doCodexRequest(client *http.Client, req *http.Request, upstreamBody []byte, prepareHeaders func(*http.Request), responseReady func(*http.Response)) (*http.Response, error) {
	alignCodexContentEncoding(req)
	compressed := req.Header.Get("Content-Encoding") == "zstd"
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, errDo
	}
	if responseReady != nil {
		responseReady(resp)
	}
	if errDecode := decodeCodexUpstreamResponse(resp); errDecode != nil {
		return nil, errDecode
	}
	if !compressed || (resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnsupportedMediaType) {
		return resp, nil
	}
	if errClose := resp.Body.Close(); errClose != nil {
		log.Errorf("codex executor: close rejected response body error: %v", errClose)
	}
	plainReq, errNewRequest := http.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), bytes.NewReader(upstreamBody))
	if errNewRequest != nil {
		return nil, errNewRequest
	}
	plainReq.Header = req.Header.Clone()
	plainReq.Header.Del("Content-Encoding")
	prepareHeaders(plainReq)
	alignCodexContentEncoding(plainReq)
	resp, errDo = client.Do(plainReq)
	if errDo != nil {
		return nil, errDo
	}
	if responseReady != nil {
		responseReady(resp)
	}
	if errDecode := decodeCodexUpstreamResponse(resp); errDecode != nil {
		return nil, errDecode
	}
	return resp, nil
}

// applyCodexHeaders 保留非 SIWC 的 A-1 Originator 白名单硬化路径（见下方注释）。
// 现有调用方（ManagedIdentityHeaders 探针、codex image 端点、既有测试）按非 SIWC
// 处理，行为与历史一致。serving 路径（execute/stream/compact）改调
// applyCodexHeadersUseSIWC 并显式传入本请求已算出的 useSIWC。
func applyCodexHeaders(r *http.Request, auth *cliproxyauth.Auth, token string, stream bool, cfg *config.Config, clientHeaders ...http.Header) {
	applyCodexHeadersUseSIWC(r, auth, false, token, stream, cfg, clientHeaders...)
}

// applyCodexHeadersUseSIWC 是 codex serving 出站头入口。
// fork(anticorr C3-SIWC)：SIWC 模式下 body 已按 SIWC 改形，若再带 OAuth
// account_id（Chatgpt-Account-Id）与 managed Originator，就会把 SIWC token 与
// OAuth 身份交叉关联 = 封号面。useSIWC 为真时走 SIWC 早返回（对齐 WS 侧
// applyCodexWebsocketHeaders 的 SIWC 抑制范式），只发 SIWC token / SIWC UA /
// session 头，不写 Chatgpt-Account-Id 与 Originator；为假时保留非 SIWC 的 A-1
// Originator 钉死路径不变（真实 OAuth 账号出站仍带 account_id + 钉死 Originator）。
func applyCodexHeadersUseSIWC(r *http.Request, auth *cliproxyauth.Auth, useSIWC bool, token string, stream bool, cfg *config.Config, clientHeaders ...http.Header) {
	if useSIWC {
		var siwcGinHeaders http.Header
		if len(clientHeaders) > 0 && clientHeaders[0] != nil {
			siwcGinHeaders = clientHeaders[0]
		} else if ginCtx, ok := r.Context().Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
			siwcGinHeaders = ginCtx.Request.Header
		}
		// SIWC 早返回路径设置 Content-Type/Authorization/SIWC UA/session 头并抑制
		// Chatgpt-Account-Id 与 Originator；复用既有 SIWC 分支，避免重复实现。
		applyCodexHeadersWithSIWC(r, auth, true, token, stream, cfg, siwcGinHeaders)
		return
	}

	r.Header.Set("Content-Type", "application/json")
	// fork(security): an empty credential must not egress a stale or empty
	// "Bearer " Authorization. Mirror the SIWC/WS path (applyCodexHeadersWithSIWC):
	// write Bearer only for a non-empty token, otherwise strip any inherited
	// Authorization. The non-empty token path is unchanged.
	if strings.TrimSpace(token) != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	} else {
		r.Header.Del("Authorization")
	}

	var ginHeaders http.Header
	if len(clientHeaders) > 0 && clientHeaders[0] != nil {
		ginHeaders = clientHeaders[0]
	} else if ginCtx, ok := r.Context().Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		ginHeaders = ginCtx.Request.Header
	}

	if ginHeaders.Get("X-Codex-Beta-Features") != "" {
		r.Header.Set("X-Codex-Beta-Features", ginHeaders.Get("X-Codex-Beta-Features"))
	}
	// fork: codex client device-profile / fingerprint 稳定化（反风控）。
	var profile helps.CodexClientProfile
	if auth != nil {
		profile = helps.ResolveCodexClientProfile(auth, ginHeaders, cfg)
	}
	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Turn-Metadata", "")
	// fork(anticorr e696ea47c): forward the client identity turn-state header. Real codex
	// clients send X-Codex-Turn-State alongside X-Codex-Turn-Metadata; the SIWC
	// (applyCodexHeadersWithSIWC) and WebSocket (applyCodexWebsocketHeaders) paths already
	// pass it through, but this plain HTTP entry point lost the line during reintegration,
	// so a managed codex request omitted a header a genuine client includes (a divergence
	// from the real on-wire shape). Restore the passthrough here to keep all three codex
	// header paths consistent.
	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Turn-State", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Client-Request-Id", "")
	// Forward the downstream Responses-Lite routing hint to the upstream request so
	// the HTTP serving path matches the SIWC (applyCodexHeadersWithSIWC) and
	// WebSocket (applyCodexWebsocketHeaders) paths. Real codex clients send this
	// header on the lite route; without it, ValidateCodexHostedImageGenerationDoc
	// (which reads the resolved upstream header) could not see a client-driven lite
	// request and would let a forced hosted image_generation reach the lite route.
	// Account header: attrs applied below (ApplyCustomHeadersFromAttrs) still win, so
	// an operator "header:...-Lite: false" override keeps overriding this hint.
	misc.EnsureHeader(r.Header, ginHeaders, codexResponsesLiteHeader, "")
	// fork(anticorr): 真实 codex 出站没有独立 Version 头，版本只体现在 UA 里。
	// 旧实现会从客户端或 device-profile 注入 Version，是 CPA 独有指纹，删除（含
	// 客户端透传值），不再回写。
	deleteHeaderCaseInsensitive(r.Header, "Version")
	// fork(security 92d96e0b7): an api-key record must never egress the operator
	// CodexHeaderDefaults.UserAgent (a managed/OAuth fingerprint). ResolveCodexClientProfile
	// short-circuits an operator UA override into profile.UserAgent without distinguishing
	// api-key auth (Wave10-D a85168e6d re-added the override short-circuit), so an empty
	// api_key record would otherwise leak the OAuth-default UA — a cross-account tell. Route
	// api-key auth through the else branch instead: codexHeaderDefaults() already guards
	// api-key (returns an empty config UA), so the fallback is DefaultCodexManagedUserAgent()
	// (the hardcoded real codex UA), not the operator config UA. managed-OAuth accounts
	// (codexAuthUsesAPIKey==false) keep their profile.UserAgent high-water unchanged.
	if auth != nil && !codexAuthUsesAPIKey(auth) && strings.TrimSpace(profile.UserAgent) != "" {
		userAgent := strings.TrimSpace(profile.UserAgent)
		r.Header.Set("User-Agent", userAgent)
	} else {
		cfgUserAgent, _ := codexHeaderDefaults(cfg, auth)
		ensureHeaderWithConfigPrecedence(r.Header, ginHeaders, "User-Agent", cfgUserAgent, helps.DefaultCodexManagedUserAgent())
	}
	applyCodexCommunityDesktopHeaders(r.Header, profile)

	if strings.Contains(r.Header.Get("User-Agent"), "Mac OS") {
		// fork(anticorr): 出站 session 头名对齐真实 codex 的 session-id（小写连字符）。
		// 缺失时优先沿用客户端值，否则生成 uuid。已有任意大小写变体则不覆盖。
		ensureCodexOutboundLowerSessionHeader(r.Header, ginHeaders, uuid.NewString())
	}

	if stream {
		r.Header.Set("Accept", "text/event-stream")
	} else {
		r.Header.Set("Accept", "application/json")
	}
	// fork(anticorr): 真实 codex 出站不带 Connection 头（由 Go transport 自行管理
	// keep-alive），旧实现写死 Connection: Keep-Alive 是 CPA 独有指纹，删除。

	// fork(security/anticorr): classify api-key auth via the canonical
	// codexAuthUsesAPIKey (auth.AuthKind()==apikey OR non-empty api_key attribute),
	// matching every sibling codex path (WS applyCodexWebsocketHeaders, SIWC
	// applyCodexHeadersWithSIWC, codexHeaderDefaults). Restores the lost-in-reintegration
	// behavior of commit 92d96e0b7: a base_url-only api-key record (auth_kind=apikey with
	// an empty api_key) must NOT egress OAuth identity (Chatgpt-Account-Id / managed
	// Originator). The prior ad-hoc "Attributes[api_key]!="" " check misclassified such
	// records as managed/OAuth and leaked account identity. Normal api_key and OAuth
	// accounts are unaffected (codexAuthUsesAPIKey agrees with the old check for them).
	isAPIKey := codexAuthUsesAPIKey(auth)
	// fork(anticorr A-1): managed（非 api-key）codex 账号的 Originator 钉死。
	// 旧逻辑无条件第一优先透传客户端 Originator，客户端可任意覆盖出站身份（伪造污染）。
	// 现在对 managed 账号只接受白名单内的 first-party Originator（codex-tui /
	// codex_cli_rs / codex_vscode / codex_exec / "Codex " 前缀），其余一律钉死为
	// profile.Originator（无则 DefaultCodexManagedOriginator），不可被下游覆盖。
	// api-key 账号沿用旧行为（透传客户端 Originator），不在本次加固范围内。
	clientOriginator := strings.TrimSpace(ginHeaders.Get("Originator"))
	if isAPIKey {
		if clientOriginator != "" {
			r.Header.Set("Originator", clientOriginator)
		}
	} else {
		pinnedOriginator := strings.TrimSpace(profile.Originator)
		if pinnedOriginator == "" {
			pinnedOriginator = helps.DefaultCodexManagedOriginator()
		}
		// 只接受白名单内的客户端值；其余覆盖为 managed 钉死值。
		if clientOriginator != "" && helps.IsFirstPartyCodexOriginator(clientOriginator) {
			pinnedOriginator = clientOriginator
		}
		r.Header.Set("Originator", pinnedOriginator)
	}
	if !isAPIKey {
		if auth != nil && auth.Metadata != nil {
			if accountID, ok := auth.Metadata["account_id"].(string); ok {
				r.Header.Set("Chatgpt-Account-Id", accountID)
			}
		}
	}
	managedHeaderSnapshot := captureManagedHeaderSnapshot(r.Header, []string{
		"User-Agent",
		"Version",
		"Originator",
		"X-Codex-Beta-Features",
		"sec-ch-ua",
		"sec-ch-ua-mobile",
		"sec-ch-ua-platform",
		"Accept-Encoding",
		"Accept-Language",
		"sec-fetch-site",
		"sec-fetch-mode",
		"sec-fetch-dest",
	})
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	// 显式传入 ginHeaders：operator 配置的 magic 变量（如 header:X-Claude-Code-Session-Id=$Abc）
	// 需要从入站客户端头解析 $VAR。此处 r 是出站 upstream 请求，其 context 未必携带 gin
	// context，ApplyCustomHeadersFromAttrs 的 ResolveClientHeaders 回退就拿不到客户端头，
	// $VAR 解析不出、自定义头被整条省略。对齐兄弟 SIWC 路径（applyCodexHeadersWithSIWC
	// 在 :1018/:1061 均显式传 ginHeaders）。仅恢复 operator 自定义头的 $VAR 解析，
	// 不改默认 codex 出站指纹。
	util.ApplyCustomHeadersFromAttrs(r, attrs, ginHeaders)
	if cliproxyauth.HasStructuredAccountSettingsMetadata(auth) {
		applyManagedHeaderSnapshot(r.Header, managedHeaderSnapshot)
	}
	// fork(anticorr Wave10-D 要点4)：CLI 画像下兜底剥离 Desktop 专属指纹头。
	// 账号 metadata.headers / header:* 属性里可能残留历史 Desktop bundle 的
	// sec-ch-ua / sec-ch-ua-* （真实 codex-rs CLI 不发这些）。ApplyCustomHeadersFromAttrs
	// 会把这些残留 set 回 r.Header，而 managed snapshot 只恢复 snapshot 内已有的名字
	// （CLI snapshot 不含 sec-ch-ua），无法挡住。这里在 CLI 画像（profile 非 Desktop）下
	// 显式删除，确保出站不带 sec-ch-ua 系列，与 CLI body/TLS 自洽。
	stripCodexDesktopOnlyHeadersForCLIProfile(r.Header, profile)
	// fork(anticorr): 兜底再删一次 Version —— 真实 codex 出站无独立 Version 头。
	// 上面的自定义 header（header:Version 属性）可能在 snapshot 恢复后又写回 Version，
	// 这里最终统一剥离，确保出站任何来源的 Version 都不上线。
	deleteHeaderCaseInsensitive(r.Header, "Version")
}

// stripCodexDesktopOnlyHeadersForCLIProfile 在 CLI 画像下删除 Desktop 专属指纹头。
// 仅当 profile 非 Desktop 家族（即 CLI 画像）时生效；Desktop 画像不受影响，保持兼容。
func stripCodexDesktopOnlyHeadersForCLIProfile(headers http.Header, profile helps.CodexClientProfile) {
	if headers == nil || helps.IsCodexDesktopProfile(profile) {
		return
	}
	for _, name := range []string{
		"sec-ch-ua",
		"sec-ch-ua-mobile",
		"sec-ch-ua-platform",
		"sec-fetch-site",
		"sec-fetch-mode",
		"sec-fetch-dest",
	} {
		headers.Del(name)
	}
}

func applyCodexCommunityDesktopHeaders(headers http.Header, profile helps.CodexClientProfile) {
	if headers == nil {
		return
	}
	for name, value := range map[string]string{
		"sec-ch-ua":          profile.SecCHUA,
		"sec-ch-ua-mobile":   profile.SecCHUAMobile,
		"sec-ch-ua-platform": profile.SecCHUAPlatform,
		"Accept-Encoding":    profile.AcceptEncoding,
		"Accept-Language":    profile.AcceptLanguage,
		"sec-fetch-site":     profile.SecFetchSite,
		"sec-fetch-mode":     profile.SecFetchMode,
		"sec-fetch-dest":     profile.SecFetchDest,
	} {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			headers.Set(name, trimmed)
		}
	}
}

// applyModelHeaderOverrides forces models.json config.override_header onto upstream headers.
func applyModelHeaderOverrides(headers http.Header, modelName string) {
	if headers == nil {
		return
	}
	overrides := registry.ModelOverrideHeaders(modelName)
	if len(overrides) == 0 {
		return
	}
	for key, value := range overrides {
		headers.Set(key, value)
	}
	if strings.Contains(headers.Get("User-Agent"), "Mac OS") && codexSessionHeaderValue(headers) == "" {
		headers.Set("Session_id", uuid.NewString())
	}
}

// applyCodexDirectImageHeaders sets Codex upstream headers for direct /images/* calls.
// Downstream client User-Agent values are not forwarded to reduce Cloudflare 1010 blocks.
func applyCodexDirectImageHeaders(r *http.Request, auth *cliproxyauth.Auth, token string, stream bool, cfg *config.Config, clientHeaders ...http.Header) {
	var ginHeaders http.Header
	if len(clientHeaders) > 0 && clientHeaders[0] != nil {
		ginHeaders = clientHeaders[0].Clone()
		ginHeaders.Del("User-Agent")
	} else if ginCtx, ok := r.Context().Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		ginHeaders = ginCtx.Request.Header.Clone()
		ginHeaders.Del("User-Agent")
	}
	applyCodexHeadersWithSIWC(r, auth, false, token, stream, cfg, ginHeaders)
}

func codexSIWCUserAgent(cfg *config.Config) string {
	agentName := config.DefaultSignInWithChatGPTIdentifier
	if cfg != nil {
		agentName = cfg.Codex.EffectiveSignInWithChatGPTIdentifier()
	}
	return fmt.Sprintf("%s (%s; %s)", agentName, runtime.GOOS, runtime.GOARCH)
}

func applyCodexSIWCRequestBodyRules(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !applyCodexSIWCRequestBodyRulesDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func applyCodexSIWCRequestBodyRulesDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	if doc == nil {
		return false
	}
	changed := helps.SetBoolIfDifferentDoc(doc, "store", false)
	if helps.SetBoolIfDifferentDoc(doc, "stream", true) {
		changed = true
	}
	if stripCodexSIWCUnsupportedFieldsDoc(doc, hasExplicitInstructions, opts...) {
		changed = true
	}
	return changed
}

func applyCodexSIWCWebsocketBodyRules(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !applyCodexSIWCWebsocketBodyRulesDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func applyCodexSIWCWebsocketBodyRulesDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	if doc == nil {
		return false
	}
	changed := helps.SetBoolIfDifferentDoc(doc, "store", false)
	if doc.Delete("stream") == nil {
		changed = true
	}
	if doc.Delete("background") == nil {
		changed = true
	}
	if stripCodexSIWCUnsupportedFieldsDoc(doc, hasExplicitInstructions, opts...) {
		changed = true
	}
	return changed
}

func applyCodexSIWCCompactBodyRules(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !applyCodexSIWCCompactBodyRulesDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func applyCodexSIWCCompactBodyRulesDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	if doc == nil {
		return false
	}
	changed := false
	if doc.Delete("stream") == nil {
		changed = true
	}
	if doc.Delete("store") == nil {
		changed = true
	}
	if stripCodexSIWCUnsupportedFieldsDoc(doc, hasExplicitInstructions, opts...) {
		changed = true
	}
	return changed
}

func stripCodexSIWCUnsupportedFields(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !stripCodexSIWCUnsupportedFieldsDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func stripCodexSIWCUnsupportedFieldsDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	if doc == nil {
		return false
	}
	// SIWC subscriptions reject configuration_update input items, so degrade
	// them to the classic top-level reasoning.effort and accept the cache loss.
	// An explicit model thinking suffix is an operator override: the thinking
	// layer has already resolved it into the top-level effort, so only the
	// unsupported items are removed in that case.
	thinking.CollapseConfigurationUpdatesDoc(doc, len(opts) > 0 && opts[0].KeepTopLevelEffort)
	_ = doc.Delete("prompt_cache_retention")
	_ = doc.Delete("prompt_cache_options")
	_ = doc.Delete("max_completion_tokens")
	_ = doc.Delete("temperature")
	if !hasExplicitInstructions {
		if inst := doc.Get("instructions"); inst.Exists() && strings.TrimSpace(inst.String()) == "" {
			_ = doc.Delete("instructions")
		}
	}
	return true
}

func applyCodexHeadersFromSources(r *http.Request, auth *cliproxyauth.Auth, token string, stream bool, cfg *config.Config, ginHeaders http.Header) {
	applyCodexHeadersWithSIWC(r, auth, codexUseSIWCForRequest(r.Context(), auth, ginHeaders), token, stream, cfg, ginHeaders)
}

func applyCodexHeadersWithSIWC(r *http.Request, auth *cliproxyauth.Auth, useSIWC bool, token string, stream bool, cfg *config.Config, ginHeaders http.Header) {
	r.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(token) != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	} else {
		r.Header.Del("Authorization")
	}

	if useSIWC {
		// serving 路径里 cacheHelperDoc 以大小写保留的小写 "session-id" 写入 session
		// 头，而 http.Header.Get("Session-Id") 只命中规范大小写，故用大小写无关的
		// codexSessionHeaderValue 读取，再统一转成 SIWC 出站的 session_id /
		// X-Client-Request-Id（与真实 SIWC 出站头名对齐）。
		if sessionID := strings.TrimSpace(codexSessionHeaderValue(r.Header)); sessionID != "" {
			deleteHeaderCaseInsensitive(r.Header, "session-id")
			setHeaderCasePreserved(r.Header, "session_id", sessionID)
			r.Header.Set("X-Client-Request-Id", sessionID)
		}
		r.Header.Set("User-Agent", codexSIWCUserAgent(cfg))
		if stream {
			r.Header.Set("Accept", "text/event-stream")
		} else {
			r.Header.Set("Accept", "application/json")
		}
		r.Header.Set("Connection", "Keep-Alive")
		var attrs map[string]string
		if auth != nil {
			attrs = auth.Attributes
		}
		util.ApplyCustomHeadersFromAttrs(r, attrs, ginHeaders)
		return
	}

	if ginHeaders != nil && ginHeaders.Get("X-Codex-Beta-Features") != "" {
		r.Header.Set("X-Codex-Beta-Features", ginHeaders.Get("X-Codex-Beta-Features"))
	}
	misc.EnsureHeader(r.Header, ginHeaders, "Version", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Turn-Metadata", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Turn-State", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Client-Request-Id", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Window-Id", "")
	misc.EnsureHeader(r.Header, ginHeaders, "Thread-Id", "")
	misc.EnsureHeader(r.Header, ginHeaders, "Session-Id", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Openai-Internal-Codex-Responses-Lite", "")

	cfgUserAgent, _ := codexHeaderDefaults(cfg, auth)
	ensureHeaderWithConfigPrecedence(r.Header, ginHeaders, "User-Agent", cfgUserAgent, codexUserAgent)

	if stream {
		r.Header.Set("Accept", "text/event-stream")
	} else {
		r.Header.Set("Accept", "application/json")
	}
	r.Header.Set("Connection", "Keep-Alive")

	isAPIKey := codexAuthUsesAPIKey(auth)
	if originator := strings.TrimSpace(ginHeaders.Get("Originator")); originator != "" {
		r.Header.Set("Originator", originator)
	} else if !isAPIKey {
		r.Header.Set("Originator", codexOriginator)
	}
	if !isAPIKey {
		if auth != nil && auth.Metadata != nil {
			if accountID, ok := auth.Metadata["account_id"].(string); ok {
				r.Header.Set("Chatgpt-Account-Id", accountID)
			}
		}
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(r, attrs, ginHeaders)
	applyCodexCloakingHeaders(r.Header, cfg, auth)
}

const codexRoutingHintHeader = "X-Codex-Routing-Hint"

// applyCodexRoutingHint sends the routing hint native Codex attaches to every
// ChatGPT-backend Responses request: "model=<slug>" plus ";tier=<service_tier>"
// when the body requests a tier (openai/codex rust-v0.155.0,
// codex-rs/core/src/client.rs build_routing_hint_header). Without it, a
// translated request carries service_tier=priority only in the body. Whether
// the backend needs the header to grant priority is undocumented.
//
// The model is the resolved model written to the upstream body, while the tier
// is read from the final body so payload rules cannot make the hint stale. A
// hint forwarded by a native client names its original model and is replaced.
// Operator configuration keeps precedence: when an auth "header:" rule for the
// hint resolves to a value (static, or a "$Header" reference the request
// carries), that value is sent, and callers apply models.json override_header
// afterwards. A rule that resolves to nothing falls back to the derived hint.
// API-key requests are not touched, matching native Codex, which sends no hint
// to API-key providers.
func applyCodexRoutingHint(ctx context.Context, headers http.Header, auth *cliproxyauth.Auth, baseModel string, upstreamBody []byte, clientHeaders http.Header) {
	if codexAuthUsesAPIKey(auth) || codexUseSIWCForRequest(ctx, auth, clientHeaders) {
		return
	}
	deleteHeaderCaseInsensitive(headers, codexRoutingHintHeader)
	if operatorHint := codexOperatorHeaderValue(ctx, auth, clientHeaders, codexRoutingHintHeader); operatorHint != "" {
		headers.Set(codexRoutingHintHeader, operatorHint)
		return
	}
	model := strings.TrimSpace(baseModel)
	if model == "" {
		return
	}
	hint := "model=" + model
	if tier := ojson.GetBytesNoCopy(upstreamBody, "service_tier"); tier.Type == ojson.String {
		if value := strings.TrimSpace(tier.String()); value != "" {
			hint += ";tier=" + value
		}
	}
	headers.Set(codexRoutingHintHeader, hint)
}

// codexOperatorHeaderValue returns the value the auth's "header:" rules
// resolve to for name, using the same resolver that applied them to the
// request, so dynamic references that resolve to nothing report "".
func codexOperatorHeaderValue(ctx context.Context, auth *cliproxyauth.Auth, clientHeaders http.Header, name string) string {
	if auth == nil || len(auth.Attributes) == 0 {
		return ""
	}
	resolved := (&http.Request{Header: http.Header{}}).WithContext(ctx)
	util.ApplyCustomHeadersFromAttrs(resolved, auth.Attributes, clientHeaders)
	return strings.TrimSpace(resolved.Header.Get(name))
}

func isCodexCloakingDisabled(cfg *config.Config, auth *cliproxyauth.Auth) bool {
	if auth != nil && auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		cfg = cfg.ForAPIKey()
	}
	if auth != nil && len(auth.Attributes) > 0 {
		if val, ok := auth.Attributes[cliproxyauth.AttributeCodexDisableCloaking]; ok {
			if parsed, errParse := strconv.ParseBool(strings.TrimSpace(val)); errParse == nil {
				return parsed
			}
		}
	}
	if entry := resolveCodexKeyConfig(cfg, auth); entry != nil && entry.DisableCodexCloaking != nil {
		return *entry.DisableCodexCloaking
	}
	if cfg != nil && cfg.Codex.DisableCodexCloaking {
		return true
	}
	return false
}

func applyCodexCloakingHeaders(headers http.Header, cfg *config.Config, auth *cliproxyauth.Auth) {
	if headers == nil || cfg == nil || isCodexCloakingDisabled(cfg, auth) {
		return
	}
	headers.Set("User-Agent", codexUserAgent)
	headers.Set("Originator", codexOriginator)
}

func normalizeCodexInstructions(body []byte, nativeRequest ...bool) []byte {
	if len(nativeRequest) > 0 && nativeRequest[0] {
		return body
	}
	doc := ojson.NewDoc(body)
	if !normalizeCodexInstructionsDoc(doc, nativeRequest...) {
		return body
	}
	return doc.Bytes()
}

func normalizeCodexInstructionsDoc(doc *ojson.Doc, nativeRequest ...bool) bool {
	if doc == nil || (len(nativeRequest) > 0 && nativeRequest[0]) {
		return false
	}
	instructions := doc.Get("instructions")
	if !instructions.Exists() || instructions.Type == ojson.Null {
		return doc.Set("instructions", "") == nil
	}
	return false
}

func isCodexResponsesLiteRequestDoc(doc *ojson.Doc, headers http.Header) bool {
	return helps.CodexResponsesLiteRequestDoc(doc, headers)
}

func isCodexResponsesLiteModel(model string) bool {
	return helps.CodexModelUsesResponsesLite(model)
}

var imageGenToolJSON = []byte(`{"type":"image_generation","output_format":"png"}`)
var imageGenToolArrayJSON = []byte(`[{"type":"image_generation","output_format":"png"}]`)
var webSearchToolJSON = []byte(`{"type":"web_search"}`)
var webSearchToolArrayJSON = []byte(`[{"type":"web_search"}]`)

func isCodexWebSearchToolType(toolType string) bool {
	switch strings.TrimSpace(toolType) {
	case "web_search", "web_search_preview", "web_search_preview_2025_03_11":
		return true
	default:
		return false
	}
}

// ensureWebSearchToolForHistory reconciles replayed web_search_call input items
// with the request's tool declarations so upstream Codex does not fail with
// "response protection is unavailable". Standard Responses requests receive a
// {"type":"web_search"} tool declaration when missing, while Responses Lite
// requests (which omit top-level hosted tools) strip the replayed search items.
func ensureWebSearchToolForHistory(body []byte, headers http.Header) []byte {
	if !bytes.Contains(body, []byte("web_search_call")) {
		return body
	}
	doc := ojson.NewDoc(body)
	if !ensureWebSearchToolForHistoryDoc(doc, headers) {
		return body
	}
	return doc.Bytes()
}

func ensureWebSearchToolForHistoryDoc(doc *ojson.Doc, headers http.Header) bool {
	if doc == nil {
		return false
	}
	input := doc.Get("input")
	if !input.IsArray() || !strings.Contains(input.Raw, "web_search_call") {
		return false
	}
	hasWebSearchCall := false
	input.ForEach(func(_, item ojson.Result) bool {
		if strings.TrimSpace(item.Get("type").String()) == "web_search_call" {
			hasWebSearchCall = true
			return false
		}
		return true
	})
	if !hasWebSearchCall {
		return false
	}

	tools := doc.Get("tools")
	if tools.IsArray() {
		for _, t := range tools.Array() {
			if isCodexWebSearchToolType(t.Get("type").String()) {
				return false
			}
		}
	}

	if isCodexResponsesLiteRequestDoc(doc, headers) {
		items := input.Array()
		rebuilt := make([]string, 0, len(items))
		for _, item := range items {
			if strings.TrimSpace(item.Get("type").String()) == "web_search_call" {
				continue
			}
			rebuilt = append(rebuilt, item.Raw)
		}
		return doc.SetRawBytes("input", []byte("["+strings.Join(rebuilt, ",")+"]")) == nil
	}

	if !tools.Exists() || !tools.IsArray() {
		return doc.SetRawBytes("tools", webSearchToolArrayJSON) == nil
	}
	return doc.SetRawBytes("tools.-1", webSearchToolJSON) == nil
}

func isCodexFreePlanAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.Attributes == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes["plan_type"]), "free")
}

func isImageGenerationFunctionTool(tool ojson.Result) bool {
	switch tool.Get("type").String() {
	case "function":
		return tool.Get("name").String() == "image_gen.imagegen"
	case "namespace":
		if tool.Get("name").String() != "image_gen" {
			return false
		}
		tools := tool.Get("tools")
		if !tools.IsArray() {
			return false
		}
		for _, nestedTool := range tools.Array() {
			if nestedTool.Get("type").String() == "function" && nestedTool.Get("name").String() == "imagegen" {
				return true
			}
		}
	}
	return false
}

func ensureImageGenerationTool(body []byte, baseModel string, auth *cliproxyauth.Auth, headers http.Header) []byte {
	doc := ojson.NewDoc(body)
	if !ensureImageGenerationToolDoc(doc, baseModel, auth, headers) {
		return body
	}
	return doc.Bytes()
}

func codexRequestHasReasoningForHostedImageDoc(doc *ojson.Doc, model string) bool {
	return helps.CodexRequestHasReasoningForHostedImageDoc(doc, model)
}

func isCodexResponsesLiteRequestForAuthDoc(doc *ojson.Doc, modelName string, auth *cliproxyauth.Auth, headers http.Header) bool {
	return helps.CodexResponsesLiteRequestForAuthDoc(doc, modelName, auth, headers)
}

func codexToolsAlreadyContainImageGenDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	tools := doc.Get("tools")
	if !tools.Exists() || !tools.IsArray() {
		return false
	}
	for _, t := range tools.Array() {
		if t.Get("type").String() == "image_generation" || isImageGenerationFunctionTool(t) {
			return true
		}
	}
	return false
}

func appendImageGenerationToolDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	tools := doc.Get("tools")
	if !tools.Exists() || !tools.IsArray() {
		return doc.SetRawBytes("tools", imageGenToolArrayJSON) == nil
	}
	return doc.SetRawBytes("tools.-1", imageGenToolJSON) == nil
}

func ensureImageGenerationToolDoc(doc *ojson.Doc, baseModel string, auth *cliproxyauth.Auth, headers http.Header) bool {
	if doc == nil || isCodexFreePlanAuth(auth) || codexToolsAlreadyContainImageGenDoc(doc) {
		return false
	}
	modelName := strings.TrimSpace(thinking.ParseSuffix(baseModel).ModelName)
	if modelName == "" {
		modelName = strings.TrimSpace(thinking.ParseSuffix(doc.Get("model").String()).ModelName)
	}
	if isCodexResponsesLiteRequestForAuthDoc(doc, modelName, auth, headers) {
		return false
	}
	if isCodexResponsesLiteModel(modelName) && codexRequestHasReasoningForHostedImageDoc(doc, baseModel) {
		return false
	}
	if strings.HasSuffix(strings.ToLower(modelName), "spark") {
		return false
	}
	return appendImageGenerationToolDoc(doc)
}

func resolveCodexGPTImage2BaseModel(cfg *config.Config) string {
	if cfg == nil {
		return codexOpenAIImagesMainModel
	}
	model := strings.TrimSpace(cfg.GPTImage2BaseModel)
	if model == "" {
		return codexOpenAIImagesMainModel
	}
	if !strings.HasPrefix(strings.ToLower(model), "gpt-") || isCodexResponsesLiteModel(model) {
		return codexOpenAIImagesMainModel
	}
	return model
}

// normalizeCodexImageGenerationToolsDoc strips parameters rejected by the
// hosted image_generation tool on Codex /responses (which binds to
// gpt-image-2-codex and rejects the complexity parameter).
func normalizeCodexImageGenerationToolsDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	changed := false
	stripAtPath := func(toolsPath string) {
		tools := doc.Get(toolsPath)
		if !tools.IsArray() {
			return
		}
		for idx, tool := range tools.Array() {
			if strings.TrimSpace(tool.Get("type").String()) != "image_generation" {
				continue
			}
			if tool.Get("complexity").Exists() {
				if doc.Delete(fmt.Sprintf("%s.%d.complexity", toolsPath, idx)) == nil {
					changed = true
				}
			}
		}
	}
	stripAtPath("tools")
	input := doc.Get("input")
	if input.IsArray() {
		for idx, item := range input.Array() {
			if strings.TrimSpace(item.Get("type").String()) != "additional_tools" {
				continue
			}
			stripAtPath(fmt.Sprintf("input.%d.tools", idx))
		}
	}
	return changed
}

// stripImageGenerationTool 从请求体 tools 数组里移除所有 type==image_generation
// 的工具（包括 Codex 客户端自带的完整 gpt-image-2 定义）。若移除后 tools 变为空
// 数组，则删除整个 tools 字段，避免空 tools + tool_choice 触发上游报错。无 tools
// 字段时原样返回。
func stripImageGenerationTool(body []byte) []byte {
	tools := ojson.GetBytesNoCopy(body, "tools")
	if !tools.Exists() || !tools.IsArray() {
		return body
	}
	arr := tools.Array()
	// 从后往前删，避免下标在删除过程中漂移。
	for i := len(arr) - 1; i >= 0; i-- {
		if arr[i].Get("type").String() == "image_generation" {
			body, _ = ojson.DeleteBytes(body, "tools."+strconv.Itoa(i))
		}
	}
	// 重新读取，若 tools 已为空数组则删除整个字段。
	if remaining := ojson.GetBytesNoCopy(body, "tools"); remaining.IsArray() && len(remaining.Array()) == 0 {
		body, _ = ojson.DeleteBytes(body, "tools")
	}
	return body
}

// applyImageGenerationPolicy decides how to handle the Codex image_generation tool
// based on the tri-state config (DisableImageGenerationMode):
//
//	DisableImageGenerationOff  (config "false") → inject the tool via
//	    ensureImageGenerationTool, which still skips free-plan / spark / responses-lite.
//	DisableImageGenerationAll  (config "true")  → strip the tool.
//	DisableImageGenerationChat (config "chat")  → strip on this Codex (chat-style) path.
//
// The loaded config default is Off, so by default the Codex image_generation tool is
// injected on this chat-style path (matching upstream). nil cfg strips, defensively.
func applyImageGenerationPolicy(cfg *config.Config, body []byte, baseModel string, auth *cliproxyauth.Auth, headers http.Header) []byte {
	if cfg != nil && cfg.DisableImageGeneration == config.DisableImageGenerationOff {
		return ensureImageGenerationTool(body, baseModel, auth, headers)
	}
	return stripImageGenerationTool(body)
}

func normalizeCodexParallelToolCalls(body []byte, headers http.Header) []byte {
	doc := ojson.NewDoc(body)
	if !normalizeCodexParallelToolCallsDoc(doc, headers) {
		return body
	}
	return doc.Bytes()
}

func normalizeCodexParallelToolCallsDoc(doc *ojson.Doc, headers http.Header) bool {
	if doc == nil {
		return false
	}
	if isCodexResponsesLiteRequestDoc(doc, headers) {
		return helps.SetBoolIfDifferentDoc(doc, "parallel_tool_calls", false)
	}
	return normalizeCodexParallelToolCallsForToolsDoc(doc)
}

func normalizeCodexParallelToolCallsForTools(body []byte) []byte {
	doc := ojson.NewDoc(body)
	if !normalizeCodexParallelToolCallsForToolsDoc(doc) {
		return body
	}
	return doc.Bytes()
}

func normalizeCodexParallelToolCallsForToolsDoc(doc *ojson.Doc) bool {
	if doc == nil || !doc.Get("parallel_tool_calls").Exists() {
		return false
	}

	tools := doc.Get("tools")
	hasTools := tools.Exists() && tools.IsArray() && len(tools.Array()) > 0
	if hasTools {
		return false
	}

	return doc.Delete("parallel_tool_calls") == nil
}

func publishCodexImageToolUsage(ctx context.Context, reporter *helps.UsageReporter, body []byte, completedData []byte) {
	publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, completedData, nil, nil)
}

func publishCodexImageToolUsageWithOutputItems(ctx context.Context, reporter *helps.UsageReporter, body []byte, completedData []byte, itemsByIndex map[int64][]byte, fallback [][]byte) {
	detail, ok := helps.ParseCodexImageToolUsageWithOutputItems(body, completedData, itemsByIndex, fallback)
	if !ok {
		return
	}
	reporter.EnsurePublished(ctx)
	reporter.PublishAdditionalModel(ctx, codexImageGenerationToolModel(body), detail)
}

func codexImageGenerationToolModel(body []byte) string {
	tools := ojson.GetBytesNoCopy(body, "tools")
	if tools.IsArray() {
		for _, tool := range tools.Array() {
			if tool.Get("type").String() != "image_generation" {
				continue
			}
			if model := strings.TrimSpace(tool.Get("model").String()); model != "" {
				return strings.Clone(model)
			}
			break
		}
	}
	return codexDefaultImageToolModel
}
