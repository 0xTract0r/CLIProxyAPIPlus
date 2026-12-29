// Package claude provides OAuth2 authentication functionality for Anthropic's Claude API.
// This package implements the complete OAuth2 flow with PKCE (Proof Key for Code Exchange)
// for secure authentication with Claude API, including token exchange, refresh, and storage.
package claude

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/utlsclient"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

// OAuth configuration constants for Claude/Anthropic
const (
	AuthURL = "https://claude.ai/oauth/authorize"
	// TokenURL is the authorization-code exchange and refresh endpoint.
	//
	// fork(anticorr) OAuth egress parity: production c6c3d3ab1 posts both the code
	// exchange and the refresh to api.anthropic.com (upstream ef5901c81). Upstream
	// 2959f9efb / f63a925d1 moved them to platform.claude.com (a different SNI and
	// proxy CONNECT target); that drift is reverted so token egress stays on the
	// host production uses. Guarded by a pattern_absent manifest entry.
	TokenURL        = "https://api.anthropic.com/v1/oauth/token"
	RefreshTokenURL = TokenURL
	ProfileURL      = "https://api.anthropic.com/api/oauth/profile"
	// RolesURL is the claude_cli role endpoint the native client queries right
	// after a successful token exchange, alongside the profile lookup.
	RolesURL         = "https://api.anthropic.com/api/oauth/claude_cli/roles"
	ClientID         = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	RedirectURI      = "http://localhost:54545/callback"
	ClaudeOAuthScope = "user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload"

	// keep-both: fork 的 backoff/UA 常量 + 上游新增 authorizeScope/refresh timeout 常量
	// fork(anticorr) device-version parity: claudeOAuthUserAgent 回到生产 c6c3d3ab1 的
	// 2.1.211，与无候选兜底 floor（helps.claudeNoCandidateFallbackUserAgent）lockstep
	// （TestClaudeOAuthUserAgentMatchesDeviceProfileFloor 守护）。
	// Native Claude Code includes the Console scope when authorizing a new login,
	// but production c6c3d3ab1 fixes the authorize scope to ClaudeOAuthScope (no
	// org:create_api_key). This constant is only used when OAuthIncludeCreateAPIKey
	// is explicitly enabled. Keep the established token refresh scope unchanged.
	claudeOAuthAuthorizeScope = "org:create_api_key " + ClaudeOAuthScope

	claudeRefreshMinBackoff       = 5 * time.Second
	claudeRefreshMaxBackoff       = 5 * time.Minute
	claudeRefreshTimeout          = 30 * time.Second
	claudeRefreshHandshakeTimeout = 10 * time.Second

	// claudeOAuthUserAgent mirrors the baseline User-Agent serving sends for a Claude
	// account with no stronger observation: the device high-water no-candidate
	// fallback floor (claudeNoCandidateFallbackUserAgent in
	// internal/runtime/executor/helps, exported as
	// helps.DefaultClaudeFingerprintUserAgent). OAuth token exchange/refresh has no
	// inbound client context, so it uses this baseline default to stay consistent
	// with the serving identity. Kept as a local copy because that constant is
	// unexported and importing the executor package here would create an import
	// cycle. This value MUST stay in lockstep with that fallback floor;
	// TestClaudeOAuthUserAgentMatchesDeviceProfileFloor guards the two against drift.
	//
	// fork(anticorr) device-version parity: production c6c3d3ab1 sends
	// "claude-cli/2.1.211 (external, cli)" here (its single floor constant). Upstream
	// b4e7dbd2c raised the detection floor to 2.1.321 and the merge carried that into
	// this lockstep copy, so a zero-high-water account's token refresh / code exchange
	// announced 2.1.321 while its serving requests (fallback floor) announced 2.1.211.
	// Accounts with a persisted high-water still raise it via WithUserAgent, exactly
	// as in production.
	claudeOAuthUserAgent = "claude-cli/2.1.211 (external, cli)"
)

const maxOAuthErrorBodyBytes = 512

var (
	claudeRefreshGroup singleflight.Group
	claudeRefreshMu    sync.Mutex
	claudeRefreshBlock = make(map[string]time.Time)
)

type refreshHTTPError struct {
	status    int
	message   string
	retryable bool
}

func (e *refreshHTTPError) Error() string {
	return fmt.Sprintf("token refresh failed with status %d: %s", e.status, e.message)
}

func (e *refreshHTTPError) Retryable() bool {
	return e != nil && e.retryable
}

func resetClaudeRefreshState() {
	claudeRefreshMu.Lock()
	defer claudeRefreshMu.Unlock()
	claudeRefreshBlock = make(map[string]time.Time)
	claudeRefreshGroup = singleflight.Group{}
}

func claudeRefreshBlockedUntil(refreshToken string) time.Time {
	claudeRefreshMu.Lock()
	defer claudeRefreshMu.Unlock()
	return claudeRefreshBlock[refreshToken]
}

func setClaudeRefreshBlockedUntil(refreshToken string, until time.Time) {
	claudeRefreshMu.Lock()
	defer claudeRefreshMu.Unlock()
	claudeRefreshBlock[refreshToken] = until
}

func clearClaudeRefreshBlockedUntil(refreshToken string) {
	claudeRefreshMu.Lock()
	defer claudeRefreshMu.Unlock()
	delete(claudeRefreshBlock, refreshToken)
}

func clampClaudeRefreshBackoff(d time.Duration) time.Duration {
	if d < claudeRefreshMinBackoff {
		return claudeRefreshMinBackoff
	}
	if d > claudeRefreshMaxBackoff {
		return claudeRefreshMaxBackoff
	}
	return d
}

func parseClaudeRetryAfter(resp *http.Response) time.Duration {
	if resp == nil {
		return claudeRefreshMinBackoff
	}
	if raw := strings.TrimSpace(resp.Header.Get("Retry-After")); raw != "" {
		if seconds, err := time.ParseDuration(raw + "s"); err == nil {
			return clampClaudeRefreshBackoff(seconds)
		}
		if when, err := http.ParseTime(raw); err == nil {
			return clampClaudeRefreshBackoff(time.Until(when))
		}
	}
	if raw := strings.TrimSpace(resp.Header.Get("Retry-After-Ms")); raw != "" {
		if ms, err := time.ParseDuration(raw + "ms"); err == nil {
			return clampClaudeRefreshBackoff(ms)
		}
	}
	return claudeRefreshMinBackoff
}

func isClaudeRefreshRetryable(err error) bool {
	var httpErr *refreshHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Retryable()
	}
	// A transport or response-decoding error is ambiguous: Anthropic may have
	// consumed the single-use refresh token even though the response was lost.
	// Retrying the same token can turn a transient network fault into
	// invalid_grant. Only explicit retryable HTTP responses are safe to replay.
	return false
}

// tokenResponse represents the response structure from Anthropic's OAuth token endpoint.
// It contains access token, refresh token, and associated user/organization information.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Organization struct {
		UUID string `json:"uuid"`
		Name string `json:"name"`
	} `json:"organization"`
	Account struct {
		UUID         string `json:"uuid"`
		EmailAddress string `json:"email_address"`
	} `json:"account"`
}

// OAuthProfile is the account identity returned by Anthropic's OAuth profile endpoint.
type OAuthProfile struct {
	Account struct {
		UUID  string `json:"uuid"`
		Email string `json:"email"`
	} `json:"account"`
	Organization struct {
		UUID string `json:"uuid"`
		Name string `json:"name"`
	} `json:"organization"`
}

// ClaudeAuth handles Anthropic OAuth2 authentication flow.
// It provides methods for generating authorization URLs, exchanging codes for tokens,
// and refreshing expired tokens using PKCE for enhanced security.
type ClaudeAuth struct {
	// keep-both: fork 的 userAgent（反关联身份）+ 上游的 authorizeScope（Console scope）
	httpClient *http.Client
	// userAgent is set on OAuth token exchange/refresh requests. All
	// constructors default it to claudeOAuthUserAgent so egress never falls
	// back to the Go net/http default ("Go-http-client/1.1"); callers that
	// know a per-account device-profile high-water User-Agent should raise it
	// via WithUserAgent so refresh matches that account's serving identity.
	userAgent      string
	authorizeScope string
}

func resolveClaudeAuthorizeScope(cfg *config.Config) string {
	// Production c6c3d3ab1 fixes the authorize scope to ClaudeOAuthScope with no
	// org:create_api_key. Only an explicit OAuthIncludeCreateAPIKey=true opts into
	// the native Claude Code Console scope; nil / unset / false stay production.
	if cfg != nil && cfg.Claude.OAuthIncludeCreateAPIKeyEnabled() {
		return claudeOAuthAuthorizeScope
	}
	return ClaudeOAuthScope
}

// NewClaudeAuth creates a new Anthropic authentication service.
// It initializes the OAuth HTTP client with a bounded standard transport. OAuth
// token exchange is a control-plane flow and should favor reliability and proxy
// correctness over browser-like ClientHello impersonation.
//
// Parameters:
//   - cfg: The application configuration containing proxy settings
//
// Returns:
//   - *ClaudeAuth: A new Claude authentication service instance
func NewClaudeAuth(cfg *config.Config) *ClaudeAuth {
	return NewClaudeAuthWithProxyURL(cfg, "")
}

// NewClaudeAuthWithProxyURL creates a new Anthropic authentication service with a proxy override.
// proxyURL takes precedence over cfg.ProxyURL when non-empty.
func NewClaudeAuthWithProxyURL(cfg *config.Config, proxyURL string) *ClaudeAuth {
	effectiveProxyURL := strings.TrimSpace(proxyURL)
	var sdkCfg *config.SDKConfig
	if cfg != nil {
		sdkCfgCopy := cfg.SDKConfig
		if effectiveProxyURL == "" {
			effectiveProxyURL = strings.TrimSpace(cfg.ProxyURL)
		}
		sdkCfgCopy.ProxyURL = effectiveProxyURL
		sdkCfg = &sdkCfgCopy
	} else if effectiveProxyURL != "" {
		sdkCfgCopy := config.SDKConfig{ProxyURL: effectiveProxyURL}
		sdkCfg = &sdkCfgCopy
	}

	// MERGE-DECISION: 保 fork 反关联 OAuth uTLS client（claude_cli_clienthello_v1，drop 上游 NewAnthropicHttpClient）；
	// 加性保留上游 authorizeScope（Console scope for new login）。
	// Anti-correlation (leak 03117a8e): OAuth token exchange/refresh must present
	// the SAME replicated claude-cli (Node/OpenSSL) ClientHello that serving uses
	// for api.anthropic.com, not a Go-default TLS fingerprint. NewAnthropicHttpClient
	// (Go-default transport) is kept only for the management/defensive path; the
	// bare refresh client here uses the serving uTLS profile (claude_cli_clienthello_v1),
	// strict no-downgrade, HTTP/1.1 only, with the same per-account proxy.
	proxyForUtls := ""
	if sdkCfg != nil {
		proxyForUtls = strings.TrimSpace(sdkCfg.ProxyURL)
	}
	return &ClaudeAuth{
		httpClient:     utlsclient.NewOAuthRefreshUtlsHTTPClient(proxyForUtls, utlsclient.ClaudeCLIClientHelloProfileID, anthropicHTTPClientTimeout),
		userAgent:      claudeOAuthUserAgent,
		authorizeScope: resolveClaudeAuthorizeScope(cfg),
	}
}

func NewClaudeAuthWithHTTPClient(client *http.Client) *ClaudeAuth {
	if client == nil {
		client = NewAnthropicHttpClient(nil)
	}
	return &ClaudeAuth{httpClient: client, userAgent: claudeOAuthUserAgent}
}

// WithUserAgent overrides the User-Agent sent on OAuth token exchange/refresh
// requests. Callers pass the account's persisted device-profile high-water
// User-Agent (see sdk/cliproxy/auth.ClaudeDeviceHighWaterFromMetadata) so a
// per-account refresh matches that account's serving identity instead of the
// generic baseline. An empty/whitespace-only userAgent leaves the existing
// value (the claudeOAuthUserAgent floor) untouched, so callers can call this
// unconditionally without risking a downgrade to an empty User-Agent.
func (o *ClaudeAuth) WithUserAgent(userAgent string) *ClaudeAuth {
	if strings.TrimSpace(userAgent) == "" {
		return o
	}
	o.userAgent = userAgent
	return o
}

// applyOAuthTokenEndpointHeaders stamps the production c6c3d3ab1 token-endpoint
// header set on the code exchange and the refresh POST: Content-Type and Accept
// application/json plus the account User-Agent when known. No Connection: close,
// no one-shot Close and no explicit Accept-Encoding, exactly as production.
func (o *ClaudeAuth) applyOAuthTokenEndpointHeaders(req *http.Request) {
	if req == nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if o != nil && o.userAgent != "" {
		req.Header.Set("User-Agent", o.userAgent)
	}
}

// applyOAuthControlPlaneHeaders stamps the native Claude Code 2.1.220 OAuth
// control-plane request shape on req. It is used only by the unwired profile /
// roles lookups (fetchOAuthControlPlaneJSON); token exchange and refresh use
// applyOAuthTokenEndpointHeaders (production shape). The native client drives these calls through axios, so the
// generic/default identity presents axios's User-Agent together with its fixed
// Accept-Encoding, Connection: close and a one-shot (Close) request.
//
// When a per-account claude-cli identity is known (o.userAgent set via the
// NewClaudeAuth* constructors or WithUserAgent), the request takes over that
// account's serving User-Agent instead of the generic axios default, and drops
// the explicit Accept-Encoding so the managed transport layer negotiates the
// account's real value. Response decoding keys off the response Content-Encoding,
// not this request header, so dropping it never loses the decode.
func (o *ClaudeAuth) applyOAuthControlPlaneHeaders(req *http.Request) {
	if req == nil {
		return
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "axios/1.15.2")
	req.Header.Set("Accept-Encoding", "gzip, compress, deflate, br")
	req.Header.Set("Connection", "close")
	req.Close = true
	if o != nil && strings.TrimSpace(o.userAgent) != "" {
		req.Header.Set("User-Agent", o.userAgent)
		req.Header.Del("Accept-Encoding")
	}
}

// fetchOAuthControlPlaneJSON issues an Axios-shaped OAuth control-plane GET and
// returns the decoded response body. label names the endpoint in error text.
func (o *ClaudeAuth) fetchOAuthControlPlaneJSON(ctx context.Context, endpoint, accessToken, label string) ([]byte, error) {
	if o == nil || o.httpClient == nil {
		return nil, fmt.Errorf("fetch Claude OAuth %s: HTTP client is nil", label)
	}
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, fmt.Errorf("fetch Claude OAuth %s: access token is empty", label)
	}
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if errRequest != nil {
		return nil, fmt.Errorf("create Claude OAuth %s request: %w", label, errRequest)
	}
	o.applyOAuthControlPlaneHeaders(req)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Cache-Control", "no-cache")

	resp, errDo := o.httpClient.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("fetch Claude OAuth %s: %w", label, errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("failed to close Claude OAuth %s response body: %v", label, errClose)
		}
	}()
	body, errRead := readClaudeOAuthResponseBody(resp)
	if errRead != nil {
		return nil, fmt.Errorf("read Claude OAuth %s response: %w", label, errRead)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("fetch Claude OAuth %s failed with status %d", label, resp.StatusCode)
	}
	return body, nil
}

// FetchOAuthProfile retrieves the account identity associated with an OAuth access token.
func (o *ClaudeAuth) FetchOAuthProfile(ctx context.Context, accessToken string) (*OAuthProfile, error) {
	body, errFetch := o.fetchOAuthControlPlaneJSON(ctx, ProfileURL, accessToken, "profile")
	if errFetch != nil {
		return nil, errFetch
	}
	var profile OAuthProfile
	if errUnmarshal := json.Unmarshal(body, &profile); errUnmarshal != nil {
		return nil, fmt.Errorf("parse Claude OAuth profile response: %w", errUnmarshal)
	}
	if strings.TrimSpace(profile.Account.UUID) == "" {
		return nil, fmt.Errorf("fetch Claude OAuth profile: response account UUID is empty")
	}
	return &profile, nil
}

// FetchOAuthRoles performs the claude_cli roles lookup the native client issues
// alongside the profile query after a token exchange. Only the request shape is
// covered by captured evidence, so the payload stays opaque and is returned raw
// instead of being decoded into a guessed structure.
func (o *ClaudeAuth) FetchOAuthRoles(ctx context.Context, accessToken string) (json.RawMessage, error) {
	body, errFetch := o.fetchOAuthControlPlaneJSON(ctx, RolesURL, accessToken, "claude_cli roles")
	if errFetch != nil {
		return nil, errFetch
	}
	if !json.Valid(body) {
		return nil, fmt.Errorf("parse Claude OAuth claude_cli roles response: body is not valid JSON")
	}
	return json.RawMessage(body), nil
}

// inspectOAuthAccount replays the login companion control-plane calls the native
// client makes within roughly 500ms of a successful token exchange: the account
// profile lookup followed by the claude_cli roles lookup. Both are advisory, so
// failures are logged and never fail the surrounding login.
//
// fork(anticorr) OAuth egress parity: NOT called from ExchangeCodeForTokens.
// Production c6c3d3ab1 issues exactly one request on login (the token POST) and
// never contacts /api/oauth/profile or /api/oauth/claude_cli/roles from the
// OAuth package. Upstream 2959f9efb / f63a925d1 added this replay; it is kept
// (unwired) so the "closer to a real client" question can be evaluated on its
// own, but wiring it back is a new first-party egress production never made.
// Guarded by a pattern_absent entry in fork-feature-manifest.tsv.
func (o *ClaudeAuth) inspectOAuthAccount(ctx context.Context, accessToken string) *OAuthProfile {
	profile, errProfile := o.FetchOAuthProfile(ctx, accessToken)
	if errProfile != nil {
		log.Warnf("fetch Claude OAuth profile after token exchange: %v", errProfile)
		profile = nil
	}
	if _, errRoles := o.FetchOAuthRoles(ctx, accessToken); errRoles != nil {
		log.Warnf("fetch Claude OAuth claude_cli roles after token exchange: %v", errRoles)
	}
	return profile
}

// GenerateAuthURL creates the OAuth authorization URL with PKCE.
// This method generates a secure authorization URL including PKCE challenge codes
// for the OAuth2 flow with Anthropic's API.
//
// Parameters:
//   - state: A random state parameter for CSRF protection
//   - pkceCodes: The PKCE codes for secure code exchange
//
// Returns:
//   - string: The complete authorization URL
//   - string: The state parameter for verification
//   - error: An error if PKCE codes are missing or URL generation fails
func (o *ClaudeAuth) GenerateAuthURL(state string, pkceCodes *PKCECodes) (string, string, error) {
	if pkceCodes == nil {
		return "", "", fmt.Errorf("PKCE codes are required")
	}

	// Default to the production c6c3d3ab1 scope (no org:create_api_key). A
	// config-resolved authorizeScope (set via NewClaudeAuth -> resolveClaudeAuthorizeScope)
	// overrides this, and only opts into the Console scope when explicitly enabled.
	scope := ClaudeOAuthScope
	if o != nil && o.authorizeScope != "" {
		scope = o.authorizeScope
	}

	params := url.Values{
		"code":                  {"true"},
		"client_id":             {ClientID},
		"response_type":         {"code"},
		"redirect_uri":          {RedirectURI},
		"scope":                 {scope},
		"code_challenge":        {pkceCodes.CodeChallenge},
		"code_challenge_method": {"S256"},
		"state":                 {state},
	}

	authURL := fmt.Sprintf("%s?%s", AuthURL, params.Encode())
	return authURL, state, nil
}

// parseCodeAndState extracts the authorization code and state from the callback response.
// It handles the parsing of the code parameter which may contain additional fragments.
//
// Parameters:
//   - code: The raw code parameter from the OAuth callback
//
// Returns:
//   - parsedCode: The extracted authorization code
//   - parsedState: The extracted state parameter if present
func (c *ClaudeAuth) parseCodeAndState(code string) (parsedCode, parsedState string) {
	splits := strings.Split(code, "#")
	parsedCode = splits[0]
	if len(splits) > 1 {
		parsedState = splits[1]
	}
	return
}

// ExchangeCodeForTokens exchanges authorization code for access tokens.
// This method implements the OAuth2 token exchange flow using PKCE for security.
// It sends the authorization code along with PKCE verifier to get access and refresh tokens.
//
// Parameters:
//   - ctx: The context for the request
//   - code: The authorization code received from OAuth callback
//   - state: The state parameter for verification
//   - pkceCodes: The PKCE codes for secure verification
//
// Returns:
//   - *ClaudeAuthBundle: The complete authentication bundle with tokens
//   - error: An error if token exchange fails
func (o *ClaudeAuth) ExchangeCodeForTokens(ctx context.Context, code, state string, pkceCodes *PKCECodes) (*ClaudeAuthBundle, error) {
	if pkceCodes == nil {
		return nil, fmt.Errorf("PKCE codes are required for token exchange")
	}
	newCode, newState := o.parseCodeAndState(code)

	// Prepare token exchange request.
	//
	// fork(anticorr) OAuth egress parity: production c6c3d3ab1 marshals a map, so
	// the wire body carries alphabetically sorted keys
	// (client_id, code, code_verifier, grant_type, redirect_uri, state). Upstream
	// 2959f9efb switched to a fixed-order struct; that body-byte drift is reverted.
	reqBody := map[string]interface{}{
		"code":          newCode,
		"state":         state,
		"grant_type":    "authorization_code",
		"client_id":     ClientID,
		"redirect_uri":  RedirectURI,
		"code_verifier": pkceCodes.CodeVerifier,
	}

	// A state fragment appended to the callback code takes precedence.
	if newState != "" {
		reqBody["state"] = newState
	}

	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body: %w", err)
	}

	// log.Debugf("Token exchange request: %s", string(jsonBody))

	req, err := http.NewRequestWithContext(ctx, "POST", TokenURL, strings.NewReader(string(jsonBody)))
	if err != nil {
		return nil, fmt.Errorf("failed to create token request: %w", err)
	}
	// Production c6c3d3ab1 token-endpoint header set (Content-Type, Accept
	// application/json, account User-Agent). The authorization-code exchange
	// carries no bearer token; the code itself authenticates it.
	o.applyOAuthTokenEndpointHeaders(req)

	resp, err := o.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token exchange request failed: %w", err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("failed to close response body: %v", errClose)
		}
	}()

	// MERGE-DECISION: 保 fork readOAuthTokenResponseBody（与 fork 请求路径配套），丢上游 readClaudeOAuthResponseBody
	body, err := readOAuthTokenResponseBody(resp)
	if err != nil {
		return nil, fmt.Errorf("failed to read token response: %w", err)
	}
	// log.Debugf("Token response: %s", string(body))

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token exchange failed with status %d: %s", resp.StatusCode, summarizeOAuthErrorBody(body))
	}
	// log.Debugf("Token response: %s", string(body))

	var tokenResp tokenResponse
	if err = json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("failed to parse token response: %w; %s", err, summarizeOAuthHTTPResponse(resp, body))
	}

	// Create token data.
	//
	// fork(anticorr) OAuth egress parity: identity comes from the token response
	// only. Production c6c3d3ab1 sends exactly one request on login (this token
	// POST); the upstream companion profile + claude_cli roles lookups
	// (inspectOAuthAccount) are intentionally not issued here.
	tokenData := ClaudeTokenData{
		AccessToken:      tokenResp.AccessToken,
		RefreshToken:     tokenResp.RefreshToken,
		Email:            tokenResp.Account.EmailAddress,
		AccountUUID:      tokenResp.Account.UUID,
		OrganizationUUID: tokenResp.Organization.UUID,
		OrganizationName: tokenResp.Organization.Name,
		Expire:           time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}

	// Create auth bundle.
	//
	// fork(anticorr) device-id parity: production c6c3d3ab1 writes NO
	// claude_device_ids on login. The device pool is pinned to the account's
	// salted SyntheticDeviceID by the serving preparer (ClaudeExecutor.
	// PrepareRequestAuth) on the first request, so seeding a random pool here only
	// pollutes the credential file before that correction. Leave DeviceIDs empty.
	bundle := &ClaudeAuthBundle{
		TokenData:   tokenData,
		LastRefresh: time.Now().Format(time.RFC3339),
	}

	return bundle, nil
}

func summarizeOAuthErrorBody(body []byte) string {
	summary := strings.TrimSpace(string(body))
	if summary == "" {
		return "<empty response body>"
	}
	summary = strings.ReplaceAll(summary, "\r", " ")
	summary = strings.ReplaceAll(summary, "\n", " ")
	if len(summary) > maxOAuthErrorBodyBytes {
		return summary[:maxOAuthErrorBodyBytes] + "..."
	}
	return summary
}

func summarizeOAuthHTTPResponse(resp *http.Response, body []byte) string {
	status := 0
	contentType := ""
	contentEncoding := ""
	if resp != nil {
		status = resp.StatusCode
		contentType = strings.TrimSpace(resp.Header.Get("Content-Type"))
		contentEncoding = strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	}
	if contentType == "" {
		contentType = "<empty>"
	}
	if contentEncoding == "" {
		contentEncoding = "<empty>"
	}
	preview := summarizeOAuthErrorBody(body)
	if preview != "<empty response body>" {
		preview = strconv.QuoteToASCII(preview)
	}
	return fmt.Sprintf("status=%d content_type=%s content_encoding=%s body_preview=%s", status, contentType, contentEncoding, preview)
}

func readOAuthTokenResponseBody(resp *http.Response) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, fmt.Errorf("empty token response body")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	encodings := oauthTokenContentEncodings(resp.Header.Get("Content-Encoding"))
	if len(encodings) == 0 {
		return body, nil
	}
	decoded := body
	for i := len(encodings) - 1; i >= 0; i-- {
		decoded, err = decodeOAuthTokenResponseBody(decoded, encodings[i])
		if err != nil {
			return nil, err
		}
	}
	return decoded, nil
}

func oauthTokenContentEncodings(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	encodings := make([]string, 0, len(parts))
	for _, part := range parts {
		encoding := strings.ToLower(strings.TrimSpace(part))
		if encoding == "" || encoding == "identity" {
			continue
		}
		encodings = append(encodings, encoding)
	}
	return encodings
}

func decodeOAuthTokenResponseBody(body []byte, encoding string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "gzip", "x-gzip":
		reader, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("decode gzip token response: %w", err)
		}
		defer func() {
			_ = reader.Close()
		}()
		return io.ReadAll(reader)
	case "br":
		return io.ReadAll(brotli.NewReader(bytes.NewReader(body)))
	case "zstd":
		reader, err := zstd.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("decode zstd token response: %w", err)
		}
		defer reader.Close()
		return io.ReadAll(reader)
	case "deflate":
		reader, err := zlib.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("decode deflate token response: %w", err)
		}
		defer func() {
			_ = reader.Close()
		}()
		return io.ReadAll(reader)
	default:
		return nil, fmt.Errorf("unsupported token response content-encoding %q", encoding)
	}
}

// RefreshTokens refreshes the access token using the refresh token.
// This method exchanges a valid refresh token for a new access token,
// extending the user's authenticated session.
//
// Parameters:
//   - ctx: The context for the request
//   - refreshToken: The refresh token to use for getting new access token
//
// Returns:
//   - *ClaudeTokenData: The new token data with updated access token
//   - error: An error if token refresh fails
func (o *ClaudeAuth) RefreshTokens(ctx context.Context, refreshToken string) (*ClaudeTokenData, error) {
	if refreshToken == "" {
		return nil, fmt.Errorf("refresh token is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if blockedUntil := claudeRefreshBlockedUntil(refreshToken); blockedUntil.After(time.Now()) {
		return nil, &refreshHTTPError{
			status:    http.StatusTooManyRequests,
			message:   fmt.Sprintf("refresh temporarily blocked until %s", blockedUntil.Format(time.RFC3339)),
			retryable: false,
		}
	}

	result, err, _ := claudeRefreshGroup.Do(refreshToken, func() (interface{}, error) {
		refreshCtx, cancelRefresh := context.WithTimeout(context.WithoutCancel(ctx), claudeRefreshTimeout)
		defer cancelRefresh()
		if errReadiness := claudeRefreshReadiness(refreshCtx); errReadiness != nil {
			return nil, errReadiness
		}
		refreshCtx = context.WithValue(refreshCtx, claudeRefreshHandshakeTimeoutContextKey{}, claudeRefreshHandshakeTimeout)
		return o.refreshTokensSingleFlight(refreshCtx, refreshToken)
	})
	if err != nil {
		return nil, err
	}
	tokenData, ok := result.(*ClaudeTokenData)
	if !ok || tokenData == nil {
		return nil, fmt.Errorf("token refresh failed: invalid single-flight result")
	}
	return tokenData, nil
}

func (o *ClaudeAuth) refreshTokensSingleFlight(ctx context.Context, refreshToken string) (*ClaudeTokenData, error) {
	if blockedUntil := claudeRefreshBlockedUntil(refreshToken); blockedUntil.After(time.Now()) {
		return nil, &refreshHTTPError{
			status:    http.StatusTooManyRequests,
			message:   fmt.Sprintf("refresh temporarily blocked until %s", blockedUntil.Format(time.RFC3339)),
			retryable: false,
		}
	}

	// fork(anticorr) OAuth egress parity: production c6c3d3ab1 sends exactly
	// {client_id, grant_type, refresh_token}. The upstream "scope" field is not
	// sent.
	reqBody := map[string]interface{}{
		"client_id":     ClientID,
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
	}

	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", RefreshTokenURL, strings.NewReader(string(jsonBody)))
	if err != nil {
		return nil, fmt.Errorf("failed to create refresh request: %w", err)
	}
	// Same production token-endpoint header set as the code exchange; the
	// per-account claude-cli identity (when known) is the User-Agent so refresh
	// matches that account's serving identity.
	o.applyOAuthTokenEndpointHeaders(req)

	resp, err := o.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token refresh request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// MERGE-DECISION: 保 fork readOAuthTokenResponseBody，丢上游 readClaudeOAuthResponseBody
	body, err := readOAuthTokenResponseBody(resp)
	if err != nil {
		return nil, fmt.Errorf("failed to read refresh response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		// MERGE-REVIEW: adopt upstream refreshHTTPError + 429 retry-after backoff while
		// keeping fork's bounded summarizeOAuthErrorBody to avoid logging huge OAuth bodies.
		message := summarizeOAuthErrorBody(body)
		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := parseClaudeRetryAfter(resp)
			setClaudeRefreshBlockedUntil(refreshToken, time.Now().Add(retryAfter))
			return nil, &refreshHTTPError{status: resp.StatusCode, message: message, retryable: false}
		}
		return nil, &refreshHTTPError{
			status:    resp.StatusCode,
			message:   message,
			retryable: resp.StatusCode >= http.StatusInternalServerError,
		}
	}

	// log.Debugf("Token response: %s", string(body))

	var tokenResp tokenResponse
	if err = json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("failed to parse token response: %w; %s", err, summarizeOAuthHTTPResponse(resp, body))
	}

	clearClaudeRefreshBlockedUntil(refreshToken)
	if strings.TrimSpace(tokenResp.RefreshToken) == "" {
		tokenResp.RefreshToken = refreshToken
	}
	// Identity comes from the refresh response account block only.
	//
	// fork(anticorr) OAuth egress parity: production c6c3d3ab1 sends exactly one
	// request per refresh (this token POST) and never follows it with GET
	// /api/oauth/profile. The upstream follow-up FetchOAuthProfile was an extra
	// first-party egress on every background/reauth refresh; it is not issued here
	// (FetchOAuthProfile itself is kept for separate evaluation). Guarded by a
	// pattern_absent entry in fork-feature-manifest.tsv.
	return &ClaudeTokenData{
		AccessToken:      tokenResp.AccessToken,
		RefreshToken:     tokenResp.RefreshToken,
		Email:            tokenResp.Account.EmailAddress,
		AccountUUID:      tokenResp.Account.UUID,
		OrganizationUUID: tokenResp.Organization.UUID,
		OrganizationName: tokenResp.Organization.Name,
		Expire:           time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}, nil
}

// CreateTokenStorage creates a new ClaudeTokenStorage from auth bundle and user info.
// This method converts the authentication bundle into a token storage structure
// suitable for persistence and later use.
//
// Parameters:
//   - bundle: The authentication bundle containing token data
//
// Returns:
//   - *ClaudeTokenStorage: A new token storage instance
func (o *ClaudeAuth) CreateTokenStorage(bundle *ClaudeAuthBundle) *ClaudeTokenStorage {
	storage := &ClaudeTokenStorage{
		AccessToken:      bundle.TokenData.AccessToken,
		RefreshToken:     bundle.TokenData.RefreshToken,
		LastRefresh:      bundle.LastRefresh,
		Email:            bundle.TokenData.Email,
		AccountUUID:      bundle.TokenData.AccountUUID,
		OrganizationUUID: bundle.TokenData.OrganizationUUID,
		OrganizationName: bundle.TokenData.OrganizationName,
		DeviceIDs:        append([]string(nil), bundle.DeviceIDs...),
		Expire:           bundle.TokenData.Expire,
	}

	return storage
}

// RefreshTokensWithRetry refreshes tokens with automatic retry logic.
// This method implements exponential backoff retry logic for token refresh operations,
// providing resilience against temporary network or service issues.
//
// Parameters:
//   - ctx: The context for the request
//   - refreshToken: The refresh token to use
//   - maxRetries: The maximum number of retry attempts
//
// Returns:
//   - *ClaudeTokenData: The refreshed token data
//   - error: An error if all retry attempts fail
func (o *ClaudeAuth) RefreshTokensWithRetry(ctx context.Context, refreshToken string, maxRetries int) (*ClaudeTokenData, error) {
	if maxRetries <= 0 {
		maxRetries = 1
	}
	var lastErr error

	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			// Wait before retry
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}

		tokenData, err := o.RefreshTokens(ctx, refreshToken)
		if err == nil {
			return tokenData, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, ErrClaudeRefreshDeferred) {
			return nil, err
		}

		lastErr = err
		log.Warnf("Token refresh attempt %d failed: %v", attempt+1, err)
		if !isClaudeRefreshRetryable(err) {
			break
		}
	}

	return nil, fmt.Errorf("token refresh failed after %d attempts: %w", maxRetries, lastErr)
}

// UpdateTokenStorage updates an existing token storage with new token data.
// This method refreshes the token storage with newly obtained access and refresh tokens,
// updating timestamps and expiration information.
//
// Parameters:
//   - storage: The existing token storage to update
//   - tokenData: The new token data to apply
func (o *ClaudeAuth) UpdateTokenStorage(storage *ClaudeTokenStorage, tokenData *ClaudeTokenData) {
	storage.AccessToken = tokenData.AccessToken
	storage.RefreshToken = tokenData.RefreshToken
	storage.LastRefresh = time.Now().Format(time.RFC3339)
	if tokenData.Email != "" {
		storage.Email = tokenData.Email
	}
	if tokenData.AccountUUID != "" {
		storage.AccountUUID = tokenData.AccountUUID
	}
	if tokenData.OrganizationUUID != "" {
		storage.OrganizationUUID = tokenData.OrganizationUUID
	}
	if tokenData.OrganizationName != "" {
		storage.OrganizationName = tokenData.OrganizationName
	}
	storage.Expire = tokenData.Expire
}
