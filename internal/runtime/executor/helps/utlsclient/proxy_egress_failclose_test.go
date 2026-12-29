package utlsclient

import (
	"errors"
	"testing"

	tls "github.com/refraction-networking/utls"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

// TestNewUtlsRoundTripperBlocksInvalidProxyDialer verifies that a present-but-invalid
// proxy_url installs a fail-closed blocking dialer: the very first dial fails with
// ErrProxyEgressBlocked and returns no connection (proving zero I/O / zero direct
// dial). This is the anti-correlation guarantee: an invalid proxy must never fall
// through to a direct connection that would expose the real server IP.
func TestNewUtlsRoundTripperBlocksInvalidProxyDialer(t *testing.T) {
	t.Parallel()

	invalidProxies := []string{
		"ftp://1.2.3.4:1080",  // unsupported scheme
		"socks5://h:notaport", // malformed port
		"garbage",             // no scheme/host
		"http://ho%zzst:1080", // invalid percent-encoding
	}
	for _, proxyURL := range invalidProxies {
		proxyURL := proxyURL
		t.Run(proxyURL, func(t *testing.T) {
			t.Parallel()
			rt := newUtlsRoundTripper(proxyURL, tls.HelloChrome_133)
			conn, err := rt.dialer.Dial("tcp", "api.anthropic.com:443")
			if conn != nil {
				_ = conn.Close()
				t.Fatalf("expected nil conn (no dial) for invalid proxy %q", proxyURL)
			}
			if !errors.Is(err, proxyutil.ErrProxyEgressBlocked) {
				t.Fatalf("err = %v, want ErrProxyEgressBlocked for invalid proxy %q", err, proxyURL)
			}
		})
	}
}

// TestNewUtlsRoundTripperValidProxyDialerNotBlocked is the negative control: a valid
// socks5 proxy URL must NOT be treated as blocked. Dialing an unbound local proxy
// still fails, but with a real network error, never the fail-closed sentinel.
func TestNewUtlsRoundTripperValidProxyDialerNotBlocked(t *testing.T) {
	t.Parallel()

	rt := newUtlsRoundTripper("socks5://127.0.0.1:1080", tls.HelloChrome_133)
	conn, err := rt.dialer.Dial("tcp", "api.anthropic.com:443")
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil {
		t.Fatal("expected a network error dialing an unbound local socks5 proxy")
	}
	if errors.Is(err, proxyutil.ErrProxyEgressBlocked) {
		t.Fatal("valid socks5 proxy must not be treated as fail-closed blocked")
	}
}
