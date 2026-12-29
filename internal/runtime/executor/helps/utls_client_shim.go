package helps

import (
	"context"
	"net"
	"net/http"
	"strings"
	"time"

	tls "github.com/refraction-networking/utls"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/utlsclient"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	"golang.org/x/net/proxy"
)

// The uTLS round tripper machinery (ClientHello specs, strict/no-downgrade
// handshake, codex-rs WS dialer, OAuth refresh client, claude header-order
// replay) lives in the leaf package utlsclient. It was split out of package
// helps so internal/auth/claude and internal/auth/codex can import the OAuth
// refresh client WITHOUT the import cycle helps<->auth/*. This file re-exports
// the former helps-local uTLS API so every existing caller (executor, sdk, api,
// cmd, and the helps siblings) keeps using helps.* unchanged. The fingerprint /
// ClientHello logic was moved byte-for-byte; nothing here changes it.

// Exported ClientHello profile IDs (re-exported for external callers).
const (
	// ClaudeCLIClientHelloProfileID is the claude-cli (Node/OpenSSL) profile.
	ClaudeCLIClientHelloProfileID = utlsclient.ClaudeCLIClientHelloProfileID
	// CodexRustlsClientHelloProfileID is the codex-rs (Rust/rustls) profile.
	CodexRustlsClientHelloProfileID = utlsclient.CodexRustlsClientHelloProfileID
)

// claudeCLIClientHelloProfileID is the unexported alias still referenced by
// transport_profile.go.
const claudeCLIClientHelloProfileID = utlsclient.ClaudeCLIClientHelloProfileID

// RuntimeHelloState and RuntimeHelloObserver are aliases of the utlsclient types
// so helps.RuntimeHelloState / helps.RuntimeHelloObserver keep resolving for the
// provider TLS probe and any external observer.
type (
	RuntimeHelloState    = utlsclient.RuntimeHelloState
	RuntimeHelloObserver = utlsclient.RuntimeHelloObserver
)

// --- unexported shims used by the helps siblings (transport_profile.go,
// tls_evidence_probe.go, tls_evidence_capture.go) ---

func resolveClaudeClientHelloID(profileID string) (tls.ClientHelloID, bool) {
	return utlsclient.ResolveClaudeClientHelloID(profileID)
}

func newUtlsRoundTripper(proxyURL string, clientHello tls.ClientHelloID) http.RoundTripper {
	return utlsclient.NewUtlsRoundTripper(proxyURL, clientHello)
}

func newDiagnosticUtlsRoundTripper(dialer proxy.Dialer, clientHello tls.ClientHelloID) http.RoundTripper {
	return utlsclient.NewDiagnosticUtlsRoundTripper(dialer, clientHello)
}

func standardTransportForProxy(proxyURL string) http.RoundTripper {
	return utlsclient.StandardTransportForProxy(proxyURL)
}

// --- exported shims (re-exported for callers outside helps) ---

// NewUtlsRoundTripperForProfile re-exports utlsclient.NewUtlsRoundTripperForProfile.
func NewUtlsRoundTripperForProfile(proxyURL string, profileID string) http.RoundTripper {
	return utlsclient.NewUtlsRoundTripperForProfile(proxyURL, profileID)
}

// NewUtlsRoundTripperForProfileWithHeaderOrder re-exports the header-order variant.
func NewUtlsRoundTripperForProfileWithHeaderOrder(proxyURL string, profileID string, replayClaudeHeaderOrder bool) http.RoundTripper {
	return utlsclient.NewUtlsRoundTripperForProfileWithHeaderOrder(proxyURL, profileID, replayClaudeHeaderOrder)
}

// NewCodexRustlsTLSDialer re-exports the codex-rs WebSocket TLS dialer builder.
func NewCodexRustlsTLSDialer(proxyURL string) (func(ctx context.Context, network, addr string) (net.Conn, error), error) {
	return utlsclient.NewCodexRustlsTLSDialer(proxyURL)
}

// NewOAuthRefreshUtlsHTTPClient re-exports the OAuth token exchange/refresh client.
func NewOAuthRefreshUtlsHTTPClient(proxyURL string, profileID string, timeout time.Duration) *http.Client {
	return utlsclient.NewOAuthRefreshUtlsHTTPClient(proxyURL, profileID, timeout)
}

// --- the two serving HTTP clients stay in package helps because they take a
// *cliproxyauth.Auth (sdk/cliproxy/auth imports internal/auth/codex, so the
// utlsclient leaf must NOT import it). Their uTLS round tripper construction is
// delegated verbatim to utlsclient.NewServingUtlsRoundTripper; the account-level
// egress guard and context RoundTripper injection stay here. ---

// NewUtlsHTTPClient creates an HTTP client that replicates the real codex-rs
// (rustls) ClientHello for protected API hosts. Its only production caller is the
// codex executor (chatgpt.com), so the default profile is the codex-rs
// HelloCustom profile in no-downgrade (strict) mode. Behavior is unchanged from
// the previous helps implementation.
func NewUtlsHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, timeout time.Duration) *http.Client {
	return NewUtlsHTTPClientForProfile(ctx, cfg, auth, timeout, utlsclient.CodexRustlsClientHelloProfileID)
}

// NewUtlsHTTPClientForProfile builds the codex serving uTLS HTTP client. The uTLS
// round tripper (profile resolution, customSpecID, no-downgrade) is produced by
// utlsclient.NewServingUtlsRoundTripper; the account egress guard and context
// RoundTripper injection remain here (they depend on *cliproxyauth.Auth).
func NewUtlsHTTPClientForProfile(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, timeout time.Duration, profileID string) *http.Client {
	var proxyURL string
	if auth != nil {
		proxyURL = strings.TrimSpace(auth.ProxyURL)
	}
	if proxyURL == "" && cfg != nil {
		proxyURL = strings.TrimSpace(cfg.ProxyURL)
	}

	// Account-level egress guard (codex serving path, which previously had NO
	// empty-proxy guard). When an account-scoped request resolves to no proxy
	// (empty) or a present-but-invalid proxy_url, refuse to build a direct/utls
	// transport that would dial out under the account identity and expose the real
	// server IP. An explicitly injected context RoundTripper is a deliberate
	// caller-controlled egress path and is exempt; auth == nil is an infrastructure
	// call, not account egress; explicit direct/none and valid proxies pass through
	// (accountProxyBlockReason returns "").
	if auth != nil && !hasContextRoundTripper(ctx) {
		if reason := accountProxyBlockReason(proxyURL); reason != "" {
			logEgressBlocked(reason, auth.ID, "")
			client := &http.Client{Transport: proxyutil.BlockingRoundTripper()}
			if timeout > 0 {
				client.Timeout = timeout
			}
			return client
		}
	}

	var ctxRoundTripper http.RoundTripper
	if ctx != nil {
		ctxRoundTripper, _ = ctx.Value("cliproxy.roundtripper").(http.RoundTripper)
	}

	var utlsRT http.RoundTripper = utlsclient.NewServingUtlsRoundTripper(proxyURL, profileID)
	standardTransport := utlsclient.StandardTransportForProxy(proxyURL)
	if proxyURL == "" && ctxRoundTripper != nil {
		utlsRT = ctxRoundTripper
		standardTransport = ctxRoundTripper
	}

	client := &http.Client{
		Transport: utlsclient.NewFallbackRoundTripper(utlsRT, standardTransport),
	}
	if timeout > 0 {
		client.Timeout = timeout
	}
	return client
}
