package executor

// fork(anticorr) count_tokens parity with production c6c3d3ab1.
//
// Root cause: upstream a2933c773 (not in production) gave count_tokens its own
// "measured 2.1.220" profile — a fixed 4-beta Anthropic-Beta, no
// X-Stainless-Timeout, metadata/context_management deleted, the billing system
// block and CLI identity stripped, and the confirmed-client betas passed through
// verbatim. Production c6c3d3ab1 never adopted that: its CountTokens builds the
// count_tokens request in the SAME shape as its inference requests from the same
// account (billing header + CLI identity + static prompt system blocks, account
// device_id normalization, CCH signing, and the shared applyClaudeHeaders beta
// floor-union + X-Stainless-Timeout). For an OAuth account the two endpoints
// therefore look like one client; v8 made count_tokens look like a different one.
//
// Scope (deliberately narrow): only the parts that make count_tokens look like a
// different client than the same account's inference requests are aligned —
// the system billing/identity/static-prompt blocks (applyClaudeCountTokensSystemProd)
// and the Anthropic-Beta floor union + X-Stainless-Timeout + managed protocol
// headers (applyClaudeCountTokensHeadersProd). The rest of v8's count_tokens body
// pipeline (thinking/binding, caller-system relocation and validation, metadata
// removal that api.anthropic.com requires, tool-name handling, CCH signer) is kept,
// so count_tokens stays signed and shaped exactly like v8's own Messages path.
// Only OAuth credentials on the direct api.anthropic.com origin take this path.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// claudeCountTokensUsesProdShape selects the production count_tokens shape: a real
// Claude OAuth credential (the account kind production signs CCH for) talking to
// the first-party api.anthropic.com origin.
func claudeCountTokensUsesProdShape(apiKey, baseURL string) bool {
	return isClaudeOAuthToken(apiKey) && isAnthropicUpstreamBase(baseURL)
}

// claudeCountTokensProdFallbackVersion mirrors production checkSystemInstructions*'s
// empty-version fallback (the production device-profile floor 2.1.211).
const claudeCountTokensProdFallbackVersion = "2.1.211"

// applyClaudeCountTokensSystemProd mirrors the production c6c3d3ab1 CountTokens
// system step (claude_executor_tokens.go:41-52 there) for an OAuth credential:
// checkSystemInstructionsWithSigningMode(body, false, true, true, V, entrypoint,
// workload) for every model except claude-3-5-haiku. The cch placeholder it writes
// is signed later by v8's own signer, exactly like the Messages path.
func applyClaudeCountTokensSystemProd(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, apiKey, baseModel string, body []byte) []byte {
	if strings.HasPrefix(baseModel, "claude-3-5-haiku") {
		return body
	}
	billingVersion := resolveClaudeBillingVersion(ctx, cfg, auth, apiKey)
	entrypoint := parseEntrypointFromUA(cfg, claudeProdGinUserAgent(ctx))
	return checkSystemInstructionsProdCountTokens(body, billingVersion, entrypoint, getWorkloadFromContext(ctx))
}

// claudeProdGinUserAgent mirrors production getClientUserAgent: the cc_entrypoint
// source is the gin request User-Agent only.
func claudeProdGinUserAgent(ctx context.Context) string {
	if ginCtx := ginContextFromContext(ctx); ginCtx != nil && ginCtx.Request != nil {
		return ginCtx.GetHeader("User-Agent")
	}
	return ""
}

// checkSystemInstructionsProdCountTokens mirrors production
// checkSystemInstructionsWithSigningMode(payload, strictMode=false,
// experimentalCCHSigning=true, oauthMode=true, version, entrypoint, workload).
func checkSystemInstructionsProdCountTokens(payload []byte, version, entrypoint, workload string) []byte {
	if strings.TrimSpace(version) == "" {
		version = claudeCountTokensProdFallbackVersion
	}
	system := gjson.GetBytes(payload, "system")

	// Already injected (a real claude-cli request): only rewrite cc_version.
	firstText := gjson.GetBytes(payload, "system.0.text").String()
	if strings.HasPrefix(firstText, "x-anthropic-billing-header:") {
		if updatedText, changed := replaceBillingHeaderVersion(firstText, version); changed && updatedText != firstText {
			if updated, err := sjson.SetBytes(payload, "system.0.text", updatedText); err == nil {
				return updated
			}
		}
		return payload
	}

	var userSystemParts []string
	if system.IsArray() {
		system.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").String() == "text" {
				if txt := strings.TrimSpace(part.Get("text").String()); txt != "" {
					userSystemParts = append(userSystemParts, txt)
				}
			}
			return true
		})
	} else if system.Type == gjson.String && strings.TrimSpace(system.String()) != "" {
		userSystemParts = append(userSystemParts, strings.TrimSpace(system.String()))
	}
	if len(userSystemParts) > 0 {
		// oauthMode=true: production reduces forwarded third-party system context to a
		// fixed neutral reminder (sanitizeForwardedSystemPrompt).
		combined := claudeProdSanitizedForwardedSystemPrompt
		payload = prependToFirstUserMessageProd(payload, combined)
	}

	messageText, _ := firstNonMetaUserMessageText(payload)
	billingText := generateBillingHeaderProd(payload, true, version, messageText, entrypoint, workload)
	billingBlock := buildTextBlockProd(billingText)
	agentBlock := buildTextBlockProd(claudeCodeCLIIdentity)
	staticPrompt := strings.Join([]string{
		helps.ClaudeCodeIntro,
		helps.ClaudeCodeSystem,
		helps.ClaudeCodeDoingTasks,
		helps.ClaudeCodeToneAndStyle,
		helps.ClaudeCodeOutputEfficiency,
	}, "\n\n")
	staticBlock := buildTextBlockProd(staticPrompt)
	payload, _ = sjson.SetRawBytes(payload, "system", []byte("["+billingBlock+","+agentBlock+","+staticBlock+"]"))
	return payload
}

// claudeProdSanitizedForwardedSystemPrompt is production sanitizeForwardedSystemPrompt's
// fixed replacement text for any non-empty forwarded system prompt.
const claudeProdSanitizedForwardedSystemPrompt = `Use the available tools when needed to help with software engineering tasks.
Keep responses concise and focused on the user's request.
Prefer acting on the user's task over describing product-specific workflows.`

// generateBillingHeaderProd mirrors production generateBillingHeader.
func generateBillingHeaderProd(payload []byte, experimentalCCHSigning bool, version, messageText, entrypoint, workload string) string {
	if entrypoint == "" {
		entrypoint = "cli"
	}
	buildHash := computeFingerprint(messageText, version)
	workloadPart := ""
	if workload != "" {
		workloadPart = fmt.Sprintf(" cc_workload=%s;", workload)
	}
	if experimentalCCHSigning {
		return fmt.Sprintf("x-anthropic-billing-header: cc_version=%s.%s; cc_entrypoint=%s; cch=00000;%s", version, buildHash, entrypoint, workloadPart)
	}
	h := sha256.Sum256(payload)
	cch := hex.EncodeToString(h[:])[:5]
	return fmt.Sprintf("x-anthropic-billing-header: cc_version=%s.%s; cc_entrypoint=%s; cch=%s;%s", version, buildHash, entrypoint, cch, workloadPart)
}

// buildTextBlockProd mirrors production buildTextBlock(text, nil) (sjson encoding).
func buildTextBlockProd(text string) string {
	block, _ := sjson.SetBytes([]byte(`{"type":"text"}`), "text", text)
	return string(block)
}

// prependToFirstUserMessageProd mirrors production prependToFirstUserMessage.
func prependToFirstUserMessageProd(payload []byte, text string) []byte {
	messages := gjson.GetBytes(payload, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return payload
	}
	firstUserIdx := -1
	messages.ForEach(func(idx, msg gjson.Result) bool {
		if msg.Get("role").String() == "user" {
			firstUserIdx = int(idx.Int())
			return false
		}
		return true
	})
	if firstUserIdx < 0 {
		return payload
	}
	prefixBlock := fmt.Sprintf(`<system-reminder>
As you answer the user's questions, you can use the following context from the system:
%s

IMPORTANT: this context may or may not be relevant to your tasks. You should not respond to this context unless it is highly relevant to your task.
</system-reminder>
`, text)
	contentPath := fmt.Sprintf("messages.%d.content", firstUserIdx)
	content := gjson.GetBytes(payload, contentPath)
	if content.IsArray() {
		newBlock := fmt.Sprintf(`{"type":"text","text":%q}`, prefixBlock)
		var newArray string
		first := content.Get("0")
		switch {
		case content.Raw == "[]" || content.Raw == "":
			newArray = "[" + newBlock + "]"
		case first.Exists() && first.Get("type").String() == "tool_result":
			if trimmed := strings.TrimRight(content.Raw, " \t\r\n"); strings.HasSuffix(trimmed, "]") {
				newArray = trimmed[:len(trimmed)-1] + "," + newBlock + "]"
			} else {
				newArray = "[" + newBlock + "," + content.Raw[1:]
			}
		default:
			newArray = "[" + newBlock + "," + content.Raw[1:]
		}
		payload, _ = sjson.SetRawBytes(payload, contentPath, []byte(newArray))
	} else if content.Type == gjson.String {
		payload, _ = sjson.SetBytes(payload, contentPath, prefixBlock+content.String())
	}
	return payload
}

// applyClaudeCountTokensHeadersProd mirrors production applyClaudeHeaders(r, auth,
// apiKey, stream=false, extraBetas, cfg) for the OAuth/api.anthropic.com count_tokens
// request: Bearer auth, the fixed 7-beta floor UNIONed with the client's
// Anthropic-Beta and body betas, X-Stainless-Timeout and the rest of the managed
// protocol headers, and the stabilized device profile.
func applyClaudeCountTokensHeadersProd(r *http.Request, auth *cliproxyauth.Auth, apiKey string, extraBetas []string, cfg *config.Config, confirmedClaudeCode bool) {
	r.Header.Set("Authorization", "Bearer "+apiKey)
	r.Header.Set("Content-Type", "application/json")

	ginHeaders := ginHeadersFromContext(r.Context())
	deviceProfile := resolveClaudeDeviceProfileForRequest(r.Context(), auth, apiKey, ginHeaders, cfg)

	baseBetas := "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,mid-conversation-system-2026-04-07"
	betaSet := make(map[string]bool)
	for _, b := range strings.Split(baseBetas, ",") {
		betaSet[strings.TrimSpace(b)] = true
	}
	appendBeta := func(list string) {
		for _, b := range strings.Split(list, ",") {
			if name := strings.TrimSpace(b); name != "" && !betaSet[name] {
				betaSet[name] = true
				baseBetas += "," + name
			}
		}
	}
	if val := strings.TrimSpace(ginHeaders.Get("Anthropic-Beta")); val != "" {
		appendBeta(val)
	}
	for _, beta := range extraBetas {
		appendBeta(beta)
	}
	r.Header.Set("Anthropic-Beta", baseBetas)

	if helps.ClaudeWireHeaderOrderReplayEnabled(cfg) {
		misc.EnsureHeader(r.Header, ginHeaders, "Anthropic-Dangerous-Direct-Browser-Access", "true")
	}
	timeout := "600"
	if cfg != nil && cfg.ClaudeHeaderDefaults.Timeout != "" {
		timeout = cfg.ClaudeHeaderDefaults.Timeout
	}
	misc.EnsureHeader(r.Header, ginHeaders, "Anthropic-Version", "2023-06-01")
	r.Header.Set("X-App", "cli")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Stainless-Retry-Count", "0")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Stainless-Runtime", "node")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Stainless-Lang", "js")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Stainless-Timeout", timeout)
	misc.EnsureHeader(r.Header, ginHeaders, "X-Claude-Code-Session-Id", helps.CachedSessionID(apiKey))
	misc.EnsureHeader(r.Header, ginHeaders, "x-client-request-id", uuid.New().String())
	r.Header.Set("Connection", "keep-alive")
	r.Header.Set("Accept", "application/json")
	r.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	if helps.ClaudeDeviceProfileStabilizationEnabled(cfg) {
		// Production's stabilized profile UA is the client's own full UA, so its request
		// extension fields (workload/, agent-sdk/, request-phase/...) reach the wire; v8's
		// profile UA is normalized, so merge them back from the inbound UA.
		helps.ApplyClaudeDeviceProfileHeaders(r, deviceProfile, ginHeaders.Get("User-Agent"))
		helps.AlignClaudeDeviceProfileUserAgentSuffix(cfg, r, ginHeaders.Get("User-Agent"))
	} else {
		// Production legacy (stabilize-off) path forwards a genuine claude-cli UA and its
		// X-Stainless-* verbatim; v8 reaches the same through its confirmed-client branch.
		helps.ApplyClaudeLegacyDeviceHeaders(r, ginHeaders, cfg, confirmedClaudeCode, confirmedClaudeCode)
	}
	managedHeaderSnapshot := captureManagedHeaderSnapshot(r.Header, claudeManagedHeaderNames)
	util.ApplyCustomHeadersFromAttrs(r, authAttrs(auth))
	applyClaudeManagedHeaders(r, auth, managedHeaderSnapshot)
}
