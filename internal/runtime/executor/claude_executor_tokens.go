package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	responsesclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/responses"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func (e *ClaudeExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	// Only Anthropic's first-party origin has the measured native count_tokens
	// contract. Every custom/third-party base URL keeps local estimation,
	// regardless of whether the credential is OAuth or an API key.
	if shouldUseClaudeUpstreamTokenCount(apiKey, baseURL) {
		return e.countTokensUpstream(ctx, auth, req, opts)
	}

	// fork(anticorr): the local-estimate count_tokens path (custom/third-party base
	// URL) still serves a real inbound request whose client User-Agent carries the
	// version. Record + persist the device-profile high-water exactly like the
	// Execute/ExecuteStream serving paths and the upstream count path (which calls
	// persistClaudeDeviceHighWater). Dropping it here would let a custom-base account
	// lose observed versions and drift below its real high-water on restart — a
	// version-consistency (ban-surface) regression that is independent of whether the
	// token count runs locally. ResolveClaudeDeviceProfile only records the
	// observation (no request mutation); persist is a no-op without a manager or a
	// valid observation, so NewClaudeExecutor callers and empty-header callers are
	// unaffected.
	helps.ResolveClaudeDeviceProfile(auth, apiKey, opts.Headers, e.cfg)
	e.persistClaudeDeviceHighWater(auth, apiKey)

	baseModel := thinking.ParseSuffix(req.Model).ModelName
	upstreamModel := e.upstreamModel(baseModel)
	from := opts.SourceFormat
	ctx, req, opts = e.applyNativeToolSearchFallback(ctx, auth, from, upstreamModel, req, opts)
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("claude")
	// Local estimation sends nothing upstream, so in-place system turns gain no
	// cache benefit; keep the top-level shape its request validation accepts.
	if from == sdktranslator.FormatOpenAIResponse {
		ctx = responsesclaude.WithTopLevelSystemItems(ctx, true)
	}

	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	webSearchSessionKey, webSearchTTL, _ := e.claudeWebSearchResultCacheScope(ctx, auth, from, req, opts, originalPayload)
	ctx = helps.WithClaudeWebSearchResultRestore(ctx, webSearchSessionKey, webSearchTTL)

	// Use streaming translation to preserve function calling, except for claude.
	stream := from != to
	body, err := helps.TranslateRequestReturningError(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, stream, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	originalTranslatedForPayload := append([]byte(nil), body...)
	if len(opts.OriginalRequest) > 0 {
		originalTranslatedForPayload = helps.TranslateRequestWithAPIKeyModelCompatibility(ctx, opts.Headers, e.cfg, from, to, baseModel, opts.OriginalRequest, stream, helps.APIKeyModelIsCompat(req))
	}
	doc := ojson.NewDoc(body)
	helps.SetStringIfDifferentDoc(doc, "model", upstreamModel)
	helps.NormalizeClaudeToolChoiceDoc(e.upstreamRequestLogProvider(), upstreamModel, doc)
	if errThinking := helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier()); errThinking != nil {
		return cliproxyexecutor.Response{}, errThinking
	}
	helps.RestoreClaudeWebSearchResultsContextDoc(ctx, doc, webSearchSessionKey, webSearchTTL)
	if rebuildMidSystemMessageEnabled(e.cfg, auth) {
		rebuildMidSystemMessagesToTopLevelDoc(doc)
	}
	helps.NormalizeClaudeToolPropertyNamesDoc(doc)
	sanitizeClaudeMessagesForClaudeUpstreamWithDebugDoc(ctx, doc, baseModel, helps.APIKeyModelIsCompat(req))
	applyClaudePreservedThinkingBindingDoc(doc)
	stripPromptCacheOptionsDoc(doc)
	finalize := helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslatedForPayload, req, opts)
	ctx = helps.WithPayloadFinalizer(ctx, finalize)
	helps.FinalizePayloadDoc(ctx, doc)
	body = doc.Bytes()
	if errValidate := validateClaudeTokenCountRequest(body); errValidate != nil {
		return cliproxyexecutor.Response{}, errValidate
	}

	// Custom API-key gateways without a native count_tokens contract continue to
	// use the local estimator without injecting generation-only CLI instructions.
	count, err := helps.CountClaudeInputTokens(body)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("claude executor: token counting failed: %w", err)
	}

	usageJSON := []byte(fmt.Sprintf(`{"input_tokens":%d}`, count))
	out := sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, usageJSON)
	return cliproxyexecutor.Response{Payload: out}, nil
}

type claudeTokenCountValidationError struct {
	statusErr
}

func (claudeTokenCountValidationError) IsRequestScoped() bool {
	return true
}

func newClaudeTokenCountValidationError(message string) error {
	return claudeTokenCountValidationError{statusErr{code: http.StatusBadRequest, msg: message}}
}

func validateClaudeTokenCountRequest(body []byte) error {
	if !ojson.ValidBytes(body) {
		return newClaudeTokenCountValidationError("invalid Claude token count request JSON")
	}
	root := util.ParseGJSONBytesNoCopy(body)
	if !root.IsObject() {
		return newClaudeTokenCountValidationError("Claude token count request must be a JSON object")
	}
	messages := root.Get("messages")
	if !messages.IsArray() || len(messages.Array()) == 0 {
		return newClaudeTokenCountValidationError("Claude token count request messages must be a non-empty array")
	}
	for _, message := range messages.Array() {
		if !message.IsObject() {
			return newClaudeTokenCountValidationError("Claude token count request messages must contain objects")
		}
		role := message.Get("role").String()
		if role != "user" && role != "assistant" {
			return newClaudeTokenCountValidationError("Claude token count request message role must be user or assistant")
		}
		content := message.Get("content")
		if content.Type == ojson.String {
			continue
		}
		if !content.IsArray() {
			return newClaudeTokenCountValidationError("Claude token count request message content must be a string or array")
		}
		for _, block := range content.Array() {
			if !block.IsObject() || block.Get("type").Type != ojson.String || block.Get("type").String() == "" {
				return newClaudeTokenCountValidationError("Claude token count request content blocks must be typed objects")
			}
		}
	}
	return nil
}

func shouldUseClaudeUpstreamTokenCount(apiKey, baseURL string) bool {
	return strings.TrimSpace(apiKey) != "" && isAnthropicUpstreamBase(baseURL)
}

// countTokensUpstream preserves Anthropic's native token-counting contract.
func (e *ClaudeExecutor) countTokensUpstream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	ctx = contextWithClaudeInboundHeaders(ctx, opts.Headers)
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	upstreamModel := e.upstreamModel(baseModel)

	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	url := fmt.Sprintf("%s/v1/messages/count_tokens?beta=true", baseURL)
	fp := resolveClaudeFingerprintPolicy(e.cfg, auth, apiKey)

	from := opts.SourceFormat
	ctx, req, opts = e.applyNativeToolSearchFallback(ctx, auth, from, upstreamModel, req, opts)
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("claude")
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	incomingHeaders, claudeCodeDetection := detectIncomingClaudeCodeRequest(ctx, opts.Headers, originalPayload, true, e.cfg)
	claudeClientUA := helps.HeaderValueCaseInsensitive(incomingHeaders, "User-Agent")
	initialPolicy, initialSettings := resolveClaudeWirePolicy(e.cfg, auth, apiKey, claudeCodeDetection.Confirmed, claudeClientUA)
	confirmedClaudeCode := isEffectiveConfirmedClaudeCode(claudeCodeDetection, initialPolicy)
	ctx = e.pinResponsesSystemItemPlacement(ctx, auth, from, upstreamModel, initialPolicy, initialSettings)
	claudeSessionID := ""
	if fp.ProfileClaudeCodeCLI {
		claudeSessionID = helps.ClaudeAgentSessionUUIDForRequest(incomingHeaders, originalPayload, req.Payload, confirmedClaudeCode, opts.Metadata, req.Metadata)
	}
	webSearchSessionKey, webSearchTTL, _ := e.claudeWebSearchResultCacheScope(ctx, auth, from, req, opts, originalPayload)
	ctx = helps.WithClaudeWebSearchResultRestore(ctx, webSearchSessionKey, webSearchTTL)
	// Use streaming translation to preserve function calling, except for claude.
	stream := from != to
	body, err := helps.TranslateRequestReturningError(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, stream, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	originalTranslatedForPayload := append([]byte(nil), body...)
	if len(opts.OriginalRequest) > 0 {
		originalTranslatedForPayload = helps.TranslateRequestWithAPIKeyModelCompatibility(ctx, opts.Headers, e.cfg, from, to, baseModel, opts.OriginalRequest, stream, helps.APIKeyModelIsCompat(req))
	}
	doc := ojson.NewDoc(body)
	helps.SetStringIfDifferentDoc(doc, "model", upstreamModel)
	helps.NormalizeClaudeToolChoiceDoc(e.upstreamRequestLogProvider(), upstreamModel, doc)
	if errThinking := helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier()); errThinking != nil {
		return cliproxyexecutor.Response{}, errThinking
	}
	helps.RestoreClaudeWebSearchResultsContextDoc(ctx, doc, webSearchSessionKey, webSearchTTL)
	if rebuildMidSystemMessageEnabled(e.cfg, auth) {
		rebuildMidSystemMessagesToTopLevelDoc(doc)
	}
	_ = e.stripForeignClaudeAdvisorBlocksDoc(ctx, auth, apiKey, doc)

	// fork(anticorr) count_tokens parity with production c6c3d3ab1: a real Claude OAuth
	// account on api.anthropic.com sends count_tokens with the SAME system blocks
	// (billing header + CLI identity + static prompt, CCH-signed) and the SAME header
	// set (beta floor union, X-Stainless-Timeout) as its inference requests, as
	// production does. Upstream a2933c773's separate "measured 2.1.220" count_tokens
	// profile (4 betas, no timeout, system stripped) is not applied there; the rest of
	// the v8 count_tokens body pipeline below is unchanged. See
	// claude_executor_tokens_prod_shape.go.
	prodCountTokensShape := claudeCountTokensUsesProdShape(apiKey, baseURL)

	// MERGE-REVIEW: fork=count_tokens C1 cch signing (checkSystemInstructionsWithSigningMode cch=00000 placeholder + signAnthropicMessagesBody xxHash64 backfill, so count_tokens cch == messages cch for the same OAuth account/logical request).
	// upstream count_tokens Doc path below does NOT re-sign the billing-header cch. Verify messages-vs-count_tokens cch parity against docs/fingerprint before prod (cross-endpoint OAuth fingerprint tell).
	directAnthropic := isAnthropicUpstreamBase(baseURL)
	// Claude Code's count_tokens carries only model, messages and tools, so the
	// full Messages cloaking must not run here for any origin. Apply the parts
	// that still have to hold: relocate the caller's system prompt into messages
	// so its tokens stay counted, and obfuscate sensitive words exactly like the
	// Messages path. Kimi opt-in uses the same contract.
	policy, settings := resolveClaudeWirePolicy(e.cfg, auth, apiKey, confirmedClaudeCode, claudeClientUA)
	cloaked := policy.Cloak
	explicitCacheMode := isExplicitPromptCacheModeDoc(doc, originalPayload, req.Payload)
	if cloaked {
		if !settings.strictMode {
			if errSystem := validateClaudeCallerSystemBlocks(doc.Get("system")); errSystem != nil {
				return cliproxyexecutor.Response{}, errSystem
			}
		}
		relocateClaudeSystemPromptForCountTokensWithPolicyDoc(doc, settings.strictMode, explicitCacheMode, !policy.OAuth)
		if matcher := settings.buildSensitiveWordMatcher(); matcher != nil {
			helps.ObfuscateSensitiveWordsDoc(doc, matcher)
		}
	} else if policy.Uncloak {
		uncloakClaudeCodePayloadDoc(doc, confirmedClaudeCode)
	}

	// Keep count_tokens requests compatible with Anthropic cache-control constraints too.
	enforceCacheControlLimitDoc(doc, 4)
	if !explicitCacheMode {
		normalizeCacheControlTTLDoc(doc)
	}

	// fork(anticorr) C1: the non-anthropic / non-CLI count_tokens else branch below
	// applies account-scoped device_id normalization (helps.InjectAccountDeviceIDDoc)
	// ONLY when metadata.user_id already carries a device_id JSON field. This is an
	// INTENTIONAL tightening over baseline a8ac0c20, not an equivalent restoration —
	// see that branch for why it deviates and what residual is accepted.
	// MERGE-REVIEW (cch only, NOT device_id): the non-anthropic else branch still
	// does not backfill the billing-header cch the way the OAuth messages path does;
	// verify messages-vs-count_tokens cch parity against docs/fingerprint before prod.
	if fp.MCPAlias && cloaked {
		mcpAliases := resolveClaudeMCPAliasOptions(ctx, opts.Metadata, req.Metadata)
		prepareClaudeOAuthToolNamesForUpstreamDoc(doc, mcpAliases)
	}
	helps.NormalizeClaudeToolPropertyNamesDoc(doc)
	sanitizeClaudeMessagesForClaudeUpstreamWithDebugDoc(ctx, doc, baseModel, helps.APIKeyModelIsCompat(req))
	applyClaudePreservedThinkingBindingDoc(doc)
	// Two different reasons converge on the same deletions, and they must stay
	// separable.
	//
	// api.anthropic.com rejects these fields on count_tokens outright ("metadata:
	// Extra inputs are not permitted"), so they have to go for every credential
	// that lands there, opted in or not. That is upstream compatibility, not
	// fingerprinting.
	//
	// Elsewhere (Kimi, delegated Anthropic Messages providers) the caller owns its
	// body by default: a caller that deliberately sends context_management expects
	// the token count to reflect it, so CPA must not silently rewrite the request.
	// Only an explicit claude-code-cli profile aligns the shape, and then it aligns
	// to the measured one: Claude Code 2.1.220 count_tokens carries exactly model,
	// messages and tools, never a system block.
	alignCLICountTokensShape := fp.ProfileClaudeCodeCLI
	if prodCountTokensShape {
		// fork(anticorr) count_tokens parity with production c6c3d3ab1: production keeps
		// the caller's metadata (and context_management/diagnostics) on count_tokens and
		// only swaps an EXISTING metadata.user_id.device_id to the same per-account
		// value Execute uses (InjectAccountDeviceIDWithOptions(..., false): never
		// fabricates a user_id the caller did not send). Upstream a2933c773 deleted
		// metadata outright; that is not what production's OAuth accounts send.
		countTokensAuthDir := ""
		if e.cfg != nil {
			countTokensAuthDir = e.cfg.AuthDir
		}
		_ = helps.InjectAccountDeviceIDDoc(doc, countTokensAuthDir, auth, apiKey, false)
	} else if directAnthropic || alignCLICountTokensShape {
		_ = doc.Delete("metadata")
		_ = doc.Delete("context_management")
		_ = doc.Delete("diagnostics")
	} else if userIDStr := doc.Get("metadata.user_id").String(); userIDStr != "" && ojson.Get(userIDStr, "device_id").Exists() {
		// fork(anticorr) C1: device_id normalization is gateway-agnostic. The serving
		// path (claude_executor_cloaking.go F1) rewrites metadata.user_id.device_id on
		// EVERY claude request for a non-OAuth / non-claude-code-cli credential, gated
		// only by !ProfileClaudeCodeCLI, never by the upstream origin. count_tokens
		// must hold the same invariant so the same account that normalizes its
		// device_id when serving never leaks a client-controlled device_id when
		// counting tokens (a cross-endpoint fingerprint tell + a cross-account
		// correlation vector). This is the non-anthropic, non-CLI api_key path (the
		// live caller is Kimi, which enters countTokensUpstream directly with a Kimi
		// base URL). The "caller owns body" rationale above only covers fields that
		// change the token count (context_management / system shape); device_id does
		// not affect counting, so it is not shielded by it.
		//
		// INTENTIONAL tightening over baseline a8ac0c20 (NOT an equivalent restoration).
		// Literal a8ac0c20 called helps.InjectAccountDeviceIDWithOptions(...,false)
		// unconditionally; there fabricate=false only suppresses fabrication when
		// metadata.user_id is ENTIRELY MISSING. For a legacy flat-string user_id — one
		// that EXISTS but is not device_id JSON, e.g. "caller-user" — that call would
		// still REPLACE it wholesale with a synthetic JSON user_id. This outer guard
		// deliberately does NOT: it only enters when metadata.user_id already carries a
		// device_id JSON field, so an opaque caller-owned user_id is passed through
		// byte-for-byte. That preserves the upstream PR#5045 / PR#5047 "caller owns body"
		// contract that Kimi relies on (TestKimiExecutor_DefaultCountTokensRespectsCallerBody)
		// and avoids emitting a metadata.user_id the client never sent (itself a
		// detection signal, since the real claude-cli count_tokens fingerprint is
		// unknown). When the guard does enter, InjectAccountDeviceIDDoc(...,false) swaps
		// only the EXISTING device_id to the per-account synthetic value (== Execute);
		// a parse failure is a safe pass-through (never a 400).
		//
		// ACCEPTED divergence (locked by the device_id wiring tests): on a flat-string
		// or device_id-less metadata.user_id the serving path (fabricate=true) still
		// replaces/fabricates a synthetic JSON user_id, while this count_tokens path
		// passes it through. The residual is a narrow client self-correlation window —
		// a non-anthropic gateway (Kimi) client sending its own stable user_id can
		// correlate its own count_tokens calls. Low risk: it only affects non-anthropic
		// gateways, Anthropic's anti-correlation detection never sees that traffic, and
		// the real threat (a client-controlled device_id JSON leaking cross-endpoint /
		// cross-account) is closed by the guard above.
		countTokensAuthDir := ""
		if e.cfg != nil {
			countTokensAuthDir = e.cfg.AuthDir
		}
		_ = helps.InjectAccountDeviceIDDoc(doc, countTokensAuthDir, auth, apiKey, false)
	}
	if alignCLICountTokensShape && !prodCountTokensShape {
		stripClaudeCodeAttributionSystemDoc(doc)
	}
	stripPromptCacheOptionsDoc(doc)
	// Runs on the finished body: payload rules can rewrite model and messages
	// long after translation, so an earlier check would not describe the request
	// that is about to be sent.
	finalize := helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslatedForPayload, req, opts)
	ctx = helps.WithPayloadFinalizer(ctx, finalize)
	helps.FinalizePayloadDoc(ctx, doc)
	// Convert final configured betas to headers without changing business semantics.
	extraBetas, _ := extractAndRemoveBetasDoc(doc)
	if prodCountTokensShape {
		body = doc.Bytes()
		if errMidSystem := validateClaudeMidSystemMessageModel(body, confirmedClaudeCode, directAnthropic); errMidSystem != nil {
			return cliproxyexecutor.Response{}, errMidSystem
		}
		// Production installs the CLI system blocks after the caller system prompt has
		// been handled, then signs the final body (cch placeholder -> xxHash64).
		body = applyClaudeCountTokensSystemProd(ctx, e.cfg, auth, apiKey, baseModel, body)
		signed, errSign := signAnthropicMessagesBody(body)
		if errSign != nil {
			return cliproxyexecutor.Response{}, fmt.Errorf("sign Claude CCH: %w", errSign)
		}
		return e.sendClaudeCountTokensUpstream(ctx, auth, apiKey, url, responseFormat, to, signed, func(r *http.Request) error {
			applyClaudeCountTokensHeadersProd(r, auth, apiKey, extraBetas, e.cfg, confirmedClaudeCode)
			return nil
		})
	}
	// Claude Code 2.1.220's beta.messages.countTokens() always appends this beta.
	extraBetas = append(extraBetas, claudeTokenCountingBeta)
	body = doc.Bytes()
	if errMidSystem := validateClaudeMidSystemMessageModel(body, confirmedClaudeCode, directAnthropic); errMidSystem != nil {
		return cliproxyexecutor.Response{}, errMidSystem
	}
	return e.sendClaudeCountTokensUpstream(ctx, auth, apiKey, url, responseFormat, to, body, func(r *http.Request) error {
		return applyClaudeHeaders(r, auth, apiKey, false, extraBetas, body, e.cfg, incomingHeaders, confirmedClaudeCode && !cloaked, claudeSessionID)
	})
}

// sendClaudeCountTokensUpstream sends one count_tokens request with the headers set
// by applyHeaders; it is shared by the production-shaped OAuth path and the v8 path.
func (e *ClaudeExecutor) sendClaudeCountTokensUpstream(ctx context.Context, auth *cliproxyauth.Auth, apiKey, url string, responseFormat, to sdktranslator.Format, body []byte, applyHeaders func(*http.Request) error) (cliproxyexecutor.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if errHeaders := applyHeaders(httpReq); errHeaders != nil {
		return cliproxyexecutor.Response{}, errHeaders
	}
	// fork(anticorr): claude 版本高水位持久化（真实 serving count_tokens 路径）——单调抬升幂等写盘。
	e.persistClaudeDeviceHighWater(auth, apiKey)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      body,
		Provider:  e.upstreamRequestLogProvider(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	ctx = helps.WithRuntimeTransportHostFromRequest(ctx, httpReq)
	httpClient := newProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	resp, err := doClaudeUpstreamRequest(httpClient, httpReq)
	if err != nil {
		recordAPIResponseError(ctx, e.cfg, err)
		if cliproxyexecutor.IsHTTPAttemptGateError(err) {
			return cliproxyexecutor.Response{}, err
		}
		return cliproxyexecutor.Response{}, claudeUpstreamTransportError(err)
	}
	attempt := helps.ClaimClaudeAttemptResponse(resp)
	defer attempt.Abandon()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone())
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Decompress error responses — pass the Content-Encoding value (may be empty)
		// and let decodeResponseBody handle both header-declared and magic-byte-detected
		// compression.  This keeps error-path behaviour consistent with the success path.
		errBody, decErr := decodeResponseBody(resp.Body, claudeResponseContentEncoding(resp.Header))
		if decErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, decErr)
			msg := fmt.Sprintf("failed to decode error response body: %v", decErr)
			helps.LogWithRequestID(ctx).Warn(msg)
			return cliproxyexecutor.Response{}, classifyClaudeUpstreamErrorWithCooling(resp.StatusCode, resp.Header, []byte(msg), e.modelLevelCooling())
		}
		errBody = attempt.ObserveDecoded(errBody)
		b, readErr := io.ReadAll(errBody)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if readErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, readErr)
			msg := fmt.Sprintf("failed to read error response body: %v", readErr)
			helps.LogWithRequestID(ctx).Warn(msg)
			if len(b) == 0 {
				b = []byte(msg)
			}
		}
		if errClose := errBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		return cliproxyexecutor.Response{}, classifyClaudeUpstreamErrorWithCooling(resp.StatusCode, resp.Header, b, e.modelLevelCooling())
	}
	decodedBody, err := decodeResponseBody(resp.Body, claudeResponseContentEncoding(resp.Header))
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		return cliproxyexecutor.Response{}, err
	}
	decodedBody = attempt.ObserveDecoded(decodedBody)
	defer func() {
		if errClose := decodedBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
	}()
	data, err := io.ReadAll(decodedBody)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	count := ojson.GetBytesNoCopy(data, "input_tokens").Int()
	out := sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, data)
	return cliproxyexecutor.Response{Payload: out, Headers: resp.Header.Clone()}, nil
}
