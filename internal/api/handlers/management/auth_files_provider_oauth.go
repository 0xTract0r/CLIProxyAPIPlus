package management

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kimi"
	metaauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/meta"
	xaiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

type codexOAuthService interface {
	GenerateAuthURL(state string, pkceCodes *codex.PKCECodes) (string, error)
	ExchangeCodeForTokens(ctx context.Context, code string, pkceCodes *codex.PKCECodes) (*codex.CodexAuthBundle, error)
	CreateTokenStorage(bundle *codex.CodexAuthBundle) *codex.CodexTokenStorage
}

type antigravityOAuthService interface {
	BuildAuthURL(state, redirectURI string) string
	ExchangeCodeForTokens(ctx context.Context, code, redirectURI string) (*antigravity.TokenResponse, error)
	FetchUserInfo(ctx context.Context, accessToken string) (string, error)
	FetchProjectID(ctx context.Context, accessToken string) (string, error)
}

type claudeOAuthService interface {
	GenerateAuthURL(state string, pkceCodes *claude.PKCECodes) (string, string, error)
	ExchangeCodeForTokens(ctx context.Context, code, state string, pkceCodes *claude.PKCECodes) (*claude.ClaudeAuthBundle, error)
	CreateTokenStorage(bundle *claude.ClaudeAuthBundle) *claude.ClaudeTokenStorage
}

type kimiOAuthService interface {
	StartDeviceFlow(ctx context.Context) (*kimi.DeviceCodeResponse, error)
	WaitForAuthorization(ctx context.Context, deviceCode *kimi.DeviceCodeResponse) (*kimi.KimiAuthBundle, error)
	CreateTokenStorage(bundle *kimi.KimiAuthBundle) *kimi.KimiTokenStorage
}

type xaiOAuthService interface {
	StartDeviceFlow(ctx context.Context) (*xaiauth.DeviceCodeResponse, error)
	WaitForAuthorization(ctx context.Context, dc *xaiauth.DeviceCodeResponse) (*xaiauth.AuthBundle, error)
	CreateTokenStorage(bundle *xaiauth.AuthBundle) *xaiauth.TokenStorage
}

type metaOAuthService interface {
	StartDeviceFlow(ctx context.Context) (*metaauth.DeviceCodeResponse, error)
	WaitForAuthorization(ctx context.Context, dc *metaauth.DeviceCodeResponse) (*metaauth.MetaAuthBundle, error)
	CreateTokenStorage(bundle *metaauth.MetaAuthBundle) *metaauth.MetaTokenStorage
}

var (
	newClaudeOAuthService = func(cfg *config.Config, proxyURL string) claudeOAuthService {
		return claude.NewClaudeAuthWithProxyURL(cfg, proxyURL)
	}
	newKimiOAuthService = func(cfg *config.Config, domain string) kimiOAuthService {
		return kimi.NewKimiAuthWithDomain(cfg, domain)
	}
	newXAIOAuthService = func(cfg *config.Config, proxyURL string) xaiOAuthService {
		return xaiauth.NewXAIAuthWithProxyURL(cfg, proxyURL)
	}
	newMetaOAuthService = func(cfg *config.Config, proxyURL string) metaOAuthService {
		return metaauth.NewMetaAuthWithProxyURL(cfg, proxyURL)
	}
)

func bindOAuthSessionTarget(c *gin.Context, state string, respPayload gin.H) (oauthRecoveryTarget, bool) {
	sessionTarget, hasSessionTarget := oauthSessionTargetFromContext(c)
	if !hasSessionTarget {
		return oauthRecoveryTarget{}, false
	}
	SetOAuthSessionTarget(state, sessionTarget)
	if respPayload != nil {
		respPayload["target_auth_id"] = sessionTarget.AuthID
	}
	return sessionTarget, true
}

// oauthSessionIsTargeted reports whether a v8 targeted re-login target was bound
// to this session (via bindOAuthSessionTarget). A device/callback flow uses it to
// decide between the new-account save path and the target-pinned save path that
// rejects a mismatched account/organization/email and updates the target file in
// place (防串号：绝不把别的账号凭证写进目标账号文件).
func oauthSessionIsTargeted(state string) bool {
	target, ok := GetOAuthSessionTarget(state)
	return ok && strings.TrimSpace(target.AuthID) != ""
}

func (h *Handler) RequestAnthropicToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Claude authentication...")

	// Fork (fix-oauth-egress-anticorr): a card re-auth (auth_name) exchanges the
	// code through the TARGET account's proxy and identity. A missing target or a
	// target without a usable proxy is rejected here, before any session or
	// outbound connection exists.
	targetAuth, targetAuthName, errTarget := h.resolveOAuthReauthTarget(c, "claude")
	if errTarget != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errTarget.Error()})
		return
	}

	// Fork (honor targeted OAuth re-login, #7204): a v8 targeted re-login (body
	// name / auth_index, no v0 auth_name) runs a dedicated flow that binds the
	// exchange to the mockable newClaudeOAuthService seam and pins the save to the
	// session target with account_uuid / organization_uuid / email identity
	// matching (防串号). The v0 auth_name re-auth and the new-account egress-gated
	// flow below are left byte-for-byte unchanged.
	if sessionTarget, hasSessionTarget := oauthSessionTargetFromContext(c); hasSessionTarget && targetAuth == nil {
		h.requestAnthropicTokenV8Targeted(c, ctx, sessionTarget)
		return
	}

	// Parse the optional account setup (note / proxy_url); an invalid proxy_url is a 400.
	setup, errSetup := parseOAuthAccountSetupFromRequest(c)
	if errSetup != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errSetup.Error()})
		return
	}
	// Fork (session-scoped proxy #6973 bridge): StartOAuthV8 parks a body-scoped
	// proxy_url in the gin context. Read it before the egress guard / transport
	// wiring so a body proxy reaches the real token exchange dial.
	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)

	// MERGE-DECISION: keep fork account-proxy+identity+failclose
	// Per-account exchange identity from an explicit account setup (legacy query
	// route) or a re-auth target, resolved BEFORE folding in the session proxy so a
	// pure v8 session-proxy login keeps the claude-cli uTLS factory path.
	exchangeAuth := targetAuth
	if exchangeAuth == nil && setup != nil {
		exchangeAuth = h.prepareOAuthSetupRuntimeAuth("claude", setup)
	}

	if targetAuth != nil {
		// A re-auth keeps the target's own proxy / note; setup fields are ignored.
		setup = nil
	} else {
		// The v8 body session proxy is this new account's own proxy: persist it and
		// let the egress fail-close guard see it (never mistaken for "no proxy").
		setup = oauthSetupWithSessionProxy(setup, sessionProxyURL)
		if errEgress := h.checkOAuthStartEgress(setup); errEgress != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errEgress.Error()})
			return
		}
	}

	// Generate PKCE codes
	pkceCodes, err := claude.GeneratePKCECodes()
	if err != nil {
		log.Errorf("Failed to generate PKCE codes: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}

	// Generate random state parameter
	state, err := claude.GenerateState()
	if err != nil {
		log.Errorf("Failed to generate state parameter: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	// MERGE-DECISION: keep fork account-proxy+identity+failclose
	// Initialize Claude auth service. A re-auth binds the exchange to the target
	// account; a new-account setup synthesizes a temporary account identity so the
	// exchange uses that account's own proxy. A pure v8 session-proxy login
	// exchanges over that session proxy with the claude-cli uTLS ClientHello
	// (claude.NewClaudeAuth(cfg) resolves cfg.ProxyURL into the same uTLS refresh
	// client). Neither falls back to the core global proxy or a direct connection;
	// only a request with no proxy anywhere (already gated above) uses
	// claude.NewClaudeAuth(h.cfg).
	anthropicAuth := h.newClaudeOAuthAuth(ctx, exchangeAuth)
	if exchangeAuth == nil && strings.TrimSpace(sessionProxyURL) != "" {
		anthropicAuth = claude.NewClaudeAuth(cfg)
	}
	oauthTransportSummary := h.claudeOAuthTransportSummary(exchangeAuth)

	// Generate authorization URL (then override redirect_uri to reuse server port)
	authURL, state, err := anthropicAuth.GenerateAuthURL(state, pkceCodes)
	if err != nil {
		log.Errorf("Failed to generate authorization URL: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	RegisterOAuthSessionWithProxy(state, "anthropic", sessionProxyURL)
	respPayload := gin.H{"status": "ok", "url": authURL, "state": state}
	bindOAuthSessionTarget(c, state, respPayload)

	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/anthropic/callback")
		if errTarget != nil {
			log.WithError(errTarget).Error("failed to compute anthropic callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarder(anthropicCallbackPort, "anthropic", targetURL); errStart != nil {
			log.WithError(errStart).Error("failed to start anthropic callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(anthropicCallbackPort, forwarder)
		}

		// Helper: wait for callback file
		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-anthropic-%s.oauth", state))
		waitForFile := func(path string, timeout time.Duration) (map[string]string, error) {
			deadline := time.Now().Add(timeout)
			for {
				if !IsOAuthSessionPending(state, "anthropic") {
					return nil, errOAuthSessionNotPending
				}
				if time.Now().After(deadline) {
					SetOAuthSessionError(state, "Timeout waiting for OAuth callback")
					return nil, fmt.Errorf("timeout waiting for OAuth callback")
				}
				if m, okRead := readOAuthCallbackFile(path); okRead {
					return m, nil
				}
				time.Sleep(500 * time.Millisecond)
			}
		}

		fmt.Println("Waiting for authentication callback...")
		// Wait up to 5 minutes
		resultMap, errWait := waitForFile(waitFile, 5*time.Minute)
		if errWait != nil {
			if errors.Is(errWait, errOAuthSessionNotPending) {
				return
			}
			authErr := claude.NewAuthenticationError(claude.ErrCallbackTimeout, errWait)
			log.Error(claude.GetUserFriendlyMessage(authErr))
			return
		}
		if errStr := resultMap["error"]; errStr != "" {
			oauthErr := claude.NewOAuthError(errStr, "", http.StatusBadRequest)
			log.Error(claude.GetUserFriendlyMessage(oauthErr))
			SetOAuthSessionError(state, "Bad request")
			return
		}
		if resultMap["state"] != state {
			authErr := claude.NewAuthenticationError(claude.ErrInvalidState, fmt.Errorf("expected %s, got %s", state, resultMap["state"]))
			log.Error(claude.GetUserFriendlyMessage(authErr))
			SetOAuthSessionError(state, "State code error")
			return
		}

		// Parse code (Claude may append state after '#')
		rawCode := resultMap["code"]
		code := strings.Split(rawCode, "#")[0]

		// Exchange code for tokens. The exchange is bounded and retried on
		// transient proxy/network errors; remote Management Center users paste the
		// callback URL manually, so a stuck proxy would otherwise hang the UI.
		safeState := maskOAuthStateForLog(state)
		log.WithFields(log.Fields{
			"state":             safeState,
			"auth_name":         safeAuthNameForLog(targetAuthName),
			"proxy_source":      oauthTransportSummary["proxy_source"],
			"transport_profile": oauthTransportSummary["transport_profile"],
			"tls_profile":       oauthTransportSummary["tls_profile"],
		}).Info("Claude OAuth callback received; starting token exchange")
		exchangeCtx, exchangeCancel := context.WithTimeout(ctx, anthropicOAuthExchangeTimeout)
		if !SetOAuthSessionCancel(state, exchangeCancel) {
			exchangeCancel()
			return
		}
		bundle, errExchange := exchangeClaudeOAuthWithRetry(exchangeCtx, anthropicAuth, code, state, pkceCodes, safeState, targetAuthName)
		if errExchange != nil && targetAuth != nil && isRetriableClaudeOAuthExchangeError(errExchange) {
			// Last resort for a re-auth: the plain claude-cli OAuth client over the
			// SAME account proxy (never the global proxy, never direct).
			if fallbackAuth := h.newClaudeOAuthAccountProxyFallbackAuth(targetAuth); fallbackAuth != nil {
				log.WithFields(log.Fields{
					"state":        safeState,
					"auth_name":    safeAuthNameForLog(targetAuthName),
					"proxy_source": "account",
				}).Warn("Claude OAuth exchange failed before an upstream response; retrying with the standard OAuth client over the same account proxy")
				bundle, errExchange = exchangeClaudeOAuthWithRetry(exchangeCtx, fallbackAuth, code, state, pkceCodes, safeState, targetAuthName)
			}
		}
		exchangeCtxErr := exchangeCtx.Err()
		exchangeCancel()
		if errExchange != nil {
			authErr := claude.NewAuthenticationError(claude.ErrCodeExchangeFailed, errExchange)
			// MERGE-DECISION: keep fork account-proxy+identity+failclose
			log.Errorf("Failed to exchange authorization code for tokens: %v", authErr)
			switch {
			case errors.Is(errExchange, context.DeadlineExceeded) || errors.Is(exchangeCtxErr, context.DeadlineExceeded):
				SetOAuthSessionError(state, fmt.Sprintf("Claude OAuth token exchange timed out after %s", anthropicOAuthExchangeTimeout))
			case errors.Is(errExchange, context.Canceled) || errors.Is(exchangeCtxErr, context.Canceled):
				SetOAuthSessionError(state, "Claude OAuth token exchange was cancelled")
			default:
				SetOAuthSessionError(state, oauthSessionErrorWithCause("Failed to exchange authorization code for tokens", errExchange))
			}
			return
		}
		log.WithFields(log.Fields{
			"state": safeState,
			"email": maskEmailForLog(tokenStorageEmailForLog(bundle)),
		}).Info("Claude OAuth token exchange completed")

		// A card re-auth may only write the target's credential file when the
		// browser login was the target account; otherwise nothing is persisted
		// and no in-memory auth is touched.
		if errIdentity := verifyClaudeReauthIdentity(targetAuth, tokenStorageEmailForLog(bundle)); errIdentity != nil {
			log.WithFields(log.Fields{
				"state":     safeState,
				"auth_name": safeAuthNameForLog(targetAuthName),
			}).Warnf("Claude OAuth re-auth rejected: %v", errIdentity)
			SetOAuthSessionError(state, errIdentity.Error())
			return
		}

		// Create token storage. A re-auth keeps the target's ID, file name,
		// proxy_url, note and scheduling metadata.
		tokenStorage := anthropicAuth.CreateTokenStorage(bundle)
		// MERGE-DECISION: keep fork account-proxy+identity+failclose (card seed +
		// saveTokenRecord preserving target id/proxy_url/note/scheduling)
		record := buildClaudeOAuthTokenRecord(targetAuth, tokenStorage)
		// Carry the setup managed-header seed and proxy_url into the persisted
		// record so a new account never lands with an empty proxy_url.
		copyOAuthSetupSeed(record, exchangeAuth)
		h.applyOAuthAccountSetupToRecord(record, setup)
		if errGuard := guardOAuthSessionPendingForSave(state, "anthropic"); errGuard != nil {
			return
		}
		savedPath, errSave := h.saveTokenRecord(ctx, record)
		if errSave != nil {
			log.Errorf("Failed to save authentication tokens: %v", errSave)
			SetOAuthSessionError(state, "Failed to save authentication tokens")
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		if bundle.APIKey != "" {
			fmt.Println("API key obtained and saved")
		}
		fmt.Println("You can now use Claude services through this CLI")
		CompleteOAuthSessionWithRecord(state, savedPath, record)
	}()

	c.JSON(200, respPayload)
}

// requestAnthropicTokenV8Targeted handles a v8 targeted Claude re-login (body
// name / auth_index). It differs from the v0 auth_name re-auth only in the tested
// v8 path: the exchange is built through the mockable newClaudeOAuthService seam,
// and the final save is pinned to the session target by
// commitAndCompleteBuiltinOAuthSession, which rejects any login whose
// account_uuid / organization_uuid / email does not match the target and updates
// the target credential in place. This is defense-in-depth against writing one
// account's fresh tokens into another account's file; it never relaxes the v0 /
// new-account egress fail-close, which stay intact in RequestAnthropicToken.
func (h *Handler) requestAnthropicTokenV8Targeted(c *gin.Context, ctx context.Context, sessionTarget oauthRecoveryTarget) {
	// The exchange keeps the target account's own proxy; a body proxy_url (if any)
	// takes precedence. A re-login is not a new account, so the new-account egress
	// gate does not apply, but the exchange still travels the target's proxy when
	// one is configured (never a fabricated direct egress for a known account).
	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	effectiveProxyURL := strings.TrimSpace(sessionProxyURL)
	if effectiveProxyURL == "" && h.authManager != nil {
		if targetAuthRecord, okTarget := h.authManager.GetByID(sessionTarget.AuthID); okTarget && targetAuthRecord != nil {
			effectiveProxyURL = strings.TrimSpace(authProxyURL(targetAuthRecord))
		}
	}
	cfg := h.oauthConfigWithProxy(effectiveProxyURL)
	anthropicAuth := newClaudeOAuthService(cfg, effectiveProxyURL)

	pkceCodes, err := claude.GeneratePKCECodes()
	if err != nil {
		log.Errorf("Failed to generate PKCE codes: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}
	state, err := claude.GenerateState()
	if err != nil {
		log.Errorf("Failed to generate state parameter: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	authURL, state, err := anthropicAuth.GenerateAuthURL(state, pkceCodes)
	if err != nil {
		log.Errorf("Failed to generate authorization URL: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	RegisterOAuthSessionWithProxy(state, "anthropic", effectiveProxyURL)
	respPayload := gin.H{"status": "ok", "url": authURL, "state": state}
	bindOAuthSessionTarget(c, state, respPayload)

	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/anthropic/callback")
		if errTarget != nil {
			log.WithError(errTarget).Error("failed to compute anthropic callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarder(anthropicCallbackPort, "anthropic", targetURL); errStart != nil {
			log.WithError(errStart).Error("failed to start anthropic callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(anthropicCallbackPort, forwarder)
		}

		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-anthropic-%s.oauth", state))
		deadline := time.Now().Add(5 * time.Minute)
		var resultMap map[string]string
		for {
			if !IsOAuthSessionPending(state, "anthropic") {
				return
			}
			if time.Now().After(deadline) {
				SetOAuthSessionError(state, "Timeout waiting for OAuth callback")
				return
			}
			if m, okRead := readOAuthCallbackFile(waitFile); okRead {
				resultMap = m
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if errStr := resultMap["error"]; errStr != "" {
			SetOAuthSessionError(state, "Bad request")
			return
		}
		if resultMap["state"] != state {
			SetOAuthSessionError(state, "State code error")
			return
		}
		code := strings.Split(resultMap["code"], "#")[0]

		exchangeCtx, exchangeCancel := context.WithTimeout(ctx, anthropicOAuthExchangeTimeout)
		if !SetOAuthSessionCancel(state, exchangeCancel) {
			exchangeCancel()
			return
		}
		bundle, errExchange := anthropicAuth.ExchangeCodeForTokens(exchangeCtx, code, state, pkceCodes)
		exchangeCancel()
		if errExchange != nil {
			SetOAuthSessionError(state, oauthSessionErrorWithCause("Failed to exchange authorization code for tokens", errExchange))
			return
		}

		// Build the record from the FRESH login tokens only (identity read from the
		// login's own storage), so commitAndCompleteBuiltinOAuthSession matches the
		// authenticated account against the session target instead of the target
		// against itself. The target's proxy is re-applied via effectiveProxyURL.
		tokenStorage := anthropicAuth.CreateTokenStorage(bundle)
		record := buildClaudeOAuthTokenRecord(nil, tokenStorage)
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "anthropic", effectiveProxyURL, record, "Failed to save authentication tokens", false)
		if !okSaved {
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		if bundle.APIKey != "" {
			fmt.Println("API key obtained and saved")
		}
		fmt.Println("You can now use Claude services through this CLI")
	}()

	c.JSON(200, respPayload)
}

func (h *Handler) RequestCodexToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Codex authentication...")

	// Fork (fix-oauth-egress-anticorr): a card re-auth (auth_name) exchanges the
	// code through the TARGET account's proxy and identity; a missing target or a
	// target without a usable proxy is rejected before any outbound connection.
	targetAuth, targetAuthName, errTarget := h.resolveOAuthReauthTarget(c, "codex")
	if errTarget != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errTarget.Error()})
		return
	}

	// Parse the optional account setup (note / proxy_url); an invalid proxy_url is a 400.
	setup, errSetup := parseOAuthAccountSetupFromRequest(c)
	if errSetup != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errSetup.Error()})
		return
	}
	// Fork (session-scoped proxy #6973 bridge): StartOAuthV8 parks a body-scoped
	// proxy_url in the gin context. cfg carries it so the exchange dials through
	// that proxy (not the core global proxy / direct).
	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)

	// MERGE-DECISION: keep fork account-proxy+identity+failclose
	// Per-account exchange identity from an explicit account setup (legacy query
	// route) or a re-auth target, resolved BEFORE folding in the session proxy so a
	// pure v8 session-proxy login keeps the codex-rs uTLS factory path
	// (newCodexOAuthService(cfg) builds the codex-rs uTLS client over cfg.ProxyURL).
	setupAuth := targetAuth
	if setupAuth == nil && setup != nil {
		setupAuth = h.prepareOAuthSetupRuntimeAuth("codex", setup)
	}

	if targetAuth != nil {
		// A re-auth keeps the target's own proxy / note; setup fields are ignored.
		setup = nil
	} else {
		// The v8 body session proxy is this new account's own proxy: persist it and
		// let the egress fail-close guard see it (never mistaken for "no proxy").
		setup = oauthSetupWithSessionProxy(setup, sessionProxyURL)
		if errEgress := h.checkOAuthStartEgress(setup); errEgress != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errEgress.Error()})
			return
		}
	}

	// Generate PKCE codes
	pkceCodes, err := codex.GeneratePKCECodes()
	if err != nil {
		log.Errorf("Failed to generate PKCE codes: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PKCE codes"})
		return
	}

	// Generate random state parameter
	state, err := misc.GenerateRandomState()
	if err != nil {
		log.Errorf("Failed to generate state parameter: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	// MERGE-DECISION: keep fork account-proxy+identity+failclose
	// Initialize Codex auth service. A re-auth / explicit account setup binds the
	// exchange to that account's proxy, managed headers and codex-rs ClientHello
	// (see oauthIdentityHTTPClient). A pure v8 session-proxy login exchanges over
	// the session proxy with the base codex-rs uTLS ClientHello via
	// newCodexOAuthService(cfg). Only a request with no proxy anywhere (already
	// gated above) resolves cfg to the global codex service.
	openaiAuth := newCodexOAuthService(cfg)
	if setupAuth != nil {
		openaiAuth = codex.NewCodexAuthWithHTTPClient(h.oauthIdentityHTTPClient(ctx, "auth.openai.com", setupAuth, anthropicOAuthExchangeTimeout))
	}

	// Generate authorization URL
	authURL, err := openaiAuth.GenerateAuthURL(state, pkceCodes)
	if err != nil {
		log.Errorf("Failed to generate authorization URL: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}

	RegisterOAuthSessionWithProxy(state, "codex", sessionProxyURL)
	sessionTarget, hasSessionTarget := oauthSessionTargetFromContext(c)
	if hasSessionTarget {
		SetOAuthSessionTarget(state, sessionTarget)
	}

	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/codex/callback")
		if errTarget != nil {
			log.WithError(errTarget).Error("failed to compute codex callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarder(codexCallbackPort, "codex", targetURL); errStart != nil {
			log.WithError(errStart).Error("failed to start codex callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(codexCallbackPort, forwarder)
		}

		// Wait for callback file
		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-codex-%s.oauth", state))
		deadline := time.Now().Add(5 * time.Minute)
		var code string
		for {
			if !IsOAuthSessionPending(state, "codex") {
				return
			}
			if time.Now().After(deadline) {
				authErr := codex.NewAuthenticationError(codex.ErrCallbackTimeout, fmt.Errorf("timeout waiting for OAuth callback"))
				log.Error(codex.GetUserFriendlyMessage(authErr))
				SetOAuthSessionError(state, "Timeout waiting for OAuth callback")
				return
			}
			if m, okRead := readOAuthCallbackFile(waitFile); okRead {
				if errStr := m["error"]; errStr != "" {
					oauthErr := codex.NewOAuthError(errStr, "", http.StatusBadRequest)
					log.Error(codex.GetUserFriendlyMessage(oauthErr))
					SetOAuthSessionError(state, "Bad Request")
					return
				}
				if m["state"] != state {
					authErr := codex.NewAuthenticationError(codex.ErrInvalidState, fmt.Errorf("expected %s, got %s", state, m["state"]))
					SetOAuthSessionError(state, "State code error")
					log.Error(codex.GetUserFriendlyMessage(authErr))
					return
				}
				code = m["code"]
				break
			}
			time.Sleep(500 * time.Millisecond)
		}

		log.Debug("Authorization code received, exchanging for tokens...")
		// Exchange code for tokens using internal auth service
		bundle, errExchange := openaiAuth.ExchangeCodeForTokens(ctx, code, pkceCodes)
		if errExchange != nil {
			authErr := codex.NewAuthenticationError(codex.ErrCodeExchangeFailed, errExchange)
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Failed to exchange authorization code for tokens", errExchange), sessionProxyURL))
			log.Errorf("Failed to exchange authorization code for tokens: %s", redactSessionProxyInString(authErr.Error(), sessionProxyURL))
			return
		}

		// Extract additional info for filename generation
		claims, _ := codex.ParseJWTToken(bundle.TokenData.IDToken)
		planType := ""
		if bundle != nil && strings.TrimSpace(bundle.TokenData.PlanType) != "" {
			planType = strings.TrimSpace(bundle.TokenData.PlanType)
		}
		hashAccountID := ""
		loginAccountID := ""
		loginEmail := strings.TrimSpace(bundle.TokenData.Email)
		if claims != nil {
			// MERGE-DECISION: keep-both — fork login identity resolution
			// (loginAccountID / loginEmail for verifyCodexReauthIdentity) plus
			// upstream's conditional plan_type sync (do not overwrite a known
			// bundle plan_type with an empty claims value).
			if pt := strings.TrimSpace(claims.CodexAuthInfo.ChatgptPlanType); pt != "" {
				planType = pt
			}
			loginAccountID = strings.TrimSpace(claims.GetAccountID())
			if loginEmail == "" {
				loginEmail = strings.TrimSpace(claims.GetUserEmail())
			}
			if loginAccountID != "" {
				digest := sha256.Sum256([]byte(loginAccountID))
				hashAccountID = hex.EncodeToString(digest[:])[:8]
			}
		}
		if planType == "" {
			planType = codex.DefaultPlanType
		}

		// A card re-auth may only persist when the browser login was the target
		// ChatGPT account; otherwise the other account's file would inherit the
		// target's proxy and managed-header seed. Nothing is written on mismatch.
		if errIdentity := verifyCodexReauthIdentity(targetAuth, loginAccountID, loginEmail); errIdentity != nil {
			log.WithFields(log.Fields{
				"state":     maskOAuthStateForLog(state),
				"auth_name": safeAuthNameForLog(targetAuthName),
			}).Warnf("Codex OAuth re-auth rejected: %v", errIdentity)
			SetOAuthSessionError(state, errIdentity.Error())
			return
		}

		// Create token storage and persist
		tokenStorage := openaiAuth.CreateTokenStorage(bundle)
		tokenStorage.PlanType = planType
		fileName := codex.CredentialFileName(tokenStorage.Email, planType, hashAccountID, true)
		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "codex",
			FileName: fileName,
			Storage:  tokenStorage,
			Metadata: map[string]any{
				"email":      tokenStorage.Email,
				"account_id": tokenStorage.AccountID,
				"plan_type":  planType,
			},
			Attributes: map[string]string{
				"plan_type": planType,
			},
		}
		// MERGE-DECISION: keep fork account-proxy+identity+failclose
		// Carry the managed-header seed and proxy_url into the persisted record so
		// the account never lands with an empty proxy_url. A re-auth keeps the
		// proxy the exchange actually used, even if the claims map to a new file.
		copyOAuthSetupSeed(record, setupAuth)
		if targetAuth != nil {
			if proxyURL := authProxyURL(targetAuth); proxyURL != "" {
				record.ProxyURL = proxyURL
				record.Metadata["proxy_url"] = proxyURL
			}
			// Keep the target's operator settings and runtime identity instead of
			// regenerating account_settings for an existing account.
			inheritReauthAccountSettings(record, targetAuth)
		}
		h.applyOAuthAccountSetupToRecord(record, setup)
		if targetAuth != nil {
			h.preserveReauthRuntimeIdentityCreatedAt(record, targetAuth)
		}
		if errGuard := guardOAuthSessionPendingForSave(state, "codex"); errGuard != nil {
			return
		}
		savedPath, errSave := h.saveTokenRecord(ctx, record)
		if errSave != nil {
			SetOAuthSessionError(state, "Failed to save authentication tokens")
			log.Errorf("Failed to save authentication tokens: %v", errSave)
			return
		}
		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		if bundle.APIKey != "" {
			fmt.Println("API key obtained and saved")
		}
		fmt.Println("You can now use Codex services through this CLI")
		CompleteOAuthSessionWithRecord(state, savedPath, record)
	}()

	respPayload := gin.H{"status": "ok", "url": authURL, "state": state}
	if hasSessionTarget {
		respPayload["target_auth_id"] = sessionTarget.AuthID
	}
	c.JSON(200, respPayload)
}

func isIdentitylessOAuthProvider(provider string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(provider))
	return trimmed == "kimi" || trimmed == "kimi-ai"
}

func matchesOAuthRecoveryTarget(target oauthRecoveryTarget, email, accountID, candidateFileName string) bool {
	return matchesOAuthRecoveryTargetWithOrg(target, email, accountID, "", candidateFileName)
}

func matchesOAuthRecoveryTargetWithOrg(target oauthRecoveryTarget, email, accountID, organizationID, candidateFileName string) bool {
	targetAccountID := strings.TrimSpace(target.AccountID)
	targetEmail := strings.TrimSpace(target.Email)
	targetOrgID := strings.TrimSpace(target.OrganizationID)
	gotAccountID := strings.TrimSpace(accountID)
	gotEmail := strings.TrimSpace(email)
	gotOrgID := strings.TrimSpace(organizationID)

	if targetOrgID != "" {
		if gotOrgID == "" || !strings.EqualFold(gotOrgID, targetOrgID) {
			return false
		}
	}

	if strings.EqualFold(strings.TrimSpace(target.Provider), "xai") && (targetEmail != "" || targetAccountID != "") {
		emailMatches := targetEmail != "" && gotEmail != "" && strings.EqualFold(targetEmail, gotEmail)
		emailConflicts := targetEmail != "" && gotEmail != "" && !strings.EqualFold(targetEmail, gotEmail)
		subjectMatches := targetAccountID != "" && gotAccountID != "" && targetAccountID == gotAccountID
		subjectConflicts := targetAccountID != "" && gotAccountID != "" && targetAccountID != gotAccountID
		return (emailMatches || subjectMatches) && !emailConflicts && !subjectConflicts
	}

	if targetAccountID != "" {
		if gotAccountID == "" || !strings.EqualFold(gotAccountID, targetAccountID) {
			return false
		}
	}
	if targetEmail != "" {
		if gotEmail == "" || !strings.EqualFold(gotEmail, targetEmail) {
			return false
		}
	}
	if targetAccountID == "" && targetEmail == "" {
		if gotAccountID == "" && gotEmail == "" {
			return isIdentitylessOAuthProvider(target.Provider)
		}
		if target.FileName != "" && candidateFileName != target.FileName && candidateFileName != target.AuthID {
			return false
		}
	}
	return true
}

func applyOAuthRecoveryTargetToRecord(target oauthRecoveryTarget, record *coreauth.Auth) bool {
	if record == nil || strings.TrimSpace(target.AuthID) == "" {
		return false
	}
	gotEmail, gotAccountID := authIdentityEmailAndAccountID(record)
	gotOrgID := authIdentityOrganizationID(record)
	candidateFileName := firstNonEmpty(strings.TrimSpace(record.FileName), strings.TrimSpace(record.ID))

	if !matchesOAuthRecoveryTargetWithOrg(target, gotEmail, gotAccountID, gotOrgID, candidateFileName) {
		return false
	}

	if strings.EqualFold(strings.TrimSpace(record.Provider), "xai") {
		if gotEmail == "" && strings.TrimSpace(target.Email) != "" {
			preservedEmail := strings.TrimSpace(target.Email)
			if record.Metadata == nil {
				record.Metadata = make(map[string]any)
			}
			record.Metadata["email"] = preservedEmail
			if storage, ok := record.Storage.(*xaiauth.TokenStorage); ok && storage != nil {
				storage.Email = preservedEmail
			}
			if record.Label == "" || record.Label == "xAI" {
				record.Label = preservedEmail
			}
		}
		if gotAccountID == "" && strings.TrimSpace(target.AccountID) != "" {
			preservedSub := strings.TrimSpace(target.AccountID)
			if record.Metadata == nil {
				record.Metadata = make(map[string]any)
			}
			record.Metadata["sub"] = preservedSub
			if storage, ok := record.Storage.(*xaiauth.TokenStorage); ok && storage != nil {
				storage.Subject = preservedSub
			}
		}
	}

	record.ID = target.AuthID
	targetFileName := strings.TrimSpace(target.FileName)
	if targetFileName == "" {
		targetFileName = target.AuthID
	}
	targetPath := strings.TrimSpace(target.Path)
	if targetPath == "" && strings.ContainsAny(target.AuthID, "/\\") {
		targetFileName = target.AuthID
	}
	record.FileName = targetFileName
	if record.Attributes == nil {
		record.Attributes = make(map[string]string)
	}
	if targetPath != "" {
		record.Attributes[coreauth.AttributePath] = targetPath
		record.Attributes[coreauth.AttributeSource] = targetPath
	} else {
		delete(record.Attributes, coreauth.AttributePath)
		record.Attributes[coreauth.AttributeSource] = targetFileName
	}
	return true
}

func (h *Handler) commitAndCompleteBuiltinOAuthSession(ctx context.Context, state, sessionProvider, sessionProxyURL string, record *coreauth.Auth, failSaveMessage string, alwaysTrackOutcome bool) (string, bool) {
	if record == nil {
		SetOAuthSessionError(state, failSaveMessage)
		return "", false
	}
	target, hasTarget := GetOAuthSessionTarget(state)
	isTargeted := hasTarget && strings.TrimSpace(target.AuthID) != ""
	if isTargeted {
		if strings.TrimSpace(target.Provider) != "" && strings.TrimSpace(record.Provider) != "" &&
			!h.oauthTargetProviderMatches(target.Provider, record.Provider) {
			SetOAuthSessionError(state, "Authenticated account does not match target credential")
			log.Warnf("%s OAuth recovery rejected for %s: provider %s does not match target provider %s", record.Provider, target.AuthID, record.Provider, target.Provider)
			return "", false
		}
		if !applyOAuthRecoveryTargetToRecord(target, record) {
			SetOAuthSessionError(state, "Authenticated account does not match target credential")
			log.Warnf("%s OAuth recovery rejected for %s: authenticated account does not match target credential", record.Provider, target.AuthID)
			return "", false
		}
		ctx = withTargetedOAuthSave(ctx)
	}

	var hadPrevAuth bool
	var prevVersion uint64
	var prevEpoch uint64
	if h != nil && h.authManager != nil {
		if existing, okExisting := h.authManager.GetByID(record.ID); okExisting && existing != nil {
			hadPrevAuth = true
			prevVersion = existing.CredentialVersion
			prevEpoch = existing.RegistrationEpoch
		}
	}

	applySessionProxyToAuthRecord(record, sessionProxyURL)
	if errGuard := claimOAuthSessionCommit(state, sessionProvider); errGuard != nil {
		return "", false
	}
	savedPath, errSave := h.saveTokenRecord(ctx, record)
	if !alwaysTrackOutcome && !isTargeted {
		if errSave != nil {
			log.Errorf("%s: %v", failSaveMessage, errSave)
			FailOAuthSessionCommit(state, failSaveMessage)
			return "", false
		}
		CompleteOAuthSession(state)
		return savedPath, true
	}

	if errSave != nil && strings.TrimSpace(savedPath) == "" {
		FailOAuthSessionCommit(state, failSaveMessage)
		log.Errorf("%s: %v", failSaveMessage, errSave)
		return "", false
	}

	savedGrantHash := authGrantFingerprint(record)
	var adopted bool
	var adoptedVersion uint64
	var adoptedEpoch uint64
	var adoptErr string
	if errSave != nil {
		adoptErr = "Credential saved to storage, but runtime adoption failed"
		log.Errorf("%s credential saved to %s, but runtime adoption failed: %v", record.Provider, savedPath, errSave)
	} else if h != nil && h.authManager != nil {
		if runtimeAuth, okRuntime := h.authManager.GetByID(record.ID); okRuntime && runtimeAuth != nil {
			if authGrantFingerprint(runtimeAuth) == savedGrantHash || runtimeAuth.AdoptedGrantHash == savedGrantHash {
				adopted = true
				adoptedVersion = runtimeAuth.CredentialVersion
				adoptedEpoch = runtimeAuth.RegistrationEpoch
			} else {
				adoptErr = "Credential saved to storage, but runtime did not adopt the new credential version"
			}
		} else {
			adoptErr = "Credential saved to storage, but was not registered in active runtime"
		}
	}

	var verifyErr string
	if adopted && isTargeted && target.VerifyAfterLogin && h != nil && h.authManager != nil {
		if _, errVerify := h.authManager.VerifyInference(ctx, record.ID, target.VerifyModel); errVerify != nil {
			verifyErr = coreauth.SanitizeRenewalMessage(errVerify.Error())
		}
	}

	CompleteOAuthSessionWithOutcome(state, record.ID, savedGrantHash, strings.TrimSpace(savedPath) != "", adopted, hadPrevAuth, prevVersion, prevEpoch, adoptedVersion, adoptedEpoch, adoptErr, verifyErr)
	return savedPath, true
}

func oauthGrantFingerprint(accessToken, refreshToken, email, accountID string) string {
	return coreauth.OAuthGrantFingerprint(accessToken, refreshToken, email, accountID)
}

func authGrantFingerprint(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	var accessToken, refreshToken, accountID string
	email := authEmail(auth)
	switch storage := auth.Storage.(type) {
	case *codex.CodexTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
			accountID = strings.TrimSpace(storage.AccountID)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	case *claude.ClaudeTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	case *kimi.KimiTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
		}
	case *xaiauth.TokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			refreshToken = strings.TrimSpace(storage.RefreshToken)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	case *metaauth.MetaTokenStorage:
		if storage != nil {
			accessToken = strings.TrimSpace(storage.AccessToken)
			if email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	}
	if auth.Metadata != nil {
		if accessToken == "" {
			accessToken, _ = auth.Metadata["access_token"].(string)
		}
		if accessToken == "" {
			accessToken, _ = auth.Metadata["api_key"].(string)
		}
		if accessToken == "" {
			accessToken, _ = auth.Metadata["session_token"].(string)
		}
		if refreshToken == "" {
			refreshToken, _ = auth.Metadata["refresh_token"].(string)
		}
		if accountID == "" {
			accountID, _ = auth.Metadata["account_id"].(string)
		}
	}
	if auth.Attributes != nil {
		if accessToken == "" {
			accessToken = strings.TrimSpace(auth.Attributes["api_key"])
		}
		if accessToken == "" {
			accessToken = strings.TrimSpace(auth.Attributes["session_token"])
		}
		if accountID == "" {
			accountID = strings.TrimSpace(auth.Attributes["account_id"])
		}
	}
	if (accessToken == "" || refreshToken == "" || accountID == "" || email == "") && auth.Storage != nil {
		if rawer, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
			if raw := rawer.RawJSON(); len(raw) > 0 {
				var rawMap map[string]any
				if json.Unmarshal(raw, &rawMap) == nil {
					if accessToken == "" {
						accessToken, _ = rawMap["access_token"].(string)
					}
					if accessToken == "" {
						accessToken, _ = rawMap["api_key"].(string)
					}
					if accessToken == "" {
						accessToken, _ = rawMap["session_token"].(string)
					}
					if refreshToken == "" {
						refreshToken, _ = rawMap["refresh_token"].(string)
					}
					if accountID == "" {
						accountID, _ = rawMap["account_id"].(string)
					}
					if email == "" {
						email, _ = rawMap["email"].(string)
					}
				}
			}
		}
	}
	return oauthGrantFingerprint(accessToken, refreshToken, email, accountID)
}

func (h *Handler) RequestAntigravityToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Antigravity authentication...")

	// MERGE-DECISION: keep fork account-proxy+identity+failclose
	// 解析可选的账号级 setup（note / proxy_url）；proxy_url 非法直接 400。
	setup, errSetup := parseOAuthAccountSetupFromRequest(c)
	if errSetup != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errSetup.Error()})
		return
	}

	// Fork (session-scoped proxy #6973 bridge): StartOAuthV8 parks a body-scoped
	// proxy_url in the gin context. Fold it into the account setup so token
	// exchange / userinfo / project discovery dial through that proxy (via
	// configForOAuthSetup) and so the persisted credential records proxy_url.
	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	setup = oauthSetupWithSessionProxy(setup, sessionProxyURL)

	// token 交换 / 用户信息拉取的出站 HTTP 走账号自己的代理（configForOAuthSetup 用账号
	// proxy 覆盖全局代理），不回退核心全局代理；setup 无 proxy 时等价于 h.cfg，行为不变。
	// MERGE-DECISION: 经 newAntigravityOAuthService seam 构造服务，生产默认仍 new 真实
	// antigravity 服务（见 auth_files.go 的工厂默认值），账号代理策略不变；仅让单测可注入
	// stub 验证 FetchProjectID 分支，不改任何出站代理行为。
	authSvc := newAntigravityOAuthService(h.configForOAuthSetup(setup))
	// cfg retained for OAuth session registration and the callback file dir
	// (cfg.AuthDir); the exchange uses the account-proxy authSvc above.
	cfg := h.oauthConfigWithProxy(sessionProxyURL)

	state, errState := misc.GenerateRandomState()
	if errState != nil {
		log.Errorf("Failed to generate state parameter: %v", errState)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate state parameter"})
		return
	}

	redirectURI := fmt.Sprintf("http://localhost:%d/oauth-callback", antigravity.CallbackPort)
	authURL := authSvc.BuildAuthURL(state, redirectURI)

	RegisterOAuthSessionWithProxy(state, "antigravity", sessionProxyURL)
	respPayload := gin.H{"status": "ok", "url": authURL, "state": state}
	bindOAuthSessionTarget(c, state, respPayload)

	isWebUI := isWebUIRequest(c)
	var forwarder *callbackForwarder
	if isWebUI {
		targetURL, errTarget := h.managementCallbackURL("/antigravity/callback")
		if errTarget != nil {
			log.WithError(errTarget).Error("failed to compute antigravity callback target")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "callback server unavailable"})
			return
		}
		var errStart error
		if forwarder, errStart = startCallbackForwarder(antigravity.CallbackPort, "antigravity", targetURL); errStart != nil {
			log.WithError(errStart).Error("failed to start antigravity callback forwarder")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start callback server"})
			return
		}
	}

	go func() {
		if isWebUI {
			defer stopCallbackForwarderInstance(antigravity.CallbackPort, forwarder)
		}

		waitFile := filepath.Join(cfg.AuthDir, fmt.Sprintf(".oauth-antigravity-%s.oauth", state))
		deadline := time.Now().Add(5 * time.Minute)
		var authCode string
		for {
			if !IsOAuthSessionPending(state, "antigravity") {
				return
			}
			if time.Now().After(deadline) {
				log.Error("oauth flow timed out")
				SetOAuthSessionError(state, "OAuth flow timed out")
				return
			}
			if payload, okRead := readOAuthCallbackFile(waitFile); okRead {
				if errStr := strings.TrimSpace(payload["error"]); errStr != "" {
					log.Errorf("Authentication failed: %s", errStr)
					SetOAuthSessionError(state, "Authentication failed")
					return
				}
				if payloadState := strings.TrimSpace(payload["state"]); payloadState != "" && payloadState != state {
					log.Errorf("Authentication failed: state mismatch")
					SetOAuthSessionError(state, "Authentication failed: state mismatch")
					return
				}
				authCode = strings.TrimSpace(payload["code"])
				if authCode == "" {
					log.Error("Authentication failed: code not found")
					SetOAuthSessionError(state, "Authentication failed: code not found")
					return
				}
				break
			}
			time.Sleep(500 * time.Millisecond)
		}

		tokenResp, errToken := authSvc.ExchangeCodeForTokens(ctx, authCode, redirectURI)
		if errToken != nil {
			log.Errorf("Failed to exchange token: %s", redactSessionProxyInString(errToken.Error(), sessionProxyURL))
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		accessToken := strings.TrimSpace(tokenResp.AccessToken)
		if accessToken == "" {
			log.Error("antigravity: token exchange returned empty access token")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		email, errInfo := authSvc.FetchUserInfo(ctx, accessToken)
		if errInfo != nil {
			log.Errorf("Failed to fetch user info: %s", redactSessionProxyInString(errInfo.Error(), sessionProxyURL))
			SetOAuthSessionError(state, "Failed to fetch user info")
			return
		}
		email = strings.TrimSpace(email)
		if email == "" {
			log.Error("antigravity: user info returned empty email")
			SetOAuthSessionError(state, "Failed to fetch user info")
			return
		}

		fetchedProjectID, errProject := authSvc.FetchProjectID(ctx, accessToken)
		if errProject != nil {
			log.Errorf("antigravity: failed to fetch project ID: %s", redactSessionProxyInString(errProject.Error(), sessionProxyURL))
			SetOAuthSessionError(state, "Failed to fetch project ID")
			return
		}
		projectID := strings.TrimSpace(fetchedProjectID)
		if projectID == "" {
			log.Error("antigravity: project ID discovery returned empty project")
			SetOAuthSessionError(state, "Failed to fetch project ID")
			return
		}
		log.Infof("antigravity: obtained project ID %s", util.HideAPIKey(projectID))

		now := time.Now()
		metadata := map[string]any{
			"type":          "antigravity",
			"access_token":  tokenResp.AccessToken,
			"refresh_token": tokenResp.RefreshToken,
			"expires_in":    tokenResp.ExpiresIn,
			"timestamp":     now.UnixMilli(),
			"expired":       now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
		}
		if email != "" {
			metadata["email"] = email
		}
		if projectID != "" {
			metadata["project_id"] = projectID
		}

		fileName := antigravity.CredentialFileName(email)
		label := strings.TrimSpace(email)
		if label == "" {
			label = "antigravity"
		}

		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "antigravity",
			FileName: fileName,
			Label:    label,
			Metadata: metadata,
		}
		// MERGE-DECISION: keep fork account-proxy+identity+failclose
		// 把 setup 的 proxy_url 等字段写进落库 record，保证新账号 proxy_url 不为空。
		h.applyOAuthAccountSetupToRecord(record, setup)
		var savedPath string
		if oauthSessionIsTargeted(state) {
			// v8 定向重认证：把新 token 钉死到会话目标账号，邮箱/账号不匹配一律拒绝并就地
			// 更新目标文件，绝不新建别的账号文件（防串号）。新账号落库路径保持不变。
			var okSaved bool
			if savedPath, okSaved = h.commitAndCompleteBuiltinOAuthSession(ctx, state, "antigravity", sessionProxyURL, record, "Failed to save token to file", false); !okSaved {
				return
			}
		} else {
			if errGuard := guardOAuthSessionPendingForSave(state, "antigravity"); errGuard != nil {
				return
			}
			var errSave error
			savedPath, errSave = h.saveTokenRecord(ctx, record)
			if errSave != nil {
				log.Errorf("Failed to save token to file: %v", errSave)
				SetOAuthSessionError(state, "Failed to save token to file")
				return
			}
			CompleteOAuthSessionWithRecord(state, savedPath, record)
		}
		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		if projectID != "" {
			fmt.Printf("Using GCP project: %s\n", util.HideAPIKey(projectID))
		}
		fmt.Println("You can now use Antigravity services through this CLI")
	}()

	c.JSON(200, respPayload)
}

func (h *Handler) RequestXAIToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing xAI authentication...")

	// MERGE-DECISION: keep fork account-proxy+identity+failclose
	// 解析可选的账号级 setup（note / proxy_url）；proxy_url 非法直接 400。
	setup, errSetup := parseOAuthAccountSetupFromRequest(c)
	if errSetup != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errSetup.Error()})
		return
	}

	state := fmt.Sprintf("xai-%d", time.Now().UnixNano())
	// device flow 的 token 交换出站 HTTP 走账号自己的代理（configForOAuthSetup 用账号
	// proxy 覆盖全局代理），不回退核心全局代理；setup 无 proxy 时等价于 h.cfg，行为不变。
	// MERGE-DECISION: 经 newXAIOAuthService seam 构造；默认 NewXAIAuthWithProxyURL(cfg, "")
	// 与旧的 NewXAIAuth(cfg) 等价（账号代理行为不变），仅让定向重认证单测可注入 stub。
	authSvc := newXAIOAuthService(h.configForOAuthSetup(setup), "")
	// sessionProxyURL retained from upstream only for OAuth session registration /
	// redaction below; the xAI device flow needs no cfg.AuthDir callback file, so
	// upstream's cfg / newXAIOAuthService are dropped under keep-fork.
	sessionProxyURL := oauthSessionProxyURLFromContext(c)

	deviceFlow, errStartDeviceFlow := authSvc.StartDeviceFlow(ctx)
	if errStartDeviceFlow != nil {
		log.Errorf("Failed to start xAI device flow: %s", redactSessionProxyInString(errStartDeviceFlow.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}
	authURL := strings.TrimSpace(deviceFlow.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(deviceFlow.VerificationURI)
	}

	RegisterOAuthSessionWithProxy(state, "xai", sessionProxyURL)
	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	if userCode := strings.TrimSpace(deviceFlow.UserCode); userCode != "" {
		response["user_code"] = userCode
	}
	if deviceFlow.ExpiresIn > 0 {
		response["expires_in"] = deviceFlow.ExpiresIn
	} else {
		response["expires_in"] = int(xaiauth.MaxPollDuration / time.Second)
	}
	bindOAuthSessionTarget(c, state, response)

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "xai")

		fmt.Println("Waiting for xAI authentication...")
		bundle, errWaitForAuthorization := authSvc.WaitForAuthorization(pollCtx, deviceFlow)
		if errWaitForAuthorization != nil {
			if !IsOAuthSessionPending(state, "xai") {
				return
			}
			log.Errorf("xAI authentication failed: %s", redactSessionProxyInString(errWaitForAuthorization.Error(), sessionProxyURL))
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Authentication failed", errWaitForAuthorization), sessionProxyURL))
			return
		}
		if !IsOAuthSessionPending(state, "xai") {
			return
		}

		tokenStorage := authSvc.CreateTokenStorage(bundle)
		if tokenStorage == nil || strings.TrimSpace(tokenStorage.AccessToken) == "" {
			log.Error("xAI token exchange returned empty access token")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		fileName := xaiauth.CredentialFileName(tokenStorage.Email, tokenStorage.Subject)
		label := strings.TrimSpace(tokenStorage.Email)
		if label == "" {
			label = "xAI"
		}

		metadata := map[string]any{
			"type":           "xai",
			"access_token":   tokenStorage.AccessToken,
			"refresh_token":  tokenStorage.RefreshToken,
			"id_token":       tokenStorage.IDToken,
			"token_type":     tokenStorage.TokenType,
			"expires_in":     tokenStorage.ExpiresIn,
			"expired":        tokenStorage.Expire,
			"last_refresh":   tokenStorage.LastRefresh,
			"base_url":       tokenStorage.BaseURL,
			"token_endpoint": tokenStorage.TokenEndpoint,
			"auth_kind":      "oauth",
		}
		if tokenStorage.Email != "" {
			metadata["email"] = tokenStorage.Email
		}
		if tokenStorage.Subject != "" {
			metadata["sub"] = tokenStorage.Subject
		}

		record := &coreauth.Auth{
			ID:       fileName,
			Provider: "xai",
			FileName: fileName,
			Label:    label,
			Storage:  tokenStorage,
			Metadata: metadata,
			Attributes: map[string]string{
				"auth_kind": "oauth",
				"base_url":  tokenStorage.BaseURL,
			},
		}
		// MERGE-DECISION: keep fork account-proxy+identity+failclose
		// 把 setup 的 proxy_url 等字段写进落库 record，保证新账号 proxy_url 不为空。
		h.applyOAuthAccountSetupToRecord(record, setup)
		var savedPath string
		if oauthSessionIsTargeted(state) {
			// v8 定向重认证：钉死到会话目标账号；邮箱/sub 不匹配（或冲突）一律拒绝并就地更新
			// 目标文件，保留目标原有 email/sub（防串号）。新账号落库路径保持不变。
			var okSaved bool
			if savedPath, okSaved = h.commitAndCompleteBuiltinOAuthSession(ctx, state, "xai", sessionProxyURL, record, "Failed to save token to file", false); !okSaved {
				return
			}
		} else {
			if errGuard := guardOAuthSessionPendingForSave(state, "xai"); errGuard != nil {
				return
			}
			var errSave error
			savedPath, errSave = h.saveTokenRecord(ctx, record)
			if errSave != nil {
				log.Errorf("Failed to save xAI token to file: %v", errSave)
				SetOAuthSessionError(state, "Failed to save token to file")
				return
			}
			CompleteOAuthSessionWithRecord(state, savedPath, record)
		}
		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Println("You can now use xAI services through this CLI")
	}()

	c.JSON(200, response)
}

func (h *Handler) RequestMetaToken(c *gin.Context) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	fmt.Println("Initializing Meta authentication...")

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	cfg := h.oauthConfigWithProxy(sessionProxyURL)
	state := fmt.Sprintf("meta-%d", time.Now().UnixNano())
	authSvc := newMetaOAuthService(cfg, sessionProxyURL)

	deviceFlow, errStartDeviceFlow := authSvc.StartDeviceFlow(ctx)
	if errStartDeviceFlow != nil {
		log.Errorf("Failed to start Meta device flow: %s", redactSessionProxyInString(errStartDeviceFlow.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start device authorization flow"})
		return
	}
	authURL := strings.TrimSpace(deviceFlow.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(deviceFlow.VerificationURI)
	}

	RegisterOAuthSessionWithProxy(state, "meta", sessionProxyURL)
	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	if userCode := strings.TrimSpace(deviceFlow.UserCode); userCode != "" {
		response["user_code"] = userCode
	}
	if deviceFlow.ExpiresIn > 0 {
		response["expires_in"] = deviceFlow.ExpiresIn
	} else {
		response["expires_in"] = int(metaauth.MaxPollDuration / time.Second)
	}
	bindOAuthSessionTarget(c, state, response)

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, "meta")

		fmt.Println("Waiting for Meta authentication...")
		bundle, errWaitForAuthorization := authSvc.WaitForAuthorization(pollCtx, deviceFlow)
		if errWaitForAuthorization != nil {
			if !IsOAuthSessionPending(state, "meta") {
				return
			}
			log.Errorf("Meta authentication failed: %s", redactSessionProxyInString(errWaitForAuthorization.Error(), sessionProxyURL))
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Authentication failed", errWaitForAuthorization), sessionProxyURL))
			return
		}
		if !IsOAuthSessionPending(state, "meta") {
			return
		}

		tokenStorage := authSvc.CreateTokenStorage(bundle)
		if tokenStorage == nil || strings.TrimSpace(tokenStorage.AccessToken) == "" {
			log.Error("Meta token exchange returned empty access token")
			SetOAuthSessionError(state, "Failed to exchange token")
			return
		}

		record := buildMetaAuthRecord(bundle, tokenStorage)
		savedPath, okSaved := h.commitAndCompleteBuiltinOAuthSession(ctx, state, "meta", sessionProxyURL, record, "Failed to save token to file", false)
		if !okSaved {
			return
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Println("You can now use Meta services through this CLI")
	}()

	c.JSON(200, response)
}

func buildMetaAuthRecord(bundle *metaauth.MetaAuthBundle, tokenStorage *metaauth.MetaTokenStorage) *coreauth.Auth {
	fileName := metaauth.CredentialFileName(tokenStorage.Email, tokenStorage.DCAToken)
	label := strings.TrimSpace(tokenStorage.Email)
	if label == "" {
		label = "Meta"
	}

	metadata := map[string]any{
		"type":         "meta",
		"access_token": tokenStorage.AccessToken,
		"token_type":   tokenStorage.TokenType,
		"expires_in":   tokenStorage.ExpiresIn,
		"expired":      tokenStorage.Expired,
		"last_refresh": tokenStorage.LastRefresh,
		"base_url":     tokenStorage.BaseURL,
		"auth_kind":    "oauth",
	}
	if tokenStorage.DCAExpired != "" {
		metadata["dca_expired"] = tokenStorage.DCAExpired
	}
	if tokenStorage.DCAExpiresAt > 0 {
		metadata["dca_expires_at"] = tokenStorage.DCAExpiresAt
	}
	if tokenStorage.APIKey != "" {
		metadata["api_key"] = tokenStorage.APIKey
	}
	if tokenStorage.DCAToken != "" {
		metadata["dca_token"] = tokenStorage.DCAToken
	}
	if tokenStorage.Email != "" {
		metadata["email"] = tokenStorage.Email
	}
	if tokenStorage.Name != "" {
		metadata["name"] = tokenStorage.Name
	}
	if bundle != nil && bundle.MintedKey != nil {
		metadata["subs_tier_name"] = bundle.MintedKey.SubsTierName
		metadata["subs_tier_id"] = bundle.MintedKey.SubsTierID
		metadata["is_subs_active"] = bundle.MintedKey.IsSubsActive
		metadata["has_payment_method"] = bundle.MintedKey.HasPaymentMethod
	}

	attrs := map[string]string{
		"auth_kind": "oauth",
		"base_url":  tokenStorage.BaseURL,
	}
	if tokenStorage.APIKey != "" {
		attrs["api_key"] = tokenStorage.APIKey
	}
	if tokenStorage.DCAToken != "" {
		attrs["dca_token"] = tokenStorage.DCAToken
	}
	if tokenStorage.Email != "" {
		attrs["email"] = tokenStorage.Email
	}

	return &coreauth.Auth{
		ID:         fileName,
		Provider:   "meta",
		FileName:   fileName,
		Label:      label,
		Storage:    tokenStorage,
		Metadata:   metadata,
		Attributes: attrs,
	}
}

func (h *Handler) RequestKimiToken(c *gin.Context) {
	domain := kimi.KimiDefaultDomain
	if qDomain := strings.TrimSpace(c.Query("domain")); qDomain != "" {
		domain = qDomain
	} else if qChan := strings.TrimSpace(c.Query("channel")); qChan != "" {
		domain = qChan
	} else if bodyDomain := oauthSessionDomainFromContext(c); bodyDomain != "" {
		domain = bodyDomain
	}
	h.requestKimiTokenWithDomain(c, domain)
}

func (h *Handler) RequestKimiAIToken(c *gin.Context) {
	h.requestKimiTokenWithDomain(c, kimi.KimiAIDomain)
}

func (h *Handler) requestKimiTokenWithDomain(c *gin.Context, domain string) {
	ctx := context.Background()
	ctx = PopulateAuthContext(ctx, c)

	isAI := kimi.IsKimiAIDomain(domain)
	displayName := "Kimi"
	providerName := "kimi"
	filePrefix := "kimi"
	statePrefix := "kmi"
	baseURL := kimi.KimiAPIBaseURL
	if isAI {
		displayName = "Kimi.ai"
		providerName = "kimi-ai"
		filePrefix = "kimi-ai"
		statePrefix = "kmi-ai"
		baseURL = kimi.KimiAIAPIBaseURL
	}

	// MERGE-DECISION: keep fork account-proxy kimiAuth + setup 400; adopt upstream's
	// domain-parameterized state prefix / init log (the agreed helper is
	// domain-parameterized, so a hardcoded "kmi" state would break kimi-ai). cfg is
	// unused by the Kimi device flow and dropped along with upstream newKimiOAuthService.
	// 解析可选的账号级 setup（note / proxy_url）；proxy_url 非法直接 400。
	setup, errSetup := parseOAuthAccountSetupFromRequest(c)
	if errSetup != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errSetup.Error()})
		return
	}

	fmt.Printf("Initializing %s authentication...\n", displayName)

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	state := fmt.Sprintf("%s-%d", statePrefix, time.Now().UnixNano())
	// device flow 的 token 交换出站 HTTP 走账号自己的代理（configForOAuthSetup 用账号 proxy
	// 覆盖全局代理），不回退核心全局代理；setup 无 proxy 时等价于 h.cfg，行为不变。
	// MERGE-DECISION: 经 newKimiOAuthService seam 构造，按当前 domain 绑定 device client
	// （kimi.com 与旧 NewKimiAuth 等价；kimi-ai 对齐到已使用的 base_url），仅让定向重认证
	// 单测可注入 stub。
	kimiAuth := newKimiOAuthService(h.configForOAuthSetup(setup), domain)

	// Generate authorization URL
	deviceFlow, errStartDeviceFlow := kimiAuth.StartDeviceFlow(ctx)
	if errStartDeviceFlow != nil {
		log.Errorf("Failed to generate authorization URL: %s", redactSessionProxyInString(errStartDeviceFlow.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return
	}
	authURL := deviceFlow.VerificationURIComplete
	if authURL == "" {
		authURL = deviceFlow.VerificationURI
	}

	RegisterOAuthSessionWithProxy(state, providerName, sessionProxyURL)
	response := gin.H{"status": "ok", "url": authURL, "state": state, "flow": "device"}
	if userCode := strings.TrimSpace(deviceFlow.UserCode); userCode != "" {
		response["user_code"] = userCode
	}
	if deviceFlow.ExpiresIn > 0 {
		response["expires_in"] = deviceFlow.ExpiresIn
	}
	bindOAuthSessionTarget(c, state, response)

	go func() {
		pollCtx, cancelPoll := context.WithCancel(ctx)
		defer cancelPoll()
		go watchOAuthSessionCancel(pollCtx, cancelPoll, state, providerName)

		fmt.Printf("Waiting for %s authentication...\n", displayName)
		authBundle, errWaitForAuthorization := kimiAuth.WaitForAuthorization(pollCtx, deviceFlow)
		if errWaitForAuthorization != nil {
			if !IsOAuthSessionPending(state, providerName) {
				return
			}
			SetOAuthSessionError(state, redactSessionProxyInString(oauthSessionErrorWithCause("Authentication failed", errWaitForAuthorization), sessionProxyURL))
			fmt.Printf("%s authentication failed: %s\n", displayName, redactSessionProxyInString(errWaitForAuthorization.Error(), sessionProxyURL))
			return
		}
		if !IsOAuthSessionPending(state, providerName) {
			return
		}

		// Create token storage
		tokenStorage := kimiAuth.CreateTokenStorage(authBundle)
		if isAI {
			tokenStorage.Type = providerName
		}

		metadata := map[string]any{
			"type":          providerName,
			"access_token":  authBundle.TokenData.AccessToken,
			"refresh_token": authBundle.TokenData.RefreshToken,
			"token_type":    authBundle.TokenData.TokenType,
			"scope":         authBundle.TokenData.Scope,
			"timestamp":     time.Now().UnixMilli(),
			"domain":        domain,
			"base_url":      baseURL,
		}
		if authBundle.TokenData.ExpiresAt > 0 {
			expired := time.Unix(authBundle.TokenData.ExpiresAt, 0).UTC().Format(time.RFC3339)
			metadata["expired"] = expired
		}
		if strings.TrimSpace(authBundle.DeviceID) != "" {
			metadata["device_id"] = strings.TrimSpace(authBundle.DeviceID)
		}

		fileName := fmt.Sprintf("%s-%d.json", filePrefix, time.Now().UnixMilli())
		record := &coreauth.Auth{
			ID:       fileName,
			Provider: providerName,
			FileName: fileName,
			Label:    fmt.Sprintf("%s User", displayName),
			Storage:  tokenStorage,
			Metadata: metadata,
			Attributes: map[string]string{
				"base_url": baseURL,
				"domain":   domain,
			},
		}
		// MERGE-DECISION: keep fork account-proxy+identity+failclose
		// MERGE-REVIEW: fork=guardOAuthSessionPendingForSave(state, "kimi") upstream=providerName.
		// The session is registered under providerName ("kimi" or "kimi-ai"), so the guard
		// must use providerName or the kimi-ai save would abort as not-pending.
		// 把 setup 的 proxy_url 等字段写进落库 record，保证新账号 proxy_url 不为空。
		h.applyOAuthAccountSetupToRecord(record, setup)
		var savedPath string
		if oauthSessionIsTargeted(state) {
			// v8 定向重认证：钉死到会话目标账号（kimi 为无身份 provider，按目标文件就地更新，
			// 不新建 kimi-<timestamp>.json），跨域由 StartOAuthV8 和 commit 守卫拒绝（防串号）。
			// 新账号落库路径保持不变。
			var okSaved bool
			if savedPath, okSaved = h.commitAndCompleteBuiltinOAuthSession(ctx, state, providerName, sessionProxyURL, record, "Failed to save authentication tokens", false); !okSaved {
				return
			}
		} else {
			if errGuard := guardOAuthSessionPendingForSave(state, providerName); errGuard != nil {
				return
			}
			var errSave error
			savedPath, errSave = h.saveTokenRecord(ctx, record)
			if errSave != nil {
				log.Errorf("Failed to save authentication tokens: %v", errSave)
				SetOAuthSessionError(state, "Failed to save authentication tokens")
				return
			}
			CompleteOAuthSessionWithRecord(state, savedPath, record)
		}

		fmt.Printf("Authentication successful! Token saved to %s\n", savedPath)
		fmt.Printf("You can now use %s services through this CLI\n", displayName)
	}()

	c.JSON(200, response)
}

// watchOAuthSessionCancel cancels pollCtx once the OAuth session is no longer pending.
func watchOAuthSessionCancel(pollCtx context.Context, cancel context.CancelFunc, state, provider string) {
	if cancel == nil {
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-pollCtx.Done():
			return
		case <-ticker.C:
			if !IsOAuthSessionPending(state, provider) {
				cancel()
				return
			}
		}
	}
}

// CancelAuthSession cancels a pending OAuth session identified by state.
// Protected by management auth. Safe for both callback and device-code flows:
// waiters check IsOAuthSessionPending and exit without saving credentials.
func (h *Handler) CancelAuthSession(c *gin.Context) {
	state := strings.TrimSpace(c.Query("state"))
	if state == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "missing state"})
		return
	}
	if err := ValidateOAuthState(state); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return
	}
	cancelled := CancelOAuthSession(state)
	c.JSON(http.StatusOK, gin.H{"status": "ok", "cancelled": cancelled})
}

func (h *Handler) GetAuthStatus(c *gin.Context) {
	state := strings.TrimSpace(c.Query("state"))
	if state == "" {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	if err := ValidateOAuthState(state); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return
	}

	session, ok := oauthSessions.Get(state)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if session.Completed {
		h.writeCompletedOAuthStatus(c, state, session)
		return
	}
	// MERGE-DECISION: keep fork cancel/complete/device_code/auth_url status reporting
	// (card fields saved_path / auth_name / note / proxy_url for the management UI).
	// Read status/provider from the already-fetched session snapshot; upstream only
	// declares a local provider later in the plugin-poll section.
	//
	// Fork cancel mechanism: Cancel marks the session Status "cancelled" and keeps it as a
	// tombstone (vs upstream which deletes it), so the management UI polls back an explicit
	// "cancelled" status here instead of falling through to "unknown or expired state".
	if isOAuthSessionCancelledStatus(session.Status) {
		c.JSON(http.StatusOK, gin.H{"status": oauthSessionStatusCancelled})
		return
	}
	// Fork result mechanism: a session finished via CompleteOAuthSessionWithRecord /
	// CompleteWithResult carries Status "ok" plus the saved credential summary that the
	// management UI polls for (saved_path / auth_name / note / proxy_url).
	if isOAuthSessionCompleteStatus(session.Status) {
		payload := gin.H{"status": oauthSessionStatusComplete, "provider": session.Provider}
		if session.SavedPath != "" {
			payload["saved_path"] = session.SavedPath
		}
		if session.AuthName != "" {
			payload["auth_name"] = session.AuthName
		}
		if session.Note != "" {
			payload["note"] = session.Note
		}
		if session.ProxyURL != "" {
			payload["proxy_url"] = session.ProxyURL
		}
		c.JSON(http.StatusOK, payload)
		return
	}
	if session.Status != "" {
		// Fork kiro device-code / auth_url intermediate reporting: these prefixed
		// statuses mean the flow is still pending, not an error.
		if strings.HasPrefix(session.Status, "device_code|") {
			parts := strings.SplitN(session.Status, "|", 3)
			if len(parts) == 3 {
				c.JSON(http.StatusOK, gin.H{
					"status":           "device_code",
					"verification_url": parts[1],
					"user_code":        parts[2],
				})
				return
			}
		}
		if strings.HasPrefix(session.Status, "auth_url|") {
			c.JSON(http.StatusOK, gin.H{
				"status": "auth_url",
				"url":    strings.TrimPrefix(session.Status, "auth_url|"),
			})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": session.Status})
		return
	}
	if session.Committing || session.SIWCCommitting {
		c.JSON(http.StatusOK, gin.H{"status": "wait"})
		return
	}
	provider := session.Provider
	isPlugin := session.Source == oauthSessionSourcePlugin
	metadata := session.Metadata
	sessionProxyURL := strings.TrimSpace(session.ProxyURL)
	h.mu.Lock()
	host := h.pluginHost
	h.mu.Unlock()
	if isPlugin && host != nil && host.HasAuthProvider(provider) {
		ctx := PopulateAuthContext(context.Background(), c)
		if sessionProxyURL != "" {
			ctx = pluginhost.WithOAuthProxyURL(ctx, sessionProxyURL)
		}
		resp, handled, errPoll := host.PollLogin(ctx, provider, state, metadata)
		if handled {
			if errPoll != nil {
				message := redactSessionProxyInString(strings.TrimSpace(errPoll.Error()), sessionProxyURL)
				writePluginPollFailureStatus(c, state, message)
				return
			}
			switch resp.Status {
			case "", pluginapi.AuthLoginStatusPending:
				writeNonCommitPluginPollStatus(c, state, true)
				return
			case pluginapi.AuthLoginStatusError:
				message := redactSessionProxyInString(strings.TrimSpace(resp.Message), sessionProxyURL)
				writePluginPollFailureStatus(c, state, message)
				return
			case pluginapi.AuthLoginStatusSuccess:
				if errGuard := claimOAuthSessionCommit(state, provider); errGuard != nil {
					writeNonCommitPluginPollStatus(c, state, false)
					return
				}
				records := pluginLoginPollAuthsWithProvider(host, provider, resp)
				if len(records) == 0 {
					FailOAuthSessionCommit(state, "Authentication failed")
					c.JSON(http.StatusOK, gin.H{"status": "error", "error": "Authentication failed"})
					return
				}
				target, hasTarget := GetOAuthSessionTarget(state)
				isTargeted := hasTarget && strings.TrimSpace(target.AuthID) != ""
				if isTargeted {
					if !applyPluginOAuthRecoveryTarget(target, provider, records) {
						FailOAuthSessionCommit(state, "Authenticated account does not match target credential")
						c.JSON(http.StatusOK, gin.H{"status": "error", "error": "Authenticated account does not match target credential"})
						return
					}
					ctx = withTargetedOAuthSave(ctx)
				}
				var hadPrevAuth bool
				var prevVersion uint64
				var prevEpoch uint64
				if isTargeted && len(records) == 1 && records[0] != nil && h != nil && h.authManager != nil {
					if existing, okExisting := h.authManager.GetByID(records[0].ID); okExisting && existing != nil {
						hadPrevAuth = true
						prevVersion = existing.CredentialVersion
						prevEpoch = existing.RegistrationEpoch
					}
				}
				for _, record := range records {
					applySessionProxyToAuthRecord(record, sessionProxyURL)
				}
				if errSave := h.savePluginLoginRecords(ctx, records); errSave != nil {
					log.WithError(errSave).WithField("provider", provider).Error("failed to save plugin auth tokens")
					FailOAuthSessionCommit(state, "Failed to save authentication tokens")
					c.JSON(http.StatusOK, gin.H{"status": "error", "error": "Failed to save authentication tokens"})
					return
				}
				if isTargeted && len(records) == 1 && records[0] != nil {
					record := records[0]
					savedGrantHash := authGrantFingerprint(record)
					var adopted bool
					var adoptedVersion uint64
					var adoptedEpoch uint64
					var adoptErr string
					if h != nil && h.authManager != nil {
						if runtimeAuth, okRuntime := h.authManager.GetByID(record.ID); okRuntime && runtimeAuth != nil {
							if authGrantFingerprint(runtimeAuth) == savedGrantHash || runtimeAuth.AdoptedGrantHash == savedGrantHash {
								adopted = true
								adoptedVersion = runtimeAuth.CredentialVersion
								adoptedEpoch = runtimeAuth.RegistrationEpoch
							} else {
								adoptErr = "Credential saved to storage, but runtime did not adopt the new credential version"
							}
						} else {
							adoptErr = "Credential saved to storage, but was not registered in active runtime"
						}
					}
					var verifyErr string
					if adopted && target.VerifyAfterLogin && h != nil && h.authManager != nil {
						if _, errVerify := h.authManager.VerifyInference(ctx, record.ID, target.VerifyModel); errVerify != nil {
							verifyErr = coreauth.SanitizeRenewalMessage(errVerify.Error())
						}
					}
					CompleteOAuthSessionWithOutcome(state, record.ID, savedGrantHash, true, adopted, hadPrevAuth, prevVersion, prevEpoch, adoptedVersion, adoptedEpoch, adoptErr, verifyErr)
					if completedSession, okSession := oauthSessions.Get(state); okSession {
						h.writeCompletedOAuthStatus(c, state, completedSession)
						return
					}
				}
				CompleteOAuthSession(state)
				c.JSON(http.StatusOK, gin.H{"status": "ok"})
				return
			default:
				c.JSON(http.StatusOK, gin.H{"status": "wait"})
				return
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"status": "wait"})
}

func (h *Handler) writeCompletedOAuthStatus(c *gin.Context, state string, session oauthSession) {
	resp := gin.H{"status": "ok"}
	if session.AuthID != "" {
		resp["auth_id"] = session.AuthID
		resp["saved"] = session.Saved
		var adoptedAuth *coreauth.Auth
		var adoptErr string
		if h != nil && h.authManager != nil {
			if candidate, okAuth := h.authManager.GetByID(session.AuthID); okAuth && candidate != nil {
				if session.SavedGrantHash != "" {
					if authGrantFingerprint(candidate) == session.SavedGrantHash ||
						candidate.AdoptedGrantHash == session.SavedGrantHash {
						adoptedAuth = candidate
						if !session.Adopted {
							oauthSessions.MarkAdopted(state, candidate.CredentialVersion, candidate.RegistrationEpoch)
							session.Adopted = true
							session.AdoptedVersion = candidate.CredentialVersion
							session.AdoptedEpoch = candidate.RegistrationEpoch
							session.AdoptError = ""
						}
					} else if session.Adopted {
						adoptErr = "Credential was replaced in active runtime after login"
					}
				} else if session.Adopted {
					if (session.AdoptedVersion == 0 && session.AdoptedEpoch == 0) ||
						(candidate.RegistrationEpoch == session.AdoptedEpoch && candidate.CredentialVersion == session.AdoptedVersion) {
						adoptedAuth = candidate
					}
				}
			}
		}
		if adoptErr == "" {
			adoptErr = session.AdoptError
		}
		if adoptedAuth != nil {
			nowUTC := time.Now().UTC()
			resp["adopted"] = true
			resp["recovery_stage"] = adoptedAuth.RecoveryStageAt(nowUTC)
			resp["renewal_state"] = adoptedAuth.RenewalStateAt(nowUTC)
			resp["requires_sign_in"] = adoptedAuth.RequiresSignIn
			resp["inference_verified"] = adoptedAuth.InferenceVerified
			resp["renewal_verified"] = adoptedAuth.RenewalVerified
			resp["quota_blocked"] = adoptedAuth.RecoveryStageAt(nowUTC) == coreauth.RecoveryStageQuotaBlocked
		} else if session.Saved {
			resp["adopted"] = false
			resp["recovery_stage"] = coreauth.RecoveryStageCredentialSaved
			if adoptErr != "" {
				resp["adoption_error"] = adoptErr
			}
		}
		if session.VerifyError != "" {
			resp["verification_error"] = session.VerifyError
		}
	}
	c.JSON(http.StatusOK, resp)
}

func writePluginPollFailureStatus(c *gin.Context, state, message string) {
	errStatus, completed, committing, ok := oauthSessions.FailPendingPoll(state, message)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if completed {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	if committing {
		c.JSON(http.StatusOK, gin.H{"status": "wait"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "error", "error": errStatus})
}

func writeNonCommitPluginPollStatus(c *gin.Context, state string, allowPendingWait bool) {
	session, ok := oauthSessions.Get(state)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
		return
	}
	if session.Completed {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}
	if session.Status != "" {
		c.JSON(http.StatusOK, gin.H{"status": "error", "error": session.Status})
		return
	}
	if session.Committing || session.SIWCCommitting || allowPendingWait {
		c.JSON(http.StatusOK, gin.H{"status": "wait"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "error", "error": "unknown or expired state"})
}

func pluginLoginPollAuths(host *pluginhost.Host, resp pluginapi.AuthLoginPollResponse) []*coreauth.Auth {
	return pluginLoginPollAuthsWithProvider(host, "", resp)
}

func pluginLoginPollAuthsWithProvider(host *pluginhost.Host, provider string, resp pluginapi.AuthLoginPollResponse) []*coreauth.Auth {
	if host == nil {
		return nil
	}
	authDatas := resp.Auths
	if len(authDatas) == 0 {
		authDatas = []pluginapi.AuthData{resp.Auth}
	}
	records := make([]*coreauth.Auth, 0, len(authDatas))
	trimmedSessionProvider := strings.ToLower(strings.TrimSpace(provider))
	for _, authData := range authDatas {
		if strings.TrimSpace(authData.Provider) == "" && trimmedSessionProvider != "" {
			authData.Provider = trimmedSessionProvider
		}
		effectivePortal := trimmedSessionProvider
		hasExplicitHint := false
		for _, key := range []string{"oauth_provider", "portal"} {
			if authData.Attributes != nil {
				if v := strings.ToLower(strings.TrimSpace(authData.Attributes[key])); v != "" {
					effectivePortal = v
					hasExplicitHint = true
					break
				}
			}
			if authData.Metadata != nil {
				if raw, ok := authData.Metadata[key].(string); ok {
					if v := strings.ToLower(strings.TrimSpace(raw)); v != "" {
						effectivePortal = v
						hasExplicitHint = true
						break
					}
				}
			}
		}
		if !hasExplicitHint && ojson.ValidBytes(authData.StorageJSON) {
			for _, key := range []string{"oauth_provider", "portal"} {
				value := ojson.GetBytes(authData.StorageJSON, key)
				if value.Type == ojson.String {
					if hint := strings.ToLower(strings.TrimSpace(value.String())); hint != "" {
						effectivePortal = hint
						hasExplicitHint = true
						break
					}
				}
			}
		}
		isMultiEntry := host.HasMultipleAuthProviders(effectivePortal) || host.HasMultipleAuthProviders(authData.Provider)
		if effectivePortal != "" && (!strings.EqualFold(strings.TrimSpace(authData.Provider), effectivePortal) || hasExplicitHint || isMultiEntry) {
			if authData.Metadata == nil {
				authData.Metadata = make(map[string]any)
			}
			authData.Metadata["oauth_provider"] = effectivePortal
			if authData.Attributes == nil {
				authData.Attributes = make(map[string]string)
			}
			authData.Attributes["oauth_provider"] = effectivePortal
		}
		record := host.AuthDataToCoreAuth(authData, "", "")
		if record == nil {
			return nil
		}
		records = append(records, record)
	}
	return records
}

var authIdentityAccountIDKeys = []string{"account_id", "account_uuid", "sub", "user_id", "user_name"}

func authIdentityEmailAndAccountID(auth *coreauth.Auth) (email string, accountID string) {
	if auth == nil {
		return "", ""
	}
	if auth.Metadata != nil {
		for _, key := range authIdentityAccountIDKeys {
			if raw, ok := auth.Metadata[key].(string); ok {
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					accountID = trimmed
					break
				}
			}
		}
	}
	if accountID == "" && auth.Attributes != nil {
		for _, key := range authIdentityAccountIDKeys {
			if trimmed := strings.TrimSpace(auth.Attributes[key]); trimmed != "" {
				accountID = trimmed
				break
			}
		}
	}
	email = strings.TrimSpace(authEmail(auth))
	if auth.Storage != nil {
		switch storage := auth.Storage.(type) {
		case *codex.CodexTokenStorage:
			if storage != nil {
				if accountID == "" {
					accountID = strings.TrimSpace(storage.AccountID)
				}
				if email == "" {
					email = strings.TrimSpace(storage.Email)
				}
			}
		case *claude.ClaudeTokenStorage:
			if storage != nil {
				if accountID == "" {
					accountID = strings.TrimSpace(storage.AccountUUID)
				}
				if email == "" {
					email = strings.TrimSpace(storage.Email)
				}
			}
		case *xaiauth.TokenStorage:
			if storage != nil {
				if accountID == "" {
					accountID = strings.TrimSpace(storage.Subject)
				}
				if email == "" {
					email = strings.TrimSpace(storage.Email)
				}
			}
		case *metaauth.MetaTokenStorage:
			if storage != nil && email == "" {
				email = strings.TrimSpace(storage.Email)
			}
		}
	}
	if (accountID == "" || email == "") && auth.Storage != nil {
		if rawer, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
			if raw := rawer.RawJSON(); len(raw) > 0 {
				var rawMap map[string]any
				if json.Unmarshal(raw, &rawMap) == nil {
					if accountID == "" {
						for _, key := range authIdentityAccountIDKeys {
							if rawAcc, okAcc := rawMap[key].(string); okAcc {
								if trimmed := strings.TrimSpace(rawAcc); trimmed != "" {
									accountID = trimmed
									break
								}
							}
						}
					}
					if email == "" {
						rawEmail, _ := rawMap["email"].(string)
						email = strings.TrimSpace(rawEmail)
					}
				}
			}
		}
	}
	return email, accountID
}

func authIdentityOrganizationID(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Metadata != nil {
		if raw, ok := auth.Metadata["organization_uuid"].(string); ok {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				return trimmed
			}
		}
	}
	if auth.Attributes != nil {
		if trimmed := strings.TrimSpace(auth.Attributes["organization_uuid"]); trimmed != "" {
			return trimmed
		}
	}
	if storage, ok := auth.Storage.(*claude.ClaudeTokenStorage); ok && storage != nil {
		if trimmed := strings.TrimSpace(storage.OrganizationUUID); trimmed != "" {
			return trimmed
		}
	}
	if auth.Storage != nil {
		if rawer, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
			if raw := rawer.RawJSON(); len(raw) > 0 {
				var rawMap map[string]any
				if json.Unmarshal(raw, &rawMap) == nil {
					if rawOrg, okOrg := rawMap["organization_uuid"].(string); okOrg {
						if trimmed := strings.TrimSpace(rawOrg); trimmed != "" {
							return trimmed
						}
					}
				}
			}
		}
	}
	return ""
}

func applyPluginOAuthRecoveryTarget(target oauthRecoveryTarget, provider string, records []*coreauth.Auth) bool {
	if len(records) != 1 || records[0] == nil {
		return false
	}
	record := records[0]
	if !applyOAuthRecoveryTargetToRecord(target, record) {
		return false
	}
	if trimmedProvider := strings.ToLower(strings.TrimSpace(provider)); trimmedProvider != "" {
		if record.Metadata == nil {
			record.Metadata = make(map[string]any)
		}
		record.Metadata["oauth_provider"] = trimmedProvider
		record.Attributes["oauth_provider"] = trimmedProvider
		if setter, ok := record.Storage.(interface{ SetMetadata(map[string]any) }); ok {
			setter.SetMetadata(record.Metadata)
		}
	}
	return true
}

type savedPluginRecordRollback struct {
	savedPath          string
	diskPath           string
	existedOnDisk      bool
	prevDiskBytes      []byte
	savedDiskBytes     []byte
	hadRuntimeAuth     bool
	hadRecordIDAuth    bool
	hadFileDerivedAuth bool
	prevAuth           *coreauth.Auth
	record             *coreauth.Auth
}

func (h *Handler) candidatePluginRecordPath(record *coreauth.Auth) string {
	if h == nil || record == nil {
		return ""
	}
	if record.Attributes != nil {
		if p := strings.TrimSpace(record.Attributes[coreauth.AttributePath]); p != "" {
			return p
		}
	}
	name := firstNonEmpty(strings.TrimSpace(record.FileName), strings.TrimSpace(record.ID))
	if name == "" {
		return ""
	}
	if filepath.IsAbs(name) {
		return name
	}
	if cfg := h.configSnapshot(); cfg != nil && strings.TrimSpace(cfg.AuthDir) != "" {
		return filepath.Join(cfg.AuthDir, name)
	}
	return ""
}

// pluginLoginRecordHasPersistableContent reports whether a plugin login record
// carries anything to persist: a storage payload or non-empty metadata. A record
// with neither (only an ID/provider, nil Storage and nil/empty Metadata) is
// malformed. The FileTokenStore already rejects it with "nothing to persist", but
// saveTokenRecord's first-auth farm auto-enrollment populates record.Metadata with
// the enrollment flag before the store runs, which masks that guard and lets the
// store write a credential-less placeholder file. savePluginLoginRecords applies
// this check up front -- mirroring the store's own persistability precondition
// before the auto-enroll side effect -- and rolls the whole batch back so one bad
// poll result never leaves a stray or half-written credential on disk. Records
// that legitimately carry provider identity only in metadata (e.g. gemini-cli
// project records) still pass because their Metadata is non-empty.
func pluginLoginRecordHasPersistableContent(record *coreauth.Auth) bool {
	if record == nil {
		return false
	}
	return record.Storage != nil || len(record.Metadata) > 0
}

func (h *Handler) savePluginLoginRecords(ctx context.Context, records []*coreauth.Auth) error {
	if h != nil {
		h.pluginLoginSaveMu.Lock()
		defer h.pluginLoginSaveMu.Unlock()
	}
	rollbacks := make([]savedPluginRecordRollback, 0, len(records))
	for _, record := range records {
		if !pluginLoginRecordHasPersistableContent(record) {
			h.rollbackSavedPluginLoginRecords(ctx, rollbacks)
			identity := "<nil>"
			if record != nil {
				identity = firstNonEmpty(strings.TrimSpace(record.ID), strings.TrimSpace(record.FileName), "<unnamed>")
			}
			return fmt.Errorf("plugin login record %s has no credential material to persist", identity)
		}
		var rb savedPluginRecordRollback
		candidatePath := h.candidatePluginRecordPath(record)
		if candidatePath != "" {
			prevBytes, errRead := os.ReadFile(candidatePath)
			if errRead == nil {
				rb.existedOnDisk = true
				rb.prevDiskBytes = prevBytes
			} else if !os.IsNotExist(errRead) {
				h.rollbackSavedPluginLoginRecords(ctx, rollbacks)
				return fmt.Errorf("read existing auth file %s: %w", candidatePath, errRead)
			}
		}
		if h != nil && h.authManager != nil && record != nil {
			if recID := strings.TrimSpace(record.ID); recID != "" {
				if _, ok := h.authManager.GetByID(recID); ok {
					rb.hadRecordIDAuth = true
				}
			}
			if fileID := h.authIDForPath(candidatePath); fileID != "" {
				if _, ok := h.authManager.GetByID(fileID); ok {
					rb.hadFileDerivedAuth = true
				}
			}
			for _, candidateID := range []string{strings.TrimSpace(record.ID), h.authIDForPath(candidatePath)} {
				if candidateID == "" {
					continue
				}
				if existing, ok := h.authManager.GetByID(candidateID); ok && existing != nil {
					rb.hadRuntimeAuth = true
					rb.prevAuth = existing.Clone()
					break
				}
			}
		}
		savedPath, errSave := h.saveTokenRecord(ctx, record)
		rb.savedPath = strings.TrimSpace(savedPath)
		rb.diskPath = firstNonEmpty(rb.savedPath, candidatePath)
		rb.record = record
		if record != nil && record.Storage != nil {
			if rawer, ok := record.Storage.(interface{ RawJSON() []byte }); ok {
				rb.savedDiskBytes = rawer.RawJSON()
			}
		}
		if rb.savedPath != "" || rb.existedOnDisk || rb.hadRuntimeAuth {
			rollbacks = append(rollbacks, rb)
		}
		if errSave != nil {
			h.rollbackSavedPluginLoginRecords(ctx, rollbacks)
			return errSave
		}
	}
	return nil
}

func jsonPayloadsEqualOrBytesEqual(left, right []byte) bool {
	if strings.TrimSpace(string(left)) == strings.TrimSpace(string(right)) {
		return true
	}
	var leftVal, rightVal any
	if json.Unmarshal(left, &leftVal) != nil || json.Unmarshal(right, &rightVal) != nil {
		return false
	}
	return reflect.DeepEqual(leftVal, rightVal)
}

var errPluginRollbackSuperseded = errors.New("plugin login rollback superseded")

func (h *Handler) restoreOverwrittenPluginRecord(ctx context.Context, rb savedPluginRecordRollback, diskPath string) {
	if diskPath != "" && len(rb.prevDiskBytes) > 0 {
		if errWrite := os.WriteFile(diskPath, rb.prevDiskBytes, 0o600); errWrite != nil {
			log.WithError(errWrite).WithField("path", diskPath).Warn("failed to restore overwritten plugin auth token")
		}
	}
	if h == nil || (rb.prevAuth == nil && len(rb.prevDiskBytes) == 0) {
		return
	}
	store := h.tokenStoreWithBaseDir()
	if store == nil {
		return
	}
	if _, isFileStore := store.(*sdkAuth.FileTokenStore); isFileStore && diskPath != "" && len(rb.prevDiskBytes) > 0 {
		return
	}
	var diskMeta map[string]any
	if len(rb.prevDiskBytes) > 0 {
		_ = json.Unmarshal(rb.prevDiskBytes, &diskMeta)
	}
	var restoreRecord *coreauth.Auth
	if rb.prevAuth != nil {
		restoreRecord = rb.prevAuth.Clone()
		if len(diskMeta) > 0 {
			restoreRecord.Metadata = diskMeta
		}
	} else {
		provider := ""
		if diskMeta != nil {
			provider, _ = diskMeta["type"].(string)
		}
		if provider == "" && rb.record != nil {
			provider = rb.record.Provider
		}
		fileName := filepath.Base(diskPath)
		id := h.authIDForPath(diskPath)
		if rb.record != nil {
			if fileName == "" || fileName == "." {
				fileName = rb.record.FileName
			}
			if id == "" {
				id = rb.record.ID
			}
		}
		restoreRecord = &coreauth.Auth{
			ID:       firstNonEmpty(id, fileName),
			FileName: fileName,
			Provider: provider,
			Metadata: diskMeta,
			Attributes: map[string]string{
				coreauth.AttributePath: diskPath,
			},
		}
	}
	if len(diskMeta) > 0 {
		if disabled, ok := diskMeta["disabled"].(bool); ok {
			restoreRecord.Disabled = disabled
			if disabled {
				restoreRecord.Status = coreauth.StatusDisabled
			} else if restoreRecord.Status == coreauth.StatusDisabled {
				restoreRecord.Status = coreauth.StatusActive
			}
		}
	}
	if host := h.pluginHostSnapshot(); len(rb.prevDiskBytes) > 0 && host != nil {
		if restored := host.AuthDataToCoreAuth(pluginapi.AuthData{
			Provider:    restoreRecord.Provider,
			ID:          restoreRecord.ID,
			FileName:    restoreRecord.FileName,
			Label:       restoreRecord.Label,
			Prefix:      restoreRecord.Prefix,
			ProxyURL:    restoreRecord.ProxyURL,
			Disabled:    restoreRecord.Disabled,
			StorageJSON: rb.prevDiskBytes,
			Metadata:    restoreRecord.Metadata,
			Attributes:  restoreRecord.Attributes,
		}, diskPath, restoreRecord.FileName); restored != nil {
			restoreRecord.Storage = restored.Storage
		}
	}
	if _, errRestore := store.Save(ctx, restoreRecord); errRestore != nil {
		log.WithError(errRestore).WithField("path", diskPath).Warn("failed to restore overwritten plugin auth token in store")
	}
}

func (h *Handler) rollbackSavedPluginLoginRecords(ctx context.Context, rollbacks []savedPluginRecordRollback) {
	for i := len(rollbacks) - 1; i >= 0; i-- {
		rb := rollbacks[i]
		diskPath := strings.TrimSpace(rb.diskPath)
		savedPath := strings.TrimSpace(rb.savedPath)
		if rb.hadRuntimeAuth && rb.prevAuth != nil && h != nil && h.authManager != nil {
			_, _, errModify := h.authManager.Modify(coreauth.WithSkipPersist(ctx), rb.prevAuth.ID, 0, func(current *coreauth.Auth) error {
				currFP := authGrantFingerprint(current)
				if currFP != "" && currFP != authGrantFingerprint(rb.record) && currFP != authGrantFingerprint(rb.prevAuth) {
					return errPluginRollbackSuperseded
				}
				if rb.existedOnDisk && diskPath != "" {
					currentBytes, errRead := os.ReadFile(diskPath)
					if errRead != nil {
						return errPluginRollbackSuperseded
					}
					matchesSaved := len(rb.savedDiskBytes) == 0 || jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes)
					if !matchesSaved && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.prevDiskBytes) {
						return errPluginRollbackSuperseded
					}
					if matchesSaved {
						h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
					}
				} else if savedPath != "" {
					if diskPath != "" {
						if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil && len(rb.savedDiskBytes) > 0 && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes) {
							return errPluginRollbackSuperseded
						}
					}
					h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
				}
				*current = *rb.prevAuth.Clone()
				return nil
			})
			if !errors.Is(errModify, errPluginRollbackSuperseded) {
				removeNewID := func(extraID string) {
					if extraID == "" || extraID == rb.prevAuth.ID {
						return
					}
					_ = h.authManager.RemoveIf(ctx, extraID, func(current *coreauth.Auth) bool {
						if current == nil {
							return false
						}
						currFP := authGrantFingerprint(current)
						return currFP == "" || currFP == authGrantFingerprint(rb.record)
					})
				}
				if !rb.hadFileDerivedAuth {
					removeNewID(h.authIDForPath(savedPath))
				}
				if !rb.hadRecordIDAuth && rb.record != nil {
					removeNewID(strings.TrimSpace(rb.record.ID))
				}
			}
			continue
		}

		if !rb.hadRuntimeAuth && h != nil && h.authManager != nil && rb.record != nil {
			primaryID := firstNonEmpty(h.authIDForPath(savedPath), strings.TrimSpace(rb.record.ID))
			if primaryID != "" {
				superseded := false
				diskHandled := false
				removeMatching := func(current *coreauth.Auth) bool {
					if current != nil {
						currFP := authGrantFingerprint(current)
						if currFP != "" && currFP != authGrantFingerprint(rb.record) {
							superseded = true
							return false
						}
					}
					if !diskHandled {
						if rb.existedOnDisk && diskPath != "" {
							if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil {
								matchesSaved := len(rb.savedDiskBytes) == 0 || jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes)
								if !matchesSaved && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.prevDiskBytes) {
									superseded = true
									return false
								}
								if matchesSaved {
									h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
								}
							}
						} else if savedPath != "" {
							if diskPath != "" {
								if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil && len(rb.savedDiskBytes) > 0 && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes) {
									superseded = true
									return false
								}
							}
							if errDelete := h.deleteTokenRecord(ctx, savedPath); errDelete != nil {
								log.WithError(errDelete).WithField("path", savedPath).Warn("failed to roll back plugin auth token")
							}
						}
						diskHandled = true
					}
					return current != nil
				}
				_ = h.authManager.RemoveIf(ctx, primaryID, removeMatching)
				if !superseded {
					if altID := strings.TrimSpace(rb.record.ID); altID != "" && altID != primaryID {
						_ = h.authManager.RemoveIf(ctx, altID, removeMatching)
					}
				}
				continue
			}
		}

		diskSuperseded := false
		if rb.existedOnDisk && diskPath != "" {
			currentBytes, errRead := os.ReadFile(diskPath)
			if errRead == nil {
				matchesSaved := len(rb.savedDiskBytes) == 0 || jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes)
				if !matchesSaved {
					if !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.prevDiskBytes) {
						diskSuperseded = true
					}
				} else {
					h.restoreOverwrittenPluginRecord(ctx, rb, diskPath)
				}
			}
		} else if savedPath != "" {
			if diskPath != "" {
				if currentBytes, errRead := os.ReadFile(diskPath); errRead == nil && len(rb.savedDiskBytes) > 0 && !jsonPayloadsEqualOrBytesEqual(currentBytes, rb.savedDiskBytes) {
					diskSuperseded = true
				}
			}
			if !diskSuperseded {
				if errDelete := h.deleteTokenRecord(ctx, savedPath); errDelete != nil {
					log.WithError(errDelete).WithField("path", savedPath).Warn("failed to roll back plugin auth token")
				}
			}
		}
		if !diskSuperseded && !rb.hadRuntimeAuth && savedPath != "" {
			h.removeAuthsForPath(ctx, savedPath, savedPath)
		}
	}
}

// PopulateAuthContext extracts request info and adds it to the context
func PopulateAuthContext(ctx context.Context, c *gin.Context) context.Context {
	info := &coreauth.RequestInfo{
		Query:   c.Request.URL.Query(),
		Headers: c.Request.Header,
	}
	return coreauth.WithRequestInfo(ctx, info)
}
