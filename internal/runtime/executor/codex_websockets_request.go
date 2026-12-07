package executor

import (
	"context"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func (e *CodexWebsocketsExecutor) prepareSessionInstructions(ctx context.Context, doc *ojson.Doc, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, sess *codexWebsocketSession, wsURL string, useSIWC bool) (helps.CodexInstructionTurn, error) {
	if sess == nil || opts.SourceFormat != sdktranslator.FormatOpenAIResponse {
		return helps.PrepareCodexSessionInstructions(ctx, doc, req, opts, nil, nil, false)
	}
	authID := ""
	if auth != nil {
		authID = auth.ID
	}
	conn, _ := existingWebsocketSessionConn(sess, authID, wsURL, executionProxyURL(ctx, sess.effectiveConfig(authID, e.cfg), auth), useSIWC)
	return helps.PrepareCodexSessionInstructions(ctx, doc, req, opts, &sess.sessionInstructions, conn, false)
}

func applyCodexPromptCacheHeaders(from sdktranslator.Format, req cliproxyexecutor.Request, rawJSON []byte) ([]byte, http.Header) {
	body, headers, _ := applyCodexPromptCacheHeadersWithContext(context.Background(), from, req, nil, rawJSON)
	return body, headers
}

func applyCodexPromptCacheHeadersWithContext(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, auth *cliproxyauth.Auth, rawJSON []byte, headerSets ...http.Header) ([]byte, http.Header, error) {
	headers := http.Header{}
	if len(rawJSON) == 0 {
		return rawJSON, headers, nil
	}
	doc := ojson.NewDoc(rawJSON)
	headers, changed, err := applyCodexPromptCacheHeadersWithContextDoc(ctx, from, req, auth, doc, headerSets...)
	if err != nil || !changed {
		return rawJSON, headers, err
	}
	return doc.Bytes(), headers, nil
}

func applyCodexPromptCacheHeadersWithContextDoc(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, auth *cliproxyauth.Auth, doc *ojson.Doc, headerSets ...http.Header) (http.Header, bool, error) {
	headers := http.Header{}
	if doc == nil || doc.Len() == 0 {
		return headers, false, nil
	}

	var requestHeaders http.Header
	if len(headerSets) > 0 {
		requestHeaders = headerSets[0]
	}
	var cache helps.CodexCache
	if sourceFormatEqual(from, sdktranslator.FormatClaude) {
		modelName := strings.TrimSpace(doc.Get("model").String())
		if modelName == "" {
			modelName = thinking.ParseSuffix(req.Model).ModelName
		}
		cached, ok, errCache := helps.ClaudeCodePromptCache(ctx, modelName, req.Payload, requestHeaders)
		if errCache != nil {
			return nil, false, errCache
		}
		if ok {
			cache = cached
		}
	} else if sourceFormatEqual(from, sdktranslator.FormatOpenAIResponse) {
		if promptCacheKey := ojson.GetBytesNoCopy(req.Payload, "prompt_cache_key"); promptCacheKey.Exists() {
			cache.ID = strings.Clone(promptCacheKey.String())
		}
	}
	if cache.ID == "" {
		// fork(anticorr item6): 兜底 prompt_cache_key 按账号派生，而非账号无关的
		// helps.ProviderSessionUUID。ProviderSessionUUID 只基于下游会话元数据、种子不含
		// auth.ID，同一会话上下文经账号轮换路由到两个账号时会命中同一 prompt_cache_key
		// （body + 出站 session-id / Conversation_id 头），把两个账号在上游跨账号串联 = 封号面。
		// 改成每(账号×会话)唯一：codexIdentityConfuseUUID 的种子含 auth.ID，账号间不同、同账号
		// 同会话稳定。OpenAI 的 prompt cache 本按账号隔离，故按账号派生零缓存损失、更拟真。
		// 与 HTTP FormatOpenAIResponse 刻意不兜底对齐：底层 session 为空时不写任何
		// prompt_cache_key / session 头（保 TestApplyCodexPromptCacheHeadersClaudeRejectsBareUserID）。
		if sessionUUID := helps.ProviderSessionUUID("codex", req.Metadata); sessionUUID != "" {
			var authID string
			if auth != nil {
				authID = auth.ID
			}
			cache.ID = codexIdentityConfuseUUID(authID, "prompt-cache-session", sessionUUID)
		}
	}

	changed := false
	if cache.ID != "" {
		// MERGE-DECISION: doc 持久化取上游(与 Doc 函数签名/返回 changed 一致)，session 头名取 fork
		changed = helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", cache.ID)
		// fork(anticorr): 出站 session 头名对齐真实 codex 的 session-id（小写连字符），
		// 而非旧的 session_id（下划线）。
		setCodexLowerSessionHeader(headers, cache.ID)
		headers.Set("Conversation_id", cache.ID)
	}

	return headers, changed, nil
}

func applyCodexWebsocketHeaders(ctx context.Context, headers http.Header, auth *cliproxyauth.Auth, token string, cfg *config.Config, nativeRequest bool, clientHeaders ...http.Header) http.Header {
	if headers == nil {
		headers = http.Header{}
	}
	if strings.TrimSpace(token) != "" {
		headers.Set("Authorization", "Bearer "+token)
	} else {
		headers.Del("Authorization")
	}

	var ginHeaders http.Header
	if len(clientHeaders) > 0 && clientHeaders[0] != nil {
		ginHeaders = clientHeaders[0].Clone()
	} else if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		ginHeaders = ginCtx.Request.Header.Clone()
	}

	// MERGE-REVIEW: applyCodexWebsocketHeaders 两边均大改——保 fork 反关联 UA/session/snapshot 主干，
	// 加性保留上游 SIWC 早返回路径；UA 处理取 fork(见下方 conflict-4/5)，待真机核对 SIWC 身份是否合反关联。
	// upstream: SIWC（server-initiated websocket）走独立早返回路径（加性 keep-both）。
	if codexUseSIWCForRequest(ctx, auth, clientHeaders...) {
		deleteHeaderCaseInsensitive(headers, "conversation_id")
		ensureCodexWebsocketSessionHeader(headers, ginHeaders, "")
		if sessionID := codexSessionHeaderValue(headers); sessionID != "" {
			headers.Set("X-Client-Request-Id", sessionID)
		} else {
			misc.EnsureHeader(headers, ginHeaders, "X-Client-Request-Id", "")
		}
		headers.Set("User-Agent", codexSIWCUserAgent(cfg))
		betaHeader := strings.TrimSpace(headers.Get("OpenAI-Beta"))
		if betaHeader == "" && ginHeaders != nil {
			betaHeader = strings.TrimSpace(ginHeaders.Get("OpenAI-Beta"))
		}
		if betaHeader == "" || !strings.Contains(betaHeader, "responses_websockets=") {
			betaHeader = codexResponsesWebsocketBetaHeaderValue
		}
		headers.Set("OpenAI-Beta", betaHeader)
		// fork(anticorr): SIWC 路径同样剥离 Version —— 真实 codex 出站无独立 Version 头。
		deleteHeaderCaseInsensitive(headers, "Version")
		var attrs map[string]string
		if auth != nil {
			attrs = auth.Attributes
		}
		req := (&http.Request{Header: headers}).WithContext(ctx)
		util.ApplyCustomHeadersFromAttrs(req, attrs, ginHeaders)
		return headers
	}

	var profile helps.CodexClientProfile
	if auth != nil {
		profile = helps.ResolveCodexClientProfile(auth, ginHeaders, cfg)
	}
	isAPIKey := codexAuthUsesAPIKey(auth)
	_, cfgBetaFeatures := codexHeaderDefaults(cfg, auth)
	ensureHeaderWithPriority(headers, ginHeaders, "x-codex-beta-features", cfgBetaFeatures, "")
	misc.EnsureHeader(headers, ginHeaders, "x-codex-turn-state", "")
	misc.EnsureHeader(headers, ginHeaders, "x-codex-turn-metadata", "")
	misc.EnsureHeader(headers, ginHeaders, "x-client-request-id", "")
	misc.EnsureHeader(headers, ginHeaders, "x-responsesapi-include-timing-metrics", "")
	// fork(anticorr): 真实 codex 出站没有独立 Version 头，版本只体现在 UA。删除任何
	// 客户端透传或 device-profile 注入的 Version（CPA 独有指纹）。
	// MERGE-DECISION: 删 Version 头，保 fork deleteHeaderCaseInsensitive，丢上游 EnsureHeader(Version)
	deleteHeaderCaseInsensitive(headers, "Version")
	applyCodexCommunityDesktopHeaders(headers, profile)
	// upstream(加性): native 请求补 Responses-Lite 头（真实 codex native 会带）。
	if nativeRequest {
		misc.EnsureHeader(headers, ginHeaders, codexResponsesLiteHeader, "")
	}
	// MERGE-REVIEW: UA 处理 fork=删UA后仅api-key补空UA(见下) upstream=api-key空/否则config优先UA(cfgUserAgent,codexUserAgent)；取 fork

	betaHeader := strings.TrimSpace(headers.Get("OpenAI-Beta"))
	if betaHeader == "" && ginHeaders != nil {
		betaHeader = strings.TrimSpace(ginHeaders.Get("OpenAI-Beta"))
	}
	if betaHeader == "" || !strings.Contains(betaHeader, "responses_websockets=") {
		betaHeader = codexResponsesWebsocketBetaHeaderValue
	}
	headers.Set("OpenAI-Beta", betaHeader)
	// MERGE-FIX: restore the upstream synthetic session cloak the native-fidelity merge dropped.
	// Non-native requests forward (or synthesize) a session_id so the upstream correlates the turn,
	// exactly as upstream did before the fork. Native responses-lite requests skip the cloak to
	// preserve fidelity (the native+cloaking block below still strips any inherited session_id).
	// On a real Mac OS codex identity the anti-corr block just below converts this underscore
	// session_id into the real lowercase-hyphen session-id, so managed requests stay on-wire faithful.
	if !nativeRequest {
		ensureCodexWebsocketSessionHeader(headers, ginHeaders, uuid.NewString())
	}
	if strings.Contains(headers.Get("User-Agent"), "Mac OS") {
		// fork(anticorr): 出站 session 头名对齐真实 codex 的 session-id（小写连字符）。
		ensureCodexLowerSessionHeader(headers, ginHeaders, uuid.NewString())
	}

	// fork(anticorr): Managed (OAuth/device-profile) 请求跑在反关联身份下，刻意丢弃客户端 UA，
	// 以保证 managed snapshot 权威；显式 api-key 请求保留调用方 UA，兜底为空。
	headers.Del("User-Agent")
	if isAPIKey {
		ensureHeaderWithPriority(headers, ginHeaders, "User-Agent", "", "")
	}
	// upstream(加性): 显式关闭 cloaking 时恢复客户端原始 session 头（逃生门，默认 cloaking 开时不触发）。
	// MERGE-DECISION: 丢上游 ensureCodexWebsocketSessionHeader(sessionFallback) —— sessionFallback 在 fork 结构下未定义，
	// 且 fork 已在上方 ensureCodexLowerSessionHeader 处理 session 头。
	if nativeRequest && isCodexCloakingDisabled(cfg, auth) {
		deleteHeaderCaseInsensitive(headers, "session_id")
		deleteHeaderCaseInsensitive(headers, "conversation_id")
		for key, values := range ginHeaders {
			switch strings.ToLower(key) {
			case "session-id", "session_id", "conversation_id", "thread-id", "x-codex-routing-hint", "x-codex-window-id":
				deleteHeaderCaseInsensitive(headers, key)
				headers[key] = append([]string(nil), values...)
			}
		}
	}
	if originator := strings.TrimSpace(ginHeaders.Get("Originator")); originator != "" {
		headers.Set("Originator", originator)
	} else if auth != nil && !isAPIKey && strings.TrimSpace(profile.Originator) != "" {
		originator := strings.TrimSpace(profile.Originator)
		headers.Set("Originator", originator)
	} else if !isAPIKey {
		headers.Set("Originator", codexOriginator)
	}
	if !isAPIKey {
		if auth != nil && auth.Metadata != nil {
			if accountID, ok := auth.Metadata["account_id"].(string); ok {
				if trimmed := strings.TrimSpace(accountID); trimmed != "" {
					setHeaderCasePreserved(headers, "ChatGPT-Account-ID", trimmed)
				}
			}
		}
	}
	managedHeaderSnapshot := captureManagedHeaderSnapshot(headers, []string{
		"Version",
		"X-Codex-Beta-Features",
		"Originator",
		"OpenAI-Beta",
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
	// MERGE-DECISION: 保 fork 2 参 ApplyCustomHeadersFromAttrs(不透传 ginHeaders)以保 managed snapshot 权威；
	// 加性保留上游 applyCodexCloakingHeaders；最后统一剥离 Version。
	util.ApplyCustomHeadersFromAttrs(&http.Request{Header: headers}, attrs)
	if cliproxyauth.HasStructuredAccountSettingsMetadata(auth) {
		applyManagedHeaderSnapshot(headers, managedHeaderSnapshot)
	}
	applyCodexCloakingHeaders(headers, cfg, auth)
	// fork(anticorr): 兜底再删一次 Version —— 真实 codex 出站无独立 Version 头。
	// header:Version 自定义属性可能在 snapshot/cloaking 恢复后又写回，这里最终统一剥离。
	deleteHeaderCaseInsensitive(headers, "Version")

	return headers
}

func ensureCodexWebsocketSessionHeader(target http.Header, source http.Header, fallbackValue string) {
	if target == nil {
		return
	}
	sessionID := codexSessionHeaderValue(target)
	if sessionID == "" {
		sessionID = codexSessionHeaderValue(source)
	}
	if sessionID == "" {
		sessionID = strings.TrimSpace(fallbackValue)
	}
	if sessionID != "" {
		setHeaderCasePreserved(target, "session_id", sessionID)
	}
	deleteHeaderCaseInsensitive(target, "Session-Id")
}

func codexSessionHeaderValue(headers http.Header) string {
	for _, key := range []string{"session-id", "Session-Id", "Session_id", "session_id"} {
		if value := strings.TrimSpace(headerValueCaseInsensitive(headers, key)); value != "" {
			return value
		}
	}
	return ""
}

// setCodexLowerSessionHeader 把出站 session 头钉成真实 codex 的小写连字符
// session-id（删除任何 Session_id / Session-Id 等大小写/下划线变体），并直写 map
// key 防止 Header.Set 规范化成 Session-Id。
func setCodexLowerSessionHeader(headers http.Header, value string) {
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

// ensureCodexLowerSessionHeader 在出站缺少任何 session 头变体时，按 source 优先、
// 否则 fallback 注入小写连字符 session-id；已有变体则统一收敛成 session-id 不改值。
func ensureCodexLowerSessionHeader(target http.Header, source http.Header, fallbackValue string) {
	if target == nil {
		return
	}
	if existing := strings.TrimSpace(codexSessionHeaderValue(target)); existing != "" {
		setCodexLowerSessionHeader(target, existing)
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
		setCodexLowerSessionHeader(target, value)
	}
}

func codexAuthUsesAPIKey(auth *cliproxyauth.Auth) bool {
	if auth == nil {
		return false
	}
	if auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		return true
	}
	if auth.Attributes != nil {
		return strings.TrimSpace(auth.Attributes["api_key"]) != ""
	}
	return false
}

func ensureHeaderCasePreserved(target http.Header, source http.Header, key, configValue, fallbackValue string) {
	if target == nil {
		return
	}
	if strings.TrimSpace(headerValueCaseInsensitive(target, key)) != "" {
		return
	}
	if source != nil {
		if val := strings.TrimSpace(headerValueCaseInsensitive(source, key)); val != "" {
			setHeaderCasePreserved(target, key, val)
			return
		}
	}
	if val := strings.TrimSpace(configValue); val != "" {
		setHeaderCasePreserved(target, key, val)
		return
	}
	if val := strings.TrimSpace(fallbackValue); val != "" {
		setHeaderCasePreserved(target, key, val)
	}
}

func setHeaderCasePreserved(headers http.Header, key string, value string) {
	if headers == nil {
		return
	}
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	if key == "" || value == "" {
		return
	}
	deleteHeaderCaseInsensitive(headers, key)
	headers[key] = []string{value}
}

func setCodexSessionHeaderCasePreserved(headers http.Header, fallbackKey string, value string) {
	if headers == nil {
		return
	}
	fallbackKey = strings.TrimSpace(fallbackKey)
	value = strings.TrimSpace(value)
	if fallbackKey == "" || value == "" {
		return
	}

	selectedKey := ""
	if _, ok := headers[fallbackKey]; ok && codexSessionHeaderKeyUsesUnderscore(fallbackKey) {
		selectedKey = fallbackKey
	} else {
		for existingKey := range headers {
			if codexSessionHeaderKeyUsesUnderscore(existingKey) {
				selectedKey = existingKey
				break
			}
		}
	}
	if selectedKey == "" {
		selectedKey = fallbackKey
	}
	for existingKey := range headers {
		if codexSessionHeaderKey(existingKey) && existingKey != selectedKey {
			delete(headers, existingKey)
		}
	}
	headers[selectedKey] = []string{value}
}

func codexSessionHeaderKey(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	return normalized == "session_id" || normalized == "session-id"
}

func codexSessionHeaderKeyUsesUnderscore(key string) bool {
	return strings.ToLower(strings.TrimSpace(key)) == "session_id"
}

func headerValueCaseInsensitive(headers http.Header, key string) string {
	key = strings.TrimSpace(key)
	if headers == nil || key == "" {
		return ""
	}
	if val := strings.TrimSpace(headers.Get(key)); val != "" {
		return val
	}
	for existingKey, values := range headers {
		if !strings.EqualFold(existingKey, key) {
			continue
		}
		for _, value := range values {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func deleteHeaderCaseInsensitive(headers http.Header, key string) {
	for existingKey := range headers {
		if strings.EqualFold(existingKey, key) {
			delete(headers, existingKey)
		}
	}
}

func codexHeaderDefaults(cfg *config.Config, auth *cliproxyauth.Auth) (string, string) {
	if cfg == nil || auth == nil || codexAuthUsesAPIKey(auth) {
		return "", ""
	}
	return strings.TrimSpace(cfg.CodexHeaderDefaults.UserAgent), strings.TrimSpace(cfg.CodexHeaderDefaults.BetaFeatures)
}

func ensureHeaderWithPriority(target http.Header, source http.Header, key, configValue, fallbackValue string) {
	if target == nil {
		return
	}
	if strings.TrimSpace(target.Get(key)) != "" {
		return
	}
	if source != nil {
		if val := strings.TrimSpace(source.Get(key)); val != "" {
			target.Set(key, val)
			return
		}
	}
	if val := strings.TrimSpace(configValue); val != "" {
		target.Set(key, val)
		return
	}
	if val := strings.TrimSpace(fallbackValue); val != "" {
		target.Set(key, val)
	}
}

func ensureHeaderWithConfigPrecedence(target http.Header, source http.Header, key, configValue, fallbackValue string) {
	if target == nil {
		return
	}
	if strings.TrimSpace(target.Get(key)) != "" {
		return
	}
	if val := strings.TrimSpace(configValue); val != "" {
		target.Set(key, val)
		return
	}
	if source != nil {
		if val := strings.TrimSpace(source.Get(key)); val != "" {
			target.Set(key, val)
			return
		}
	}
	if val := strings.TrimSpace(fallbackValue); val != "" {
		target.Set(key, val)
	}
}
