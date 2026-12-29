package claude

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type claudeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f claudeRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestExchangeCodeForTokensDecodesManagedHeaderCompressedResponse(t *testing.T) {
	var captured *http.Request
	auth := NewClaudeAuthWithHTTPClient(&http.Client{
		Transport: claudeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.Header = req.Header.Clone()
			if clone.Header.Get("User-Agent") == "" {
				clone.Header.Set("User-Agent", "claude-cli/2.0.0")
			}
			if clone.Header.Get("Accept-Encoding") == "" {
				clone.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
			}
			captured = clone
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(bytes.NewReader(gzipClaudeTestPayload(t, `{
					"access_token":"access-token",
					"refresh_token":"refresh-token",
					"token_type":"Bearer",
					"expires_in":3600,
					"account":{"email_address":"claude@example.com"}
				}`))),
				Header: http.Header{
					"Content-Encoding": []string{"gzip"},
					"Content-Type":     []string{"application/json"},
				},
				Request: req,
			}, nil
		}),
	})

	bundle, err := auth.ExchangeCodeForTokens(context.Background(), "oauth-code", "oauth-state", &PKCECodes{
		CodeVerifier:  "verifier",
		CodeChallenge: "challenge",
	})
	if err != nil {
		t.Fatalf("exchange code: %v", err)
	}
	if bundle == nil || bundle.TokenData.AccessToken != "access-token" || bundle.TokenData.RefreshToken != "refresh-token" {
		t.Fatalf("unexpected token bundle: %#v", bundle)
	}
	if bundle.TokenData.Email != "claude@example.com" {
		t.Fatalf("email = %q", bundle.TokenData.Email)
	}
	if captured == nil {
		t.Fatal("HTTP client was not used")
	}
	if captured.Header.Get("Accept-Encoding") != "gzip, deflate, br, zstd" {
		t.Fatalf("Accept-Encoding = %q", captured.Header.Get("Accept-Encoding"))
	}
}

func TestRefreshTokensDecodesManagedHeaderCompressedResponse(t *testing.T) {
	auth := NewClaudeAuthWithHTTPClient(&http.Client{
		Transport: claudeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("Accept-Encoding") == "" {
				req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(bytes.NewReader(gzipClaudeTestPayload(t, `{
					"access_token":"new-access-token",
					"refresh_token":"new-refresh-token",
					"token_type":"Bearer",
					"expires_in":3600,
					"account":{"email_address":"claude-refresh@example.com"}
				}`))),
				Header: http.Header{
					"Content-Encoding": []string{"gzip"},
					"Content-Type":     []string{"application/json"},
				},
				Request: req,
			}, nil
		}),
	})

	tokenData, err := auth.RefreshTokens(context.Background(), "refresh-token")
	if err != nil {
		t.Fatalf("refresh tokens: %v", err)
	}
	if tokenData == nil || tokenData.AccessToken != "new-access-token" || tokenData.RefreshToken != "new-refresh-token" {
		t.Fatalf("unexpected token data: %#v", tokenData)
	}
	if tokenData.Email != "claude-refresh@example.com" {
		t.Fatalf("email = %q", tokenData.Email)
	}
}

func TestExchangeCodeForTokensNonJSONResponseIncludesDiagnostics(t *testing.T) {
	auth := NewClaudeAuthWithHTTPClient(&http.Client{
		Transport: claudeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("\x1b[31mproxy returned a terminal banner")),
				Header: http.Header{
					"Content-Type": []string{"text/plain; charset=utf-8"},
				},
				Request: req,
			}, nil
		}),
	})

	_, err := auth.ExchangeCodeForTokens(context.Background(), "oauth-code", "oauth-state", &PKCECodes{
		CodeVerifier:  "verifier",
		CodeChallenge: "challenge",
	})
	if err == nil {
		t.Fatal("expected parse error")
	}
	msg := err.Error()
	for _, want := range []string{
		"failed to parse token response",
		"status=200",
		"content_type=text/plain; charset=utf-8",
		"content_encoding=<empty>",
		`body_preview="\x1b[31mproxy returned a terminal banner"`,
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q does not contain %q", msg, want)
		}
	}
}

func gzipClaudeTestPayload(t *testing.T, raw string) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write([]byte(raw)); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestNewAnthropicHttpClientDoesNotSetRequestTimeout(t *testing.T) {
	if got := NewAnthropicHttpClient(nil).Timeout; got != 0 {
		t.Fatalf("HTTP client timeout = %s, want zero", got)
	}
}

func TestRefreshTokens_UsesIndependentTimeout(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	callerCtx, cancelCaller := context.WithCancel(context.Background())
	cancelCaller()
	var requestDeadline time.Time
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var ok bool
				requestDeadline, ok = req.Context().Deadline()
				if !ok {
					t.Fatal("refresh request has no deadline")
				}
				if errContext := req.Context().Err(); errContext != nil {
					t.Fatalf("refresh request context is already done: %v", errContext)
				}
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(`{"error":"probe"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
	}

	_, err := auth.RefreshTokens(callerCtx, "independent-timeout-token")
	if err == nil {
		t.Fatal("expected refresh error")
	}
	if requestDeadline.IsZero() || !requestDeadline.After(time.Now()) {
		t.Fatalf("refresh deadline = %v, want a future deadline", requestDeadline)
	}
}

// jsonResponse builds a canned control-plane response for the fake transport.
func jsonResponse(req *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
		Request:    req,
	}
}

func TestExchangeCodeForTokensPersistsUpstreamAccountNoDevicePool(t *testing.T) {
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case TokenURL:
					if req.Method != http.MethodPost {
						t.Fatalf("token request = %s %s, want POST %s", req.Method, req.URL, TokenURL)
					}
					return jsonResponse(req, `{
						"access_token":"access",
						"refresh_token":"refresh",
						"token_type":"Bearer",
						"expires_in":3600,
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email_address":"user@example.com"},
						"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}
					}`), nil
				case ProfileURL:
					return jsonResponse(req, `{
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},
						"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}
					}`), nil
				case RolesURL:
					return jsonResponse(req, `{"roles":[]}`), nil
				default:
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
					return nil, nil
				}
			}),
		},
	}

	bundle, errExchange := auth.ExchangeCodeForTokens(context.Background(), "code", "state", &PKCECodes{CodeVerifier: "verifier"})
	if errExchange != nil {
		t.Fatalf("ExchangeCodeForTokens() error = %v", errExchange)
	}
	if bundle.TokenData.AccountUUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
		t.Fatalf("account UUID = %q, want OAuth response account", bundle.TokenData.AccountUUID)
	}
	if bundle.TokenData.OrganizationUUID != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" || bundle.TokenData.OrganizationName != "Example Org" {
		t.Fatalf("organization = %q/%q, want OAuth response organization", bundle.TokenData.OrganizationUUID, bundle.TokenData.OrganizationName)
	}
	// Production c6c3d3ab1 writes no device pool on login; the serving preparer
	// pins the salted SyntheticDeviceID on the first request instead.
	if len(bundle.DeviceIDs) != 0 {
		t.Fatalf("device pool length = %d, want 0 (production writes no login device pool)", len(bundle.DeviceIDs))
	}
	storage := auth.CreateTokenStorage(bundle)
	if storage.AccountUUID != bundle.TokenData.AccountUUID || storage.OrganizationUUID != bundle.TokenData.OrganizationUUID {
		t.Fatalf("storage account identity = %#v, want bundle identity", storage)
	}
	if len(storage.DeviceIDs) != 0 {
		t.Fatalf("storage device pool length = %d, want 0 (production writes no login device pool)", len(storage.DeviceIDs))
	}
}

// TestExchangeCodeForTokensUsesProductionTokenEndpointShape pins the login code
// exchange to production c6c3d3ab1: exactly one POST to
// api.anthropic.com/v1/oauth/token, a map-marshalled body (alphabetical keys),
// only Content-Type / Accept application/json / account User-Agent headers, no
// Authorization, and no companion /api/oauth/profile or claude_cli/roles lookups.
//
// fork(anticorr) OAuth egress parity: rewritten from the upstream
// TestExchangeCodeForTokensUsesNative220ControlPlaneShape (2959f9efb /
// f63a925d1), which pinned the platform.claude.com axios shape and the
// token -> profile -> roles sequence that production never sends.
func TestExchangeCodeForTokensUsesProductionTokenEndpointShape(t *testing.T) {
	var order []string
	var tokenHeaders http.Header
	var tokenBody []byte
	state := strings.Repeat("Ab9-_", 8) + "AbA"

	auth := &ClaudeAuth{
		userAgent: claudeOAuthUserAgent,
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				order = append(order, req.Method+" "+req.URL.String())
				if req.URL.String() != "https://api.anthropic.com/v1/oauth/token" || req.Method != http.MethodPost {
					t.Fatalf("unexpected OAuth request %s %s", req.Method, req.URL)
				}
				if req.Close {
					t.Fatal("exchange request Close = true, want false (production shape)")
				}
				tokenHeaders = req.Header.Clone()
				body, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					t.Fatal(errRead)
				}
				tokenBody = body
				return jsonResponse(req, `{"access_token":"access","refresh_token":"refresh","expires_in":28800,"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email_address":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}}`), nil
			}),
		},
	}

	bundle, errExchange := auth.ExchangeCodeForTokens(t.Context(), "auth-code", state, &PKCECodes{CodeVerifier: "verifier"})
	if errExchange != nil {
		t.Fatalf("ExchangeCodeForTokens() error = %v", errExchange)
	}

	if len(order) != 1 {
		t.Fatalf("login requests = %v, want exactly the token POST", order)
	}

	// Production marshals a map: encoding/json sorts the keys.
	wantBody := `{"client_id":"` + ClientID + `","code":"auth-code","code_verifier":"verifier","grant_type":"authorization_code","redirect_uri":"` + RedirectURI + `","state":"` + state + `"}`
	if got := string(tokenBody); got != wantBody {
		t.Fatalf("exchange body = %q, want %q", got, wantBody)
	}

	wantHeaders := http.Header{
		"Content-Type": {"application/json"},
		"Accept":       {"application/json"},
		"User-Agent":   {"claude-cli/2.1.211 (external, cli)"},
	}
	if len(tokenHeaders) != len(wantHeaders) {
		t.Fatalf("exchange headers = %v, want exactly %v", tokenHeaders, wantHeaders)
	}
	for name, want := range wantHeaders {
		if got := tokenHeaders.Values(name); len(got) != 1 || got[0] != want[0] {
			t.Fatalf("exchange %s = %q, want %q", name, got, want)
		}
	}

	// Identity comes from the token response itself.
	if bundle.TokenData.Email != "user@example.com" {
		t.Fatalf("email = %q, want token-response email", bundle.TokenData.Email)
	}
	if bundle.TokenData.AccountUUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
		t.Fatalf("account UUID = %q, want token-response account", bundle.TokenData.AccountUUID)
	}
}

func TestExchangeCodeForTokensSurvivesCompanionLookupFailure(t *testing.T) {
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == TokenURL {
					return jsonResponse(req, `{
						"access_token":"access",
						"refresh_token":"refresh",
						"expires_in":28800,
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email_address":"token@example.com"},
						"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Token Org"}
					}`), nil
				}
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body:       io.NopCloser(strings.NewReader(`{"error":"unavailable"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
	}

	bundle, errExchange := auth.ExchangeCodeForTokens(t.Context(), "code", "state", &PKCECodes{CodeVerifier: "verifier"})
	if errExchange != nil {
		t.Fatalf("companion lookup failure must not fail login, got %v", errExchange)
	}
	if bundle.TokenData.AccountUUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" || bundle.TokenData.Email != "token@example.com" {
		t.Fatalf("token-response identity must survive companion failure, got %#v", bundle.TokenData)
	}
	if bundle.TokenData.OrganizationName != "Token Org" {
		t.Fatalf("organization = %q, want token-response organization", bundle.TokenData.OrganizationName)
	}
}

type errorReader struct {
	err error
}

func (r *errorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func (r *errorReader) Close() error {
	return nil
}

func TestRefreshTokensWithRetry_DoesNotReplayAfterResponseReadError(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	var calls int32
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				atomic.AddInt32(&calls, 1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       &errorReader{err: io.ErrUnexpectedEOF},
					Header:     make(http.Header),
				}, nil
			}),
		},
	}

	_, err := auth.RefreshTokensWithRetry(context.Background(), "single-use-refresh-token", 3)
	if err == nil {
		t.Fatal("expected refresh error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected one refresh attempt after a response decode/read error, got %d", got)
	}
}

func TestRefreshTokensWithRetry_DoesNotReplayAfterJSONDecodeError(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	var calls int32
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				atomic.AddInt32(&calls, 1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`invalid json payload`)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}

	_, err := auth.RefreshTokensWithRetry(context.Background(), "single-use-refresh-token", 3)
	if err == nil {
		t.Fatal("expected refresh error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected one refresh attempt after a JSON decode error, got %d", got)
	}
}

func TestRefreshTokensWithRetry_DoesNotReplayAfterTransportError(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	var calls int32
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				atomic.AddInt32(&calls, 1)
				return nil, errors.New("connection reset by peer")
			}),
		},
	}

	_, err := auth.RefreshTokensWithRetry(context.Background(), "single-use-refresh-token", 3)
	if err == nil {
		t.Fatal("expected refresh error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected one refresh attempt after an ambiguous transport error, got %d", got)
	}
}

func TestRefreshTokensWithRetry_429BlocksImmediateReplay(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	var calls int32
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				atomic.AddInt32(&calls, 1)
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Body:       io.NopCloser(strings.NewReader(`{"error":"rate_limited"}`)),
					Header:     http.Header{"Retry-After": []string{"60"}},
					Request:    req,
				}, nil
			}),
		},
	}

	_, err := auth.RefreshTokensWithRetry(context.Background(), "dummy_refresh_token", 3)
	if err == nil {
		t.Fatalf("expected 429 refresh error")
	}
	if !strings.Contains(err.Error(), "status 429") {
		t.Fatalf("expected status 429 in error, got %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected 1 refresh attempt after 429, got %d", got)
	}

	_, err = auth.RefreshTokensWithRetry(context.Background(), "dummy_refresh_token", 3)
	if err == nil {
		t.Fatalf("expected immediate blocked refresh error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected blocked retry to avoid a second refresh call, got %d attempts", got)
	}
	if blockedUntil := claudeRefreshBlockedUntil("dummy_refresh_token"); !blockedUntil.After(time.Now()) {
		t.Fatalf("expected blocked-until timestamp to be set, got %v", blockedUntil)
	}
}

func TestRefreshTokens_DeduplicatesConcurrentRefresh(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	var tokenCalls int32
	var profileCalls int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case RefreshTokenURL:
					atomic.AddInt32(&tokenCalls, 1)
					once.Do(func() { close(started) })
					<-release
					return &http.Response{
						StatusCode: http.StatusOK,
						Body: io.NopCloser(strings.NewReader(`{
							"access_token":"new-access",
							"refresh_token":"new-refresh",
							"token_type":"Bearer",
							"expires_in":3600,
							"scope":"user:profile user:inference"
						}`)),
						Header:  make(http.Header),
						Request: req,
					}, nil
				case ProfileURL:
					atomic.AddInt32(&profileCalls, 1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Body: io.NopCloser(strings.NewReader(`{
							"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"shared@example.com"},
							"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Shared Org"}
						}`)),
						Header:  make(http.Header),
						Request: req,
					}, nil
				default:
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
					return nil, nil
				}
			}),
		},
	}

	results := make(chan *ClaudeTokenData, 2)
	errs := make(chan error, 2)
	runRefresh := func() {
		td, err := auth.RefreshTokens(context.Background(), "shared-refresh-token")
		results <- td
		errs <- err
	}

	go runRefresh()
	go runRefresh()

	<-started
	time.Sleep(20 * time.Millisecond)
	if got := atomic.LoadInt32(&tokenCalls); got != 1 {
		t.Fatalf("expected concurrent refresh to share a single upstream call, got %d", got)
	}
	close(release)

	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("expected refresh to succeed, got %v", err)
		}
		td := <-results
		if td == nil || td.AccessToken != "new-access" {
			t.Fatalf("expected refreshed access token, got %#v", td)
		}
		// fork(anticorr) OAuth egress parity: production c6c3d3ab1 refresh never
		// issues a follow-up /api/oauth/profile, so no profile identity is merged
		// into the token data.
		if td.AccountUUID != "" || td.OrganizationUUID != "" || td.OrganizationName != "" {
			t.Fatalf("refresh must not merge companion profile identity, got %#v", td)
		}
	}
	if got := atomic.LoadInt32(&tokenCalls); got != 1 {
		t.Fatalf("expected exactly 1 upstream refresh call, got %d", got)
	}
	if got := atomic.LoadInt32(&profileCalls); got != 0 {
		t.Fatalf("expected no OAuth profile call after refresh (production parity), got %d", got)
	}
}

// TestRefreshTokensUsesProductionTokenEndpointShape pins the refresh wire shape
// to production c6c3d3ab1: one POST to api.anthropic.com/v1/oauth/token with the
// body {client_id, grant_type, refresh_token} (no scope) and only Content-Type /
// Accept application/json / account User-Agent headers — no axios
// Accept-Encoding, no Connection: close, no one-shot Close — and no follow-up
// /api/oauth/profile request.
//
// fork(anticorr) OAuth egress parity: rewritten from the upstream
// TestRefreshTokensUsesNative220ControlPlaneShape (2959f9efb / f63a925d1), which
// pinned the platform.claude.com axios shape plus a profile lookup that
// production never sends.
func TestRefreshTokensUsesProductionTokenEndpointShape(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	const refreshToken = "placeholder-refresh"
	var requests []string
	auth := &ClaudeAuth{
		userAgent: claudeOAuthUserAgent,
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.Method+" "+req.URL.String())
				if req.URL.String() != "https://api.anthropic.com/v1/oauth/token" {
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
				}
				if req.Method != http.MethodPost {
					t.Fatalf("refresh method = %s, want POST", req.Method)
				}
				body, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					t.Fatal(errRead)
				}
				wantBody := `{"client_id":"` + ClientID + `","grant_type":"refresh_token","refresh_token":"` + refreshToken + `"}`
				if got := string(body); got != wantBody {
					t.Fatalf("refresh body = %q, want %q", got, wantBody)
				}
				wantHeaders := http.Header{
					"Content-Type": {"application/json"},
					"Accept":       {"application/json"},
					"User-Agent":   {"claude-cli/2.1.211 (external, cli)"},
				}
				if len(req.Header) != len(wantHeaders) {
					t.Fatalf("refresh headers = %v, want exactly %v", req.Header, wantHeaders)
				}
				for name, want := range wantHeaders {
					if got := req.Header.Values(name); len(got) != 1 || got[0] != want[0] {
						t.Fatalf("%s = %q, want %q", name, got, want)
					}
				}
				if req.Close {
					t.Fatal("refresh request Close = true, want false (production keeps the connection reusable)")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"new-access","expires_in":3600}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
	}

	tokenData, errRefresh := auth.RefreshTokens(t.Context(), refreshToken)
	if errRefresh != nil {
		t.Fatalf("RefreshTokens() error = %v", errRefresh)
	}
	if len(requests) != 1 {
		t.Fatalf("refresh requests = %v, want exactly the token POST", requests)
	}
	if tokenData.RefreshToken != refreshToken {
		t.Fatalf("refresh token fallback = %q, want original placeholder", tokenData.RefreshToken)
	}
	if tokenData.AccountUUID != "" || tokenData.OrganizationUUID != "" {
		t.Fatalf("refresh must not merge companion profile identity: %#v", tokenData)
	}
}

func TestFetchOAuthProfile(t *testing.T) {
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.String() != ProfileURL {
					t.Fatalf("profile request = %s %s, want GET %s", req.Method, req.URL, ProfileURL)
				}
				if got := req.Header.Get("Authorization"); got != "Bearer test-access" {
					t.Fatalf("Authorization = %q, want bearer token", got)
				}
				wantHeaders := map[string]string{
					"Accept":          "application/json, text/plain, */*",
					"Content-Type":    "application/json",
					"Cache-Control":   "no-cache",
					"User-Agent":      "axios/1.15.2",
					"Accept-Encoding": "gzip, compress, deflate, br",
					"Connection":      "close",
				}
				for name, want := range wantHeaders {
					if got := req.Header.Get(name); got != want {
						t.Fatalf("%s = %q, want %q", name, got, want)
					}
				}
				if !req.Close {
					t.Fatal("profile request Close = false, want true")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body: io.NopCloser(strings.NewReader(`{
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},
						"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}
					}`)),
					Header:  make(http.Header),
					Request: req,
				}, nil
			}),
		},
	}

	profile, errProfile := auth.FetchOAuthProfile(context.Background(), "test-access")
	if errProfile != nil {
		t.Fatalf("FetchOAuthProfile() error = %v", errProfile)
	}
	if profile.Account.UUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" || profile.Account.Email != "user@example.com" {
		t.Fatalf("account = %#v, want upstream profile account", profile.Account)
	}
	if profile.Organization.UUID != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" || profile.Organization.Name != "Example Org" {
		t.Fatalf("organization = %#v, want upstream profile organization", profile.Organization)
	}
}

func TestUpdateTokenStoragePreservesAccountWhenRefreshOmitsIt(t *testing.T) {
	storage := &ClaudeTokenStorage{
		Email:            "user@example.com",
		AccountUUID:      "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		OrganizationUUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		OrganizationName: "Example Org",
	}
	(&ClaudeAuth{}).UpdateTokenStorage(storage, &ClaudeTokenData{
		AccessToken:  "new-access",
		RefreshToken: "new-refresh",
		Expire:       "2099-01-01T00:00:00Z",
	})

	if storage.Email != "user@example.com" {
		t.Fatalf("email = %q, want preserved", storage.Email)
	}
	if storage.AccountUUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
		t.Fatalf("account UUID = %q, want preserved", storage.AccountUUID)
	}
	if storage.OrganizationUUID != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" || storage.OrganizationName != "Example Org" {
		t.Fatalf("organization = %q/%q, want preserved", storage.OrganizationUUID, storage.OrganizationName)
	}
}
