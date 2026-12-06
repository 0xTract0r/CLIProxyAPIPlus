package executor

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/utlsclient"
)

// codexOAuthMockHost is the upstream hostname the codex OAuth refresh / SIWC
// endpoints target (TokenURL + SIWCTokenURL both live on this host). The mock TLS
// server below presents a certificate for exactly this name so the strict uTLS
// refresh client's hostname verification still passes against the injected CA.
const codexOAuthMockHost = "auth.openai.com"

// newCodexOAuthMockTLS builds a self-signed CA plus a leaf certificate valid for
// auth.openai.com, returning the leaf as a crypto/tls.Certificate (for the mock
// server) and a trust pool containing the CA (to inject via the OAuth refresh
// cert-trust seam). Nothing is written to disk and the pool is never installed as
// a system root; it only flows through SetOAuthRefreshRootCAsForTest.
func newCodexOAuthMockTLS(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()

	caKey, errCAKey := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if errCAKey != nil {
		t.Fatalf("generate CA key: %v", errCAKey)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Codex OAuth Test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, errCA := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if errCA != nil {
		t.Fatalf("create CA cert: %v", errCA)
	}
	caCert, errParseCA := x509.ParseCertificate(caDER)
	if errParseCA != nil {
		t.Fatalf("parse CA cert: %v", errParseCA)
	}

	leafKey, errLeafKey := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if errLeafKey != nil {
		t.Fatalf("generate leaf key: %v", errLeafKey)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: codexOAuthMockHost},
		DNSNames:     []string{codexOAuthMockHost},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, errLeaf := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if errLeaf != nil {
		t.Fatalf("create leaf cert: %v", errLeaf)
	}
	leafCert, errParseLeaf := x509.ParseCertificate(leafDER)
	if errParseLeaf != nil {
		t.Fatalf("parse leaf cert: %v", errParseLeaf)
	}

	tlsCert := tls.Certificate{
		Certificate: [][]byte{leafDER, caDER},
		PrivateKey:  leafKey,
		Leaf:        leafCert,
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return tlsCert, pool
}

// startCodexOAuthTLSMockWithProxy starts an HTTPS mock serving handler under an
// auth.openai.com certificate, fronts it with a CONNECT proxy, and installs the
// test-only RootCAs trust anchor on the OAuth refresh uTLS client. The returned
// proxyURL must be used as Auth.ProxyURL so refresh tunnels through the proxy to
// the mock while still performing the real strict codex-rs uTLS handshake
// (fingerprint preserved; certificate verification stays ON against the injected
// CA, never disabled). teardown restores the seam and closes both servers.
func startCodexOAuthTLSMockWithProxy(t *testing.T, handler http.Handler) (proxyURL string, teardown func()) {
	t.Helper()

	tlsCert, pool := newCodexOAuthMockTLS(t)

	mockAuthServer := httptest.NewUnstartedServer(handler)
	mockAuthServer.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	mockAuthServer.StartTLS()

	mockProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "proxy only supports CONNECT", http.StatusBadRequest)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
			return
		}
		clientConn, clientBuf, errHijack := hijacker.Hijack()
		if errHijack != nil {
			return
		}
		destConn, errDial := net.Dial("tcp", mockAuthServer.Listener.Addr().String())
		if errDial != nil {
			_, _ = clientConn.Write([]byte("HTTP/1.1 503 Service Unavailable\r\n\r\n"))
			_ = clientConn.Close()
			return
		}
		if _, errWrite := clientConn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); errWrite != nil {
			_ = destConn.Close()
			_ = clientConn.Close()
			return
		}
		var clientReader io.Reader = clientConn
		if clientBuf != nil && clientBuf.Reader != nil {
			clientReader = clientBuf.Reader
		}
		go func() {
			defer func() { _ = destConn.Close() }()
			defer func() { _ = clientConn.Close() }()
			_, _ = io.Copy(destConn, clientReader)
		}()
		go func() {
			defer func() { _ = destConn.Close() }()
			defer func() { _ = clientConn.Close() }()
			_, _ = io.Copy(clientConn, destConn)
		}()
	}))

	restoreSeam := utlsclient.SetOAuthRefreshRootCAsForTest(pool)

	teardown = func() {
		restoreSeam()
		mockProxy.Close()
		mockAuthServer.Close()
	}
	return mockProxy.URL, teardown
}
