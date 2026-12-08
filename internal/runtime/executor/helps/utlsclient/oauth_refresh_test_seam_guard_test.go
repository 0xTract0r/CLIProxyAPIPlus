package utlsclient

import (
	"crypto/x509"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// seamGuardRoundTripper is an inert RoundTripper used to assert the transport seam
// replaces the client transport without any real network dial.
type seamGuardRoundTripper struct{}

func (seamGuardRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusTeapot, Header: make(http.Header), Body: http.NoBody}, nil
}

// TestOAuthRefreshTransportSeamDefaultsNil asserts the anti-correlation invariant
// that the full-transport seam is unset by default, so production refresh clients
// keep the strict uTLS round tripper.
func TestOAuthRefreshTransportSeamDefaultsNil(t *testing.T) {
	if testOnlyRefreshTransport != nil {
		t.Fatalf("testOnlyRefreshTransport must default to nil (strict uTLS); got %T", testOnlyRefreshTransport)
	}
	client := NewOAuthRefreshUtlsHTTPClient("", CodexRustlsClientHelloProfileID, time.Second)
	if _, ok := client.Transport.(*oauthRefreshRoundTripper); !ok {
		t.Fatalf("production refresh client transport = %T, want *oauthRefreshRoundTripper", client.Transport)
	}
}

// TestOAuthRefreshTransportSeamIsTestOnlyAndRestorable asserts the seam only takes
// effect for clients built after SetOAuthRefreshTransportForTest and that the
// restore func fully reverts it to the strict uTLS default.
func TestOAuthRefreshTransportSeamIsTestOnlyAndRestorable(t *testing.T) {
	rt := seamGuardRoundTripper{}
	restore := SetOAuthRefreshTransportForTest(rt)

	client := NewOAuthRefreshUtlsHTTPClient("", CodexRustlsClientHelloProfileID, time.Second)
	if client.Transport != http.RoundTripper(rt) {
		t.Fatalf("seam not applied: transport = %T, want seamGuardRoundTripper", client.Transport)
	}

	restore()
	if testOnlyRefreshTransport != nil {
		t.Fatalf("restore did not revert seam: testOnlyRefreshTransport = %T, want nil", testOnlyRefreshTransport)
	}
	after := NewOAuthRefreshUtlsHTTPClient("", CodexRustlsClientHelloProfileID, time.Second)
	if _, ok := after.Transport.(*oauthRefreshRoundTripper); !ok {
		t.Fatalf("post-restore refresh client transport = %T, want *oauthRefreshRoundTripper", after.Transport)
	}
}

// TestOAuthRefreshTransportSeamHasNoProductionSetter walks the module and asserts no
// non-test Go file assigns the seam var or calls its test-only setter, so production
// refresh always keeps the strict uTLS round tripper.
func TestOAuthRefreshTransportSeamHasNoProductionSetter(t *testing.T) {
	moduleRoot := findModuleRoot(t)

	const seamDefFile = "oauth_refresh_test_seam.go"

	err := filepath.Walk(moduleRoot, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			base := info.Name()
			if base == ".git" || base == "vendor" || base == "node_modules" || base == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if filepath.Base(path) == seamDefFile {
			return nil
		}
		data, errRead := os.ReadFile(path)
		if errRead != nil {
			return errRead
		}
		content := string(data)
		if strings.Contains(content, "SetOAuthRefreshTransportForTest(") {
			t.Errorf("production file %s calls SetOAuthRefreshTransportForTest; the transport seam must stay test-only", path)
		}
		if strings.Contains(content, "testOnlyRefreshTransport =") &&
			!strings.Contains(content, "= testOnlyRefreshTransport") {
			t.Errorf("production file %s assigns testOnlyRefreshTransport; production must leave it nil", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk module tree: %v", err)
	}
}

// TestOAuthRefreshRootCAsSeamDefaultsNil asserts the anti-correlation invariant
// that the cert-trust seam is unset by default, so production refresh clients
// verify against the system root store.
func TestOAuthRefreshRootCAsSeamDefaultsNil(t *testing.T) {
	if testOnlyRefreshRootCAs != nil {
		t.Fatalf("testOnlyRefreshRootCAs must default to nil (system roots); got %p", testOnlyRefreshRootCAs)
	}

	// With the seam unset, the OAuth refresh round tripper must carry a nil trust
	// anchor (system roots, full verification).
	client := NewOAuthRefreshUtlsHTTPClient("", CodexRustlsClientHelloProfileID, time.Second)
	refreshRT, ok := client.Transport.(*oauthRefreshRoundTripper)
	if !ok {
		t.Fatalf("refresh client transport = %T, want *oauthRefreshRoundTripper", client.Transport)
	}
	utlsRT, ok := refreshRT.utls.(*utlsRoundTripper)
	if !ok {
		t.Fatalf("refresh uTLS transport = %T, want *utlsRoundTripper", refreshRT.utls)
	}
	if utlsRT.rootCAs != nil {
		t.Fatalf("production refresh round tripper rootCAs = %p, want nil (system roots)", utlsRT.rootCAs)
	}
}

// TestOAuthRefreshRootCAsSeamIsTestOnlyAndRestorable asserts the seam only takes
// effect for clients built after SetOAuthRefreshRootCAsForTest and that the
// restore func fully reverts it, so the fingerprint-preserving production default
// is never left weakened for a later caller.
func TestOAuthRefreshRootCAsSeamIsTestOnlyAndRestorable(t *testing.T) {
	pool := x509.NewCertPool()
	restore := SetOAuthRefreshRootCAsForTest(pool)

	client := NewOAuthRefreshUtlsHTTPClient("", CodexRustlsClientHelloProfileID, time.Second)
	utlsRT := client.Transport.(*oauthRefreshRoundTripper).utls.(*utlsRoundTripper)
	if utlsRT.rootCAs != pool {
		t.Fatalf("seam not applied: rootCAs = %p, want %p", utlsRT.rootCAs, pool)
	}

	restore()
	if testOnlyRefreshRootCAs != nil {
		t.Fatalf("restore did not revert seam: testOnlyRefreshRootCAs = %p, want nil", testOnlyRefreshRootCAs)
	}
	after := NewOAuthRefreshUtlsHTTPClient("", CodexRustlsClientHelloProfileID, time.Second)
	afterRT := after.Transport.(*oauthRefreshRoundTripper).utls.(*utlsRoundTripper)
	if afterRT.rootCAs != nil {
		t.Fatalf("post-restore refresh round tripper rootCAs = %p, want nil", afterRT.rootCAs)
	}
}

// TestOAuthRefreshRootCAsSeamHasNoProductionSetter walks the module and asserts no
// non-test Go file assigns the seam var or calls its test-only setter. This is the
// survival guard for the anti-correlation invariant: production code must never set
// the cert-trust override, so refresh always keeps system-root verification.
func TestOAuthRefreshRootCAsSeamHasNoProductionSetter(t *testing.T) {
	moduleRoot := findModuleRoot(t)

	// The seam definition file legitimately writes the var inside the test-only
	// setter; every other non-test file must not.
	const seamDefFile = "oauth_refresh_test_seam.go"

	err := filepath.Walk(moduleRoot, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			base := info.Name()
			if base == ".git" || base == "vendor" || base == "node_modules" || base == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if filepath.Base(path) == seamDefFile {
			return nil
		}
		data, errRead := os.ReadFile(path)
		if errRead != nil {
			return errRead
		}
		content := string(data)
		if strings.Contains(content, "SetOAuthRefreshRootCAsForTest(") {
			t.Errorf("production file %s calls SetOAuthRefreshRootCAsForTest; the cert-trust seam must stay test-only", path)
		}
		// Flag only WRITES to the seam var (assignment), not reads such as the
		// legitimate `utlsRT.rootCAs = testOnlyRefreshRootCAs` copy in the refresh
		// constructor.
		if strings.Contains(content, "testOnlyRefreshRootCAs =") &&
			!strings.Contains(content, "= testOnlyRefreshRootCAs") {
			t.Errorf("production file %s assigns testOnlyRefreshRootCAs; production must leave it nil", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk module tree: %v", err)
	}
}

func findModuleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, errStat := os.Stat(filepath.Join(dir, "go.mod")); errStat == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate go.mod above %s", dir)
		}
		dir = parent
	}
}
