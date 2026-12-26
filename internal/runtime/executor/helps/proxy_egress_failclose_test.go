package helps

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

// The low-level fail-closed dialer tests (TestNewUtlsRoundTripperBlocksInvalidProxyDialer /
// TestNewUtlsRoundTripperValidProxyDialerNotBlocked) moved to the utlsclient package with the
// now-unexported *utlsRoundTripper / .dialer. The account-level egress guard below stays in
// package helps because it lives in the helps serving constructors (NewProxyAwareHTTPClient /
// NewUtlsHTTPClientForProfile, which take *cliproxyauth.Auth). To distinguish a live transport
// from a fail-closed blocking one without naming the unexported *fallbackRoundTripper, these
// tests assert on the exported utlsclient.RuntimeHelloObserver interface: a live serving
// fallbackRoundTripper implements it, the proxyutil blocking round tripper does not. The primary
// anti-correlation guarantee (RoundTrip returns ErrProxyEgressBlocked, zero network I/O) is kept.

// TestNewProxyAwareHTTPClientBlocksInvalidProxy verifies the account-level guard now
// covers the invalid case too (previously only empty was blocked): a request with an
// invalid proxy_url must never reach the network.
func TestNewProxyAwareHTTPClientBlocksInvalidProxy(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be reached when proxy_url is invalid")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewProxyAwareHTTPClient(
		context.Background(),
		&config.Config{},
		&cliproxyauth.Auth{ID: "acc-invalid-proxy", ProxyURL: "ftp://1.2.3.4:1080"},
		0,
	)

	req, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, errDo := client.Transport.RoundTrip(req)
	if errDo == nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		t.Fatal("expected RoundTrip to fail for account with invalid proxy_url, got nil error")
	}
}

// TestNewUtlsHTTPClientForProfileBlocksAccountWithoutUsableProxy verifies the codex
// serving constructor now fails closed for BOTH empty and invalid account proxies
// (it previously had no empty guard at all): the transport blocks and RoundTrip
// returns ErrProxyEgressBlocked, and it is not a live serving transport.
func TestNewUtlsHTTPClientForProfileBlocksAccountWithoutUsableProxy(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		proxy string
	}{
		{"empty", ""},
		{"invalid", "ftp://1.2.3.4:1080"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := NewUtlsHTTPClientForProfile(
				context.Background(),
				&config.Config{},
				&cliproxyauth.Auth{ID: "acc-" + tc.name, ProxyURL: tc.proxy},
				0,
				ClaudeCLIClientHelloProfileID,
			)
			// A blocked account must get the proxyutil blocking round tripper, which does
			// NOT implement RuntimeHelloObserver; only a live serving fallbackRoundTripper does.
			if _, ok := client.Transport.(RuntimeHelloObserver); ok {
				t.Fatalf("blocked account must not get a live (RuntimeHelloObserver) serving transport")
			}
			req, _ := http.NewRequest(http.MethodGet, "https://api.anthropic.com/v1/messages", nil)
			resp, err := client.Transport.RoundTrip(req)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if !errors.Is(err, proxyutil.ErrProxyEgressBlocked) {
				t.Fatalf("err = %v, want ErrProxyEgressBlocked", err)
			}
		})
	}
}

// TestNewUtlsHTTPClientForProfileAllowsInfraAndCtxRT verifies the guard's two
// exemptions: an infrastructure call (auth == nil) and an explicitly injected
// context RoundTripper are deliberate egress paths and must not be blocked.
func TestNewUtlsHTTPClientForProfileAllowsInfraAndCtxRT(t *testing.T) {
	t.Parallel()

	infra := NewUtlsHTTPClientForProfile(context.Background(), &config.Config{}, nil, 0, ClaudeCLIClientHelloProfileID)
	// An unblocked infra call gets a live serving fallbackRoundTripper, which implements
	// RuntimeHelloObserver; the fail-closed blocking round tripper does not.
	if _, ok := infra.Transport.(RuntimeHelloObserver); !ok {
		t.Fatalf("infra call (auth == nil) transport = %T, want a live RuntimeHelloObserver serving transport", infra.Transport)
	}

	called := false
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", utlsClientRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		called = true
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("{}")),
			Request:    req,
		}, nil
	}))
	client := NewUtlsHTTPClientForProfile(ctx, &config.Config{}, &cliproxyauth.Auth{ID: "acc-ctx"}, 0, ClaudeCLIClientHelloProfileID)
	resp, err := client.Get("https://api.anthropic.com/v1/messages")
	if err != nil {
		t.Fatalf("ctx RT client.Get error: %v", err)
	}
	if errClose := resp.Body.Close(); errClose != nil {
		t.Fatalf("close body: %v", errClose)
	}
	if !called {
		t.Fatal("expected injected context RoundTripper to handle the request (account not blocked)")
	}
}
