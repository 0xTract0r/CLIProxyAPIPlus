package codex

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"golang.org/x/sync/singleflight"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestNewCodexAuthDoesNotSetRequestTimeout(t *testing.T) {
	if got := NewCodexAuth(nil).httpClient.Timeout; got != 0 {
		t.Fatalf("HTTP client timeout = %s, want zero", got)
	}
}

func TestRefreshTokens_UsesIndependentTimeout(t *testing.T) {
	resetCodexRefreshGroupForTest()
	defer resetCodexRefreshGroupForTest()

	callerCtx, cancelCaller := context.WithCancel(context.Background())
	cancelCaller()
	var requestDeadline time.Time
	auth := &CodexAuth{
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

func resetCodexRefreshGroupForTest() {
	codexRefreshGroup = singleflight.Group{}
	processRefreshJournal.mu.Lock()
	processRefreshJournal.receipts = nil
	processRefreshJournal.mu.Unlock()
}

func TestRefreshTokensWithRetry_NonRetryableOnlyAttemptsOnce(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "refresh_token_reused code",
			body: `{"error":"invalid_grant","code":"refresh_token_reused"}`,
			want: "refresh_token_reused",
		},
		{
			name: "already used description",
			body: `{"error":"invalid_grant","error_description":"Refresh token has already been used"}`,
			want: "already been used",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int32
			auth := &CodexAuth{
				httpClient: &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						atomic.AddInt32(&calls, 1)
						return &http.Response{
							StatusCode: http.StatusBadRequest,
							Body:       io.NopCloser(strings.NewReader(tt.body)),
							Header:     make(http.Header),
							Request:    req,
						}, nil
					}),
				},
			}

			_, err := auth.RefreshTokensWithRetry(context.Background(), "dummy_refresh_token", 3)
			if err == nil {
				t.Fatalf("expected error for non-retryable refresh failure")
			}
			if !strings.Contains(strings.ToLower(err.Error()), tt.want) {
				t.Fatalf("expected %q in error, got: %v", tt.want, err)
			}
			if got := atomic.LoadInt32(&calls); got != 1 {
				t.Fatalf("expected 1 refresh attempt, got %d", got)
			}
		})
	}
}

func TestCodexBareClientAppliesServingUserAgentOnRefresh(t *testing.T) {
	var captured *http.Request
	auth := &CodexAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				captured = req.Clone(req.Context())
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
		userAgent: codexOAuthUserAgent,
	}

	// The bare client used for background refresh must present the serving
	// User-Agent instead of an empty Go default. The request is sent before the
	// error response is parsed, so the captured request reflects the headers.
	_, _ = auth.RefreshTokensWithRetry(context.Background(), "refresh-token", 1)
	if captured == nil {
		t.Fatal("refresh request was not sent")
	}
	if got := captured.Header.Get("User-Agent"); got != codexOAuthUserAgent {
		t.Fatalf("User-Agent = %q, want %q", got, codexOAuthUserAgent)
	}
}

// TestNewCodexAuthWithProxyURL_UsesUtlsRefreshTransport asserts the bare codex
// OAuth refresh client no longer uses a Go-default *http.Transport (the
// anti-correlation leak 03117a8e signature) but the serving uTLS refresh round
// tripper (codex_rustls_native_v1). The deep profile/proxy/strict assertions live
// in the helps package test (oauth_refresh_utls_client_test.go).
func TestNewCodexAuthWithProxyURL_UsesUtlsRefreshTransport(t *testing.T) {
	cfg := &config.Config{SDKConfig: config.SDKConfig{ProxyURL: "socks5://proxy.example.com:1080"}}
	auth := NewCodexAuthWithProxyURL(cfg, "")

	if auth.httpClient == nil || auth.httpClient.Transport == nil {
		t.Fatal("expected non-nil refresh http client and transport")
	}
	if _, isStdlib := auth.httpClient.Transport.(*http.Transport); isStdlib {
		t.Fatal("codex refresh transport is *http.Transport (Go-default TLS); want serving uTLS refresh transport to avoid anti-correlation leak")
	}
}

// TestRefreshTokens_DeduplicatesConcurrentRefreshAcrossInstances is absorbed from
// upstream: concurrent RefreshTokens callers sharing a refresh token must collapse
// into a single upstream call via codexRefreshGroup. The dedup runs on top of the
// fork uTLS refresh client (o.httpClient), so this coexists with the anti-corr path.
func TestRefreshTokens_DeduplicatesConcurrentRefreshAcrossInstances(t *testing.T) {
	resetCodexRefreshGroupForTest()
	t.Cleanup(resetCodexRefreshGroupForTest)

	var calls int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		once.Do(func() { close(started) })
		<-release
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(`{
				"access_token":"new-access",
				"refresh_token":"new-refresh",
				"token_type":"Bearer",
				"expires_in":3600
			}`)),
			Header:  make(http.Header),
			Request: req,
		}, nil
	})
	authA := &CodexAuth{httpClient: &http.Client{Transport: transport}}
	authB := &CodexAuth{httpClient: &http.Client{Transport: transport}}

	results := make(chan *CodexTokenData, 2)
	errs := make(chan error, 2)
	runRefresh := func(auth *CodexAuth, launched chan<- struct{}) {
		if launched != nil {
			close(launched)
		}
		tokenData, errRefresh := auth.RefreshTokens(context.Background(), "shared-refresh-token")
		results <- tokenData
		errs <- errRefresh
	}

	go runRefresh(authA, nil)
	<-started

	secondLaunched := make(chan struct{})
	go runRefresh(authB, secondLaunched)
	<-secondLaunched
	time.Sleep(20 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected concurrent refresh to share a single upstream call, got %d", got)
	}
	close(release)

	for i := 0; i < 2; i++ {
		if errRefresh := <-errs; errRefresh != nil {
			t.Fatalf("expected refresh to succeed, got %v", errRefresh)
		}
		tokenData := <-results
		if tokenData == nil || tokenData.AccessToken != "new-access" || tokenData.RefreshToken != "new-refresh" {
			t.Fatalf("unexpected token data: %#v", tokenData)
		}
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected both refresh callers to share a single upstream call, got %d", got)
	}
}

// TestNewCodexAuthWithProxyURL_DirectOverrideStillConstructs asserts the "direct"
// proxy override is accepted and yields a usable uTLS refresh client (resolved to
// ModeDirect by proxyutil inside the round tripper's dialer). Proxy-vs-direct
// dialer correctness is asserted in the helps test. This replaces upstream's
// TestNewCodexAuthWithProxyURL_Override{DirectDisablesProxy,ProxyTakesPrecedence},
// which assume a Go-default *http.Transport the fork deliberately no longer uses.
func TestNewCodexAuthWithProxyURL_DirectOverrideStillConstructs(t *testing.T) {
	cfg := &config.Config{SDKConfig: config.SDKConfig{ProxyURL: "socks5://proxy.example.com:1080"}}
	auth := NewCodexAuthWithProxyURL(cfg, "direct")

	if auth.httpClient == nil || auth.httpClient.Transport == nil {
		t.Fatal("expected non-nil refresh http client and transport for direct override")
	}
	if _, isStdlib := auth.httpClient.Transport.(*http.Transport); isStdlib {
		t.Fatal("codex refresh (direct override) transport is *http.Transport; want serving uTLS refresh transport")
	}
}

func TestNewCodexAuthWithHTTPClientUsesCallerClientForTokenExchange(t *testing.T) {
	var captured *http.Request
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.Header = req.Header.Clone()
			if clone.Header.Get("User-Agent") == "" {
				clone.Header.Set("User-Agent", "managed-codex/26.318.11754")
			}
			if clone.Header.Get("Version") == "" {
				clone.Header.Set("Version", "26.318.11754")
			}
			if clone.Header.Get("Accept-Encoding") == "" {
				clone.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
			}
			if clone.Header.Get("Content-Type") == "" {
				clone.Header.Set("Content-Type", "should-not-be-used")
			}
			captured = clone
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(bytes.NewReader(gzipTestPayload(t, `{
					"access_token":"access-token",
					"refresh_token":"refresh-token",
					"id_token":"not-a-jwt",
					"token_type":"Bearer",
					"expires_in":3600
				}`))),
				Header: http.Header{
					"Content-Encoding": []string{"gzip"},
					"Content-Type":     []string{"application/json"},
				},
				Request: req,
			}, nil
		}),
	}
	auth := NewCodexAuthWithHTTPClient(client)

	bundle, err := auth.ExchangeCodeForTokens(context.Background(), "oauth-code", &PKCECodes{
		CodeVerifier:  "verifier",
		CodeChallenge: "challenge",
	})
	if err != nil {
		t.Fatalf("exchange code: %v", err)
	}
	if bundle == nil || bundle.TokenData.AccessToken != "access-token" || bundle.TokenData.RefreshToken != "refresh-token" {
		t.Fatalf("unexpected token bundle: %#v", bundle)
	}
	if captured == nil {
		t.Fatal("caller HTTP client was not used")
	}
	if captured.URL.String() != TokenURL {
		t.Fatalf("token URL = %q", captured.URL.String())
	}
	if captured.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Fatalf("Content-Type = %q", captured.Header.Get("Content-Type"))
	}
	if captured.Header.Get("Accept") != "application/json" {
		t.Fatalf("Accept = %q", captured.Header.Get("Accept"))
	}
	if captured.Header.Get("User-Agent") != "managed-codex/26.318.11754" {
		t.Fatalf("User-Agent = %q", captured.Header.Get("User-Agent"))
	}
	if captured.Header.Get("Version") != "26.318.11754" {
		t.Fatalf("Version = %q", captured.Header.Get("Version"))
	}
	if captured.Header.Get("Accept-Encoding") != "gzip, deflate, br, zstd" {
		t.Fatalf("Accept-Encoding = %q", captured.Header.Get("Accept-Encoding"))
	}
}

func TestExchangeCodeForTokensNonJSONResponseIncludesDiagnostics(t *testing.T) {
	auth := NewCodexAuthWithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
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

	_, err := auth.ExchangeCodeForTokens(context.Background(), "oauth-code", &PKCECodes{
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

func gzipTestPayload(t *testing.T, raw string) []byte {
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

func TestRefreshTokens_PlanTypeDefaultsToFreeWhenMissing(t *testing.T) {
	resetCodexRefreshGroupForTest()
	defer resetCodexRefreshGroupForTest()

	idTokenWithoutPlan := makeTestJWT(map[string]any{
		"email": "user@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acc-12345",
		},
	})

	auth := &CodexAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"access_token":"at-1","refresh_token":"rt-1","id_token":"` + idTokenWithoutPlan + `","token_type":"Bearer","expires_in":3600}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
	}

	tokenData, errRefresh := auth.RefreshTokens(context.Background(), "dummy-refresh")
	if errRefresh != nil {
		t.Fatalf("RefreshTokens failed: %v", errRefresh)
	}
	if tokenData == nil {
		t.Fatal("tokenData is nil")
	}
	if got := tokenData.PlanType; got != "free" {
		t.Fatalf("tokenData.PlanType = %q, want free", got)
	}
}

func TestRefreshTokens_ExtractsPlanTypeWhenPresent(t *testing.T) {
	resetCodexRefreshGroupForTest()
	defer resetCodexRefreshGroupForTest()

	idTokenWithPlan := makeTestJWT(map[string]any{
		"email": "user@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acc-12345",
			"chatgpt_plan_type":  "pro",
		},
	})

	auth := &CodexAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"access_token":"at-1","refresh_token":"rt-1","id_token":"` + idTokenWithPlan + `","token_type":"Bearer","expires_in":3600}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
	}

	tokenData, errRefresh := auth.RefreshTokens(context.Background(), "dummy-refresh")
	if errRefresh != nil {
		t.Fatalf("RefreshTokens failed: %v", errRefresh)
	}
	if tokenData == nil {
		t.Fatal("tokenData is nil")
	}
	if got := tokenData.PlanType; got != "pro" {
		t.Fatalf("tokenData.PlanType = %q, want pro", got)
	}
}

func TestCreateAndUpdateTokenStorage_PlanType(t *testing.T) {
	auth := NewCodexAuth(nil)

	// Test CreateTokenStorage with missing plan type
	bundleDefault := &CodexAuthBundle{
		TokenData: CodexTokenData{
			IDToken:     "id-tok",
			AccessToken: "acc-tok",
		},
	}
	storage := auth.CreateTokenStorage(bundleDefault)
	if storage.PlanType != "free" {
		t.Fatalf("storage.PlanType = %q, want free", storage.PlanType)
	}

	// Test UpdateTokenStorage with plan type
	auth.UpdateTokenStorage(storage, &CodexTokenData{
		IDToken:     "id-tok-2",
		AccessToken: "acc-tok-2",
		PlanType:    "team",
	})
	if storage.PlanType != "team" {
		t.Fatalf("updated storage.PlanType = %q, want team", storage.PlanType)
	}

	// Test UpdateTokenStorage with empty plan type defaults to free
	auth.UpdateTokenStorage(storage, &CodexTokenData{
		IDToken:     "id-tok-3",
		AccessToken: "acc-tok-3",
		PlanType:    "",
	})
	if storage.PlanType != "free" {
		t.Fatalf("updated storage.PlanType = %q, want free", storage.PlanType)
	}
}

func TestRefreshTokensWithRetry_TerminalGrantErrorsOnlyAttemptOnce(t *testing.T) {
	resetCodexRefreshGroupForTest()
	t.Cleanup(resetCodexRefreshGroupForTest)

	cases := []struct {
		name       string
		statusCode int
		body       string
		wantCalls  int32
	}{
		{
			name:       "refresh_token_reused",
			statusCode: http.StatusUnauthorized,
			body:       `{"error":{"message":"Your refresh token has already been used","code":"refresh_token_reused"}}`,
			wantCalls:  1,
		},
		{
			name:       "invalid_grant",
			statusCode: http.StatusBadRequest,
			body:       `{"error":"invalid_grant","error_description":"Refresh token not found or invalid"}`,
			wantCalls:  1,
		},
		{
			name:       "refresh_token_expired",
			statusCode: http.StatusUnauthorized,
			body:       `{"error":{"message":"Refresh token expired","code":"refresh_token_expired"}}`,
			wantCalls:  1,
		},
		{
			name:       "refresh_token_invalidated",
			statusCode: http.StatusUnauthorized,
			body:       `{"error":{"message":"Refresh token invalidated","code":"refresh_token_invalidated"}}`,
			wantCalls:  1,
		},
		{
			name:       "unqualified_503_does_not_retry",
			statusCode: http.StatusServiceUnavailable,
			body:       `{"error":"service_unavailable"}`,
			wantCalls:  1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetCodexRefreshGroupForTest()
			var calls int32
			auth := &CodexAuth{
				httpClient: &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						atomic.AddInt32(&calls, 1)
						return &http.Response{
							StatusCode: tc.statusCode,
							Body:       io.NopCloser(strings.NewReader(tc.body)),
							Header:     make(http.Header),
							Request:    req,
						}, nil
					}),
				},
			}

			_, errRefresh := auth.RefreshTokensWithRetry(context.Background(), "rt-"+tc.name, 2)
			if errRefresh == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if got := atomic.LoadInt32(&calls); got != tc.wantCalls {
				t.Fatalf("%s: RefreshTokensWithRetry attempts = %d, want %d", tc.name, got, tc.wantCalls)
			}
		})
	}
}
