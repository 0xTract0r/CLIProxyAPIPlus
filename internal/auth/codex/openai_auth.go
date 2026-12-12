// Package codex provides authentication and token management for OpenAI's Codex API.
// It handles the OAuth2 flow, including generating authorization URLs, exchanging
// authorization codes for tokens, and refreshing expired tokens. The package also
// defines data structures for storing and managing Codex authentication credentials.
package codex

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
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/utlsclient"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

// OAuth configuration constants for OpenAI Codex
const (
	// MERGE-DECISION: keep fork codex OAuth endpoints + codexOAuthUserAgent; merge
	// upstream's additive codexRefreshTimeout (used by the agreed RefreshTokens).
	AuthURL     = "https://auth.openai.com/oauth/authorize"
	TokenURL    = "https://auth.openai.com/oauth/token"
	ClientID    = "app_EMoamEEZ73f0CkXaXp7hrann"
	RedirectURI = "http://localhost:1455/auth/callback"

	// codexOAuthUserAgent mirrors codexUserAgent used by serving (defined in
	// internal/runtime/executor). OAuth token exchange/refresh has no inbound
	// client context, so it uses this constant to stay consistent with the serving
	// identity. Kept as a local copy because that constant is unexported and
	// importing the executor package here would create an import cycle.
	codexOAuthUserAgent = "codex-tui/0.135.0 (Mac OS 26.5.0; arm64) iTerm.app/3.6.10 (codex-tui; 0.135.0)"

	// codexRefreshTimeout bounds the codex OAuth refresh HTTP call (absorbed from
	// upstream; additive).
	codexRefreshTimeout = 30 * time.Second
)

// CodexAuth handles the OpenAI OAuth2 authentication flow.
// It manages the HTTP client and provides methods for generating authorization URLs,
// exchanging authorization codes for tokens, and refreshing access tokens.
type CodexAuth struct {
	// MERGE-DECISION: keep fork userAgent (uTLS/serving identity) + merge upstream
	// additive siwcAgentNameHint / refreshJournal fields.
	httpClient *http.Client
	// userAgent, when non-empty, is set on OAuth token exchange/refresh requests.
	// Only the bare-client constructors (NewCodexAuthWithProxyURL) populate it so
	// background token refresh presents the serving identity; the management-bound
	// client (NewCodexAuthWithHTTPClient) leaves it empty and relies on its own
	// managed-header transport.
	userAgent         string
	siwcAgentNameHint string
	refreshJournal    RefreshJournal
}

var codexRefreshGroup singleflight.Group

// NewCodexAuth creates a new CodexAuth service instance.
// It initializes an HTTP client with proxy settings from the provided configuration.
func NewCodexAuth(cfg *config.Config) *CodexAuth {
	return NewCodexAuthWithProxyURL(cfg, "")
}

// NewCodexAuthWithProxyURL creates a new CodexAuth service instance.
// proxyURL takes precedence over cfg.ProxyURL when non-empty.
func NewCodexAuthWithProxyURL(cfg *config.Config, proxyURL string) *CodexAuth {
	effectiveProxyURL := strings.TrimSpace(proxyURL)
	var sdkCfg config.SDKConfig
	agentNameHint := SIWCAgentNameHint
	if cfg != nil {
		sdkCfg = cfg.SDKConfig
		if effectiveProxyURL == "" {
			effectiveProxyURL = strings.TrimSpace(cfg.ProxyURL)
		}
		agentNameHint = cfg.Codex.EffectiveSignInWithChatGPTIdentifier()
	}
	sdkCfg.ProxyURL = effectiveProxyURL
	// MERGE-DECISION: keep fork uTLS refresh client + merge upstream additive
	// refreshJournal / siwcAgentNameHint fields.
	var journal RefreshJournal
	if cfg != nil && strings.TrimSpace(cfg.AuthDir) != "" {
		journal = &FileRefreshJournal{Dir: cfg.AuthDir}
	}
	// Anti-correlation (leak 03117a8e): OAuth token exchange/refresh must present
	// the SAME replicated codex-rs (Rust/rustls) ClientHello that serving uses for
	// the codex outbound path, not a Go-default TLS fingerprint. util.SetProxy is
	// kept only for the management/defensive path (NewCodexAuthWithHTTPClient); the
	// bare refresh client here uses the serving uTLS profile
	// (codex_rustls_native_v1), strict no-downgrade, HTTP/1.1 only, with the same
	// per-account proxy. timeout=0 preserves the prior context-governed behavior
	// (the bare client had no http.Client.Timeout).
	return &CodexAuth{
		httpClient:        utlsclient.NewOAuthRefreshUtlsHTTPClient(effectiveProxyURL, utlsclient.CodexRustlsClientHelloProfileID, 0),
		userAgent:         codexOAuthUserAgent,
		siwcAgentNameHint: agentNameHint,
		refreshJournal:    journal,
	}
}

// NewCodexAuthWithHTTPClient creates a CodexAuth with a caller-managed HTTP
// client. Management OAuth uses this to bind token exchange to the same
// account-scoped runtime transport and managed headers that will be persisted.
func NewCodexAuthWithHTTPClient(client *http.Client) *CodexAuth {
	if client == nil {
		client = util.SetProxy(nil, &http.Client{})
	}
	return &CodexAuth{httpClient: client}
}

// GenerateAuthURL creates the OAuth authorization URL with PKCE (Proof Key for Code Exchange).
// It constructs the URL with the necessary parameters, including the client ID,
// response type, redirect URI, scopes, and PKCE challenge.
func (o *CodexAuth) GenerateAuthURL(state string, pkceCodes *PKCECodes) (string, error) {
	if pkceCodes == nil {
		return "", fmt.Errorf("PKCE codes are required")
	}

	params := url.Values{
		"client_id":                  {ClientID},
		"response_type":              {"code"},
		"redirect_uri":               {RedirectURI},
		"scope":                      {"openid email profile offline_access"},
		"state":                      {state},
		"code_challenge":             {pkceCodes.CodeChallenge},
		"code_challenge_method":      {"S256"},
		"prompt":                     {"login"},
		"id_token_add_organizations": {"true"},
		"codex_cli_simplified_flow":  {"true"},
	}

	authURL := fmt.Sprintf("%s?%s", AuthURL, params.Encode())
	return authURL, nil
}

// ExchangeCodeForTokens exchanges an authorization code for access and refresh tokens.
// It performs an HTTP POST request to the OpenAI token endpoint with the provided
// authorization code and PKCE verifier.
func (o *CodexAuth) ExchangeCodeForTokens(ctx context.Context, code string, pkceCodes *PKCECodes) (*CodexAuthBundle, error) {
	return o.ExchangeCodeForTokensWithRedirect(ctx, code, RedirectURI, pkceCodes)
}

// ExchangeCodeForTokensWithRedirect exchanges an authorization code for tokens using
// a caller-provided redirect URI. This supports alternate auth flows such as device
// login while preserving the existing token parsing and storage behavior.
func (o *CodexAuth) ExchangeCodeForTokensWithRedirect(ctx context.Context, code, redirectURI string, pkceCodes *PKCECodes) (*CodexAuthBundle, error) {
	if pkceCodes == nil {
		return nil, fmt.Errorf("PKCE codes are required for token exchange")
	}
	if strings.TrimSpace(redirectURI) == "" {
		return nil, fmt.Errorf("redirect URI is required for token exchange")
	}

	// Prepare token exchange request
	data := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {ClientID},
		"code":          {code},
		"redirect_uri":  {strings.TrimSpace(redirectURI)},
		"code_verifier": {pkceCodes.CodeVerifier},
	}

	req, err := http.NewRequestWithContext(ctx, "POST", TokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to create token request: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if o.userAgent != "" {
		req.Header.Set("User-Agent", o.userAgent)
	}

	resp, err := o.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token exchange request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := readTokenResponseBody(resp)
	if err != nil {
		return nil, fmt.Errorf("failed to read token response: %w", err)
	}
	// log.Debugf("Token response: %s", string(body))

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token exchange failed: %s", summarizeTokenHTTPResponse(resp, body))
	}

	// Parse token response
	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}

	if err = json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("failed to parse token response: %w; %s", err, summarizeTokenHTTPResponse(resp, body))
	}

	// Extract account ID from ID token
	claims, err := ParseJWTToken(tokenResp.IDToken)
	if err != nil {
		log.Warnf("Failed to parse ID token: %v", err)
	}

	accountID := ""
	email := ""
	planType := DefaultPlanType
	if claims != nil {
		accountID = claims.GetAccountID()
		email = claims.GetUserEmail()
		planType = claims.GetPlanType()
	}

	// Create token data
	tokenData := CodexTokenData{
		IDToken:      tokenResp.IDToken,
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		AccountID:    accountID,
		Email:        email,
		PlanType:     planType,
		Expire:       time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}

	// Create auth bundle
	bundle := &CodexAuthBundle{
		TokenData:   tokenData,
		LastRefresh: time.Now().Format(time.RFC3339),
	}

	return bundle, nil
}

// RefreshTokens refreshes an access token using a refresh token.
// This method is called when an access token has expired. It makes a request to the
// token endpoint to obtain a new set of tokens.
func (o *CodexAuth) RefreshTokens(ctx context.Context, refreshToken string) (*CodexTokenData, error) {
	if refreshToken == "" {
		return nil, fmt.Errorf("refresh token is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	result, err, _ := codexRefreshGroup.Do(refreshToken, func() (interface{}, error) {
		refreshCtx, cancelRefresh := context.WithTimeout(context.WithoutCancel(ctx), codexRefreshTimeout)
		defer cancelRefresh()
		if errReadiness := codexRefreshReadiness(refreshCtx, "Codex"); errReadiness != nil {
			return nil, errReadiness
		}
		return journalRefresh(refreshCtx, o.journal(ctx), ClientID, refreshToken, func() (*CodexTokenData, error) {
			return o.refreshTokensSingleFlight(refreshCtx, refreshToken)
		}, decodeRefreshReceipt)
	})
	if err != nil {
		return nil, err
	}
	tokenData, ok := result.(*CodexTokenData)
	if !ok || tokenData == nil {
		return nil, fmt.Errorf("token refresh failed: invalid single-flight result")
	}
	return tokenData, nil
}

func (o *CodexAuth) refreshTokensSingleFlight(ctx context.Context, refreshToken string) (*CodexTokenData, error) {
	data := url.Values{
		"client_id":     {ClientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"scope":         {"openid profile email"},
	}

	req, errReq := http.NewRequestWithContext(ctx, "POST", TokenURL, strings.NewReader(data.Encode()))
	if errReq != nil {
		return nil, &RefreshPreSendError{Stage: "request-create", Cause: errReq}
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if o.userAgent != "" {
		req.Header.Set("User-Agent", o.userAgent)
	}

	resp, errDo := o.doRefreshRequest(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("token refresh response body close error: %v", errClose)
		}
	}()

	// MERGE-DECISION: keep fork cooling-aware refresh error handling
	// (readTokenResponseBody + summarizeTokenHTTPResponse).
	body, err := readTokenResponseBody(resp)
	if err != nil {
		return nil, fmt.Errorf("failed to read refresh response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token refresh failed: %s", summarizeTokenHTTPResponse(resp, body))
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}

	// MERGE-DECISION: keep fork json.Unmarshal decode (+ summarizeTokenHTTPResponse on error).
	// A 2xx response whose body cannot be decoded is an UNCERTAIN outcome, not a
	// rejection: the grant was sent and the server accepted it (status 200) but the
	// rotated tokens are unreadable, so the refresh may already have rotated the grant
	// server-side. Classify it as unknown so journalRefresh records a `stage` (not a
	// `rejected` code) and the credential is preserved without replaying a possibly
	// consumed grant — the uncertain-outcome replay guard that v8 merged the journal
	// for but left unwired in this constructor. The full diagnostic (incl.
	// summarizeTokenHTTPResponse) stays on the wrapped cause for logs;
	// RefreshOutcomeUnknownError.Error() exposes only the stage, never the body.
	if err = json.Unmarshal(body, &tokenResp); err != nil {
		return nil, &RefreshOutcomeUnknownError{Stage: "response-decode", Cause: fmt.Errorf("failed to parse refresh response: %w; %s", err, summarizeTokenHTTPResponse(resp, body))}
	}

	// Extract account ID from ID token
	claims, errParseJWT := ParseJWTToken(tokenResp.IDToken)
	if errParseJWT != nil {
		log.Warnf("Failed to parse refreshed ID token: %v", errParseJWT)
	}

	accountID := ""
	email := ""
	planType := DefaultPlanType
	if claims != nil {
		accountID = claims.GetAccountID()
		email = claims.Email
		planType = claims.GetPlanType()
	}

	return &CodexTokenData{
		IDToken:      tokenResp.IDToken,
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		AccountID:    accountID,
		Email:        email,
		PlanType:     planType,
		Expire:       time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}, nil
}

// CreateTokenStorage creates a new CodexTokenStorage from a CodexAuthBundle.
// It populates the storage struct with token data, user information, and timestamps.
func (o *CodexAuth) CreateTokenStorage(bundle *CodexAuthBundle) *CodexTokenStorage {
	planType := DefaultPlanType
	if bundle != nil && strings.TrimSpace(bundle.TokenData.PlanType) != "" {
		planType = strings.TrimSpace(bundle.TokenData.PlanType)
	}
	storage := &CodexTokenStorage{
		IDToken:      bundle.TokenData.IDToken,
		AccessToken:  bundle.TokenData.AccessToken,
		RefreshToken: bundle.TokenData.RefreshToken,
		AccountID:    bundle.TokenData.AccountID,
		LastRefresh:  bundle.LastRefresh,
		Email:        bundle.TokenData.Email,
		Expire:       bundle.TokenData.Expire,
		PlanType:     planType,
	}

	return storage
}

// RefreshTokensWithRetry refreshes tokens with a built-in retry mechanism.
// It attempts to refresh the tokens up to a specified maximum number of retries,
// with an exponential backoff strategy to handle transient network errors.
func (o *CodexAuth) RefreshTokensWithRetry(ctx context.Context, refreshToken string, maxRetries int) (*CodexTokenData, error) {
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
		if errors.Is(err, context.Canceled) || errors.Is(err, ErrSIWCRefreshDeferred) {
			return nil, err
		}
		if isNonRetryableRefreshErr(err) {
			log.Errorf("Token refresh attempt %d failed with non-retryable error: %v", attempt+1, err)
			return nil, err
		}

		lastErr = err
		if attempt+1 >= maxRetries {
			log.Errorf("Token refresh attempt %d failed: %v", attempt+1, err)
		} else {
			log.Warnf("Token refresh attempt %d failed: %v", attempt+1, err)
		}
	}

	return nil, fmt.Errorf("token refresh failed after %d attempts: %w", maxRetries, lastErr)
}

func isNonRetryableRefreshErr(err error) bool {
	if err == nil || IsRefreshPreSendError(err) {
		return false
	}
	if IsRefreshOutcomeUnknown(err) {
		return true
	}
	raw := strings.ToLower(err.Error())
	// MERGE-DECISION: keep fork cooling-aware isNonRetryableRefreshErr (normalized
	// refresh-token reuse detection) + fork token-response helpers defined below.
	// MERGE-REVIEW: fork=reuse-only non-retryable detection upstream=broader list
	// (expired / revoked / invalid_grant / invalid_client / 401). Kept fork to avoid
	// changing codex refresh retry/cooling classification behavior.
	if raw == "" {
		return false
	}
	normalized := strings.NewReplacer("-", "_", " ", "_").Replace(raw)
	if strings.Contains(normalized, "refresh_token_reused") || strings.Contains(normalized, "refresh_token_reuse") || strings.Contains(normalized, "refresh_token_already_used") {
		return true
	}
	return strings.Contains(normalized, "refresh") && strings.Contains(normalized, "already") && (strings.Contains(normalized, "used") || strings.Contains(normalized, "reuse"))
}

func summarizeTokenHTTPResponse(resp *http.Response, body []byte) string {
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

	preview := strings.TrimSpace(string(body))
	const maxPreview = 512
	if len(preview) > maxPreview {
		preview = preview[:maxPreview] + "...(truncated)"
	}
	if preview == "" {
		preview = "<empty>"
	} else {
		preview = strconv.QuoteToASCII(preview)
	}
	return fmt.Sprintf("status=%d content_type=%s content_encoding=%s body_preview=%s", status, contentType, contentEncoding, preview)
}

func readTokenResponseBody(resp *http.Response) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, fmt.Errorf("empty token response body")
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	encodings := tokenContentEncodings(resp.Header.Get("Content-Encoding"))
	if len(encodings) == 0 {
		return body, nil
	}

	decoded := body
	for i := len(encodings) - 1; i >= 0; i-- {
		decoded, err = decodeTokenResponseBody(decoded, encodings[i])
		if err != nil {
			return nil, err
		}
	}
	return decoded, nil
}

func tokenContentEncodings(value string) []string {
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

func decodeTokenResponseBody(body []byte, encoding string) ([]byte, error) {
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

// UpdateTokenStorage updates an existing CodexTokenStorage with new token data.
// This is typically called after a successful token refresh to persist the new credentials.
func (o *CodexAuth) UpdateTokenStorage(storage *CodexTokenStorage, tokenData *CodexTokenData) {
	if storage == nil || tokenData == nil {
		return
	}
	storage.IDToken = tokenData.IDToken
	storage.AccessToken = tokenData.AccessToken
	storage.RefreshToken = tokenData.RefreshToken
	storage.AccountID = tokenData.AccountID
	storage.LastRefresh = time.Now().Format(time.RFC3339)
	storage.Email = tokenData.Email
	storage.Expire = tokenData.Expire
	planType := DefaultPlanType
	if strings.TrimSpace(tokenData.PlanType) != "" {
		planType = strings.TrimSpace(tokenData.PlanType)
	}
	storage.PlanType = planType
}
