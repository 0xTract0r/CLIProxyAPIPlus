package claude_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

// This file is an EXTERNAL test package (claude_test) on purpose. It must import
// helps to assert the Claude OAuth User-Agent floor against the serving
// device-profile floor, but package claude is itself imported by helps at runtime
// (helps/claude_cli_identity_seed.go -> auth/claude). An internal (package claude)
// test that imports helps therefore forms a test-time import cycle
// ("import cycle not allowed in test"). Running from claude_test breaks the cycle.
//
// The trade-off: the unexported claudeOAuthUserAgent constant and the
// ClaudeAuth.userAgent / ClaudeAuth.httpClient fields are no longer reachable, so
// every anti-correlation / identity assertion below is driven through the exported
// API (NewClaudeAuthWithHTTPClient / WithUserAgent / RefreshTokens) and the real
// outbound User-Agent captured on the wire. No UA-suffix / version / identity
// assertion is weakened; they are re-sourced from the exported surface instead of
// package internals.

// roundTripFunc is a local http.RoundTripper adapter for the capturing transports
// below. It is duplicated here (not shared with the package claude internal
// roundTripFunc) because this is a different package.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// oauthFloorUserAgent reconstructs the deliberately duplicated Claude OAuth floor
// User-Agent from the exported device high-water no-candidate fallback floor
// (helps.DefaultClaudeFingerprintUserAgent -> claudeNoCandidateFallbackUserAgent),
// mirroring exactly how the claude package builds its internal
// claudeOAuthUserAgent constant: "claude-cli/" + <fallback floor version> +
// " (external, cli)". Asserting the wire User-Agent against this reconstruction
// keeps the two floors in lockstep without reaching the unexported constant.
//
// fork(anticorr) device-version parity: production c6c3d3ab1 had a single
// 2.1.211 floor shared by serving and OAuth. v8 split the serving floor into a
// 2.1.321 detection floor and the production 2.1.211 no-candidate fallback; the
// OAuth token path pairs with the fallback (what a zero-observation account's
// serving egress actually presents), not with the detection floor.
func oauthFloorVersion(t *testing.T) string {
	t.Helper()
	version, ok := helps.ClaudeVersionFromUserAgent(helps.DefaultClaudeFingerprintUserAgent(nil))
	if !ok {
		t.Fatalf("fallback floor User-Agent %q does not parse", helps.DefaultClaudeFingerprintUserAgent(nil))
	}
	return version
}

func oauthFloorUserAgent(t *testing.T) string {
	t.Helper()
	return "claude-cli/" + oauthFloorVersion(t) + " (external, cli)"
}

// newCapturingClaudeAuth builds a ClaudeAuth whose refresh transport records the
// outbound User-Agent into *captured and returns a canned success response.
func newCapturingClaudeAuth(captured *string) *claude.ClaudeAuth {
	return claude.NewClaudeAuthWithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			*captured = req.Header.Get("User-Agent")
			return okClaudeRefreshResponse(req, "ua-cap-access", "ua-cap-refresh"), nil
		}),
	})
}

// TestClaudeOAuthUserAgentMatchesDeviceProfileFloor is the anti-drift guard for
// the deliberately duplicated Claude floor User-Agent. A freshly constructed
// ClaudeAuth defaults its OAuth User-Agent to the internal claudeOAuthUserAgent
// floor, so the wire User-Agent of a refresh IS exactly that floor. This test
// crosses the helps<->auth/claude boundary from the safe direction and fails if
// the OAuth floor ever diverges from the serving device-profile floor — e.g. the
// device-profile floor is modernized but the OAuth refresh/token path is left
// emitting a stale version.
func TestClaudeOAuthUserAgentMatchesDeviceProfileFloor(t *testing.T) {
	var captured string
	auth := newCapturingClaudeAuth(&captured)
	if _, err := auth.RefreshTokens(context.Background(), "ua-floor-refresh-token"); err != nil {
		t.Fatalf("refresh tokens: %v", err)
	}

	got, ok := helps.ClaudeVersionFromUserAgent(captured)
	if !ok {
		t.Fatalf("outbound OAuth User-Agent %q does not parse as a claude-cli User-Agent", captured)
	}
	want := oauthFloorVersion(t)
	if got != want {
		t.Fatalf("outbound OAuth User-Agent version = %q, device-profile fallback floor version = %q; keep the two floors in lockstep", got, want)
	}
	if wantUA := oauthFloorUserAgent(t); captured != wantUA {
		t.Fatalf("outbound OAuth User-Agent = %q, want %q (reconstructed from the device-profile fallback floor)", captured, wantUA)
	}
	// Production c6c3d3ab1 literal: the OAuth token path announces 2.1.211 when the
	// account has no persisted high-water.
	if captured != "claude-cli/2.1.211 (external, cli)" {
		t.Fatalf("outbound OAuth User-Agent = %q, want production c6c3d3ab1 floor claude-cli/2.1.211 (external, cli)", captured)
	}
}

// TestNewClaudeAuthWithHTTPClientDefaultsToOAuthFloorUserAgent is the negative
// regression test for the "reauth UA degrades to Go-http-client/1.1" bug:
// NewClaudeAuthWithHTTPClient previously left userAgent empty, so refresh
// requests picked up net/http's default User-Agent instead of any
// claude-cli-shaped identity. It must now default to the claudeOAuthUserAgent
// floor so egress never falls back to the Go stdlib default.
func TestNewClaudeAuthWithHTTPClientDefaultsToOAuthFloorUserAgent(t *testing.T) {
	var captured string
	auth := newCapturingClaudeAuth(&captured)

	if _, err := auth.RefreshTokens(context.Background(), "ua-floor-refresh-token"); err != nil {
		t.Fatalf("refresh tokens: %v", err)
	}

	if captured == "" {
		t.Fatal("expected a non-empty outbound User-Agent")
	}
	if captured == "Go-http-client/1.1" {
		t.Fatalf("outbound User-Agent regressed to the Go net/http default: %q", captured)
	}
	if want := oauthFloorUserAgent(t); captured != want {
		t.Fatalf("outbound User-Agent = %q, want the OAuth floor %q", captured, want)
	}
}

// TestClaudeAuthWithUserAgentOverridesFloor verifies that WithUserAgent lets
// callers raise the OAuth request User-Agent to an account's persisted
// device-profile high-water mark, taking priority over the generic floor.
func TestClaudeAuthWithUserAgentOverridesFloor(t *testing.T) {
	const highWaterUA = "claude-cli/2.1.209 (external, cli)"

	var captured string
	auth := newCapturingClaudeAuth(&captured).WithUserAgent(highWaterUA)

	if _, err := auth.RefreshTokens(context.Background(), "ua-highwater-refresh-token"); err != nil {
		t.Fatalf("refresh tokens: %v", err)
	}

	if captured != highWaterUA {
		t.Fatalf("outbound User-Agent = %q, want high-water override %q", captured, highWaterUA)
	}
}

// TestClaudeAuthWithUserAgentEmptyDoesNotOverrideFloor verifies that an empty (or
// whitespace-only) argument to WithUserAgent leaves the existing User-Agent (the
// claudeOAuthUserAgent floor) untouched, so callers that read a missing/blank
// high-water User-Agent can call WithUserAgent unconditionally without risking a
// downgrade to an empty / Go-default User-Agent. Verified at the wire level
// because the unexported userAgent field is not reachable from the external test
// package.
func TestClaudeAuthWithUserAgentEmptyDoesNotOverrideFloor(t *testing.T) {
	wantFloor := oauthFloorUserAgent(t)

	for _, arg := range []string{"", "   "} {
		var captured string
		auth := newCapturingClaudeAuth(&captured).WithUserAgent(arg)
		if _, err := auth.RefreshTokens(context.Background(), "ua-blank-refresh-token"); err != nil {
			t.Fatalf("refresh tokens after WithUserAgent(%q): %v", arg, err)
		}
		if captured == "" {
			t.Fatalf("WithUserAgent(%q) left an empty outbound User-Agent", arg)
		}
		if captured != wantFloor {
			t.Fatalf("WithUserAgent(%q) overrode the floor: outbound User-Agent = %q, want %q", arg, captured, wantFloor)
		}
	}
}

// okClaudeRefreshResponse builds a minimal successful token-refresh HTTP response
// for the capturing RoundTripper tests above.
func okClaudeRefreshResponse(req *http.Request, accessToken, refreshToken string) *http.Response {
	body := `{
		"access_token":"` + accessToken + `",
		"refresh_token":"` + refreshToken + `",
		"token_type":"Bearer",
		"expires_in":3600,
		"account":{"email_address":"ua-test@example.com"}
	}`
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Request:    req,
	}
}
