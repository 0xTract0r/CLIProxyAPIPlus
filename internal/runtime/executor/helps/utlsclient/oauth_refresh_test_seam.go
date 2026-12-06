package utlsclient

import "crypto/x509"

// testOnlyRefreshRootCAs is a cert-trust-only seam for the OAuth token
// exchange/refresh uTLS client (NewOAuthRefreshUtlsHTTPClient).
//
// Anti-correlation invariant: production MUST leave this nil. When nil, the
// refresh round tripper verifies upstream certificates against the host's system
// root store with full chain + hostname verification, exactly as before this seam
// existed (NewOAuthRefreshUtlsHTTPClient copies it into utlsRoundTripper.rootCAs,
// which handshake() only consults when non-nil). It is populated ONLY by tests via
// SetOAuthRefreshRootCAsForTest, so an executor-level test can point refresh at a
// self-signed mock that legitimately presents the upstream OAuth hostname
// certificate (auth.openai.com / api.anthropic.com).
//
// This seam changes ONLY the certificate trust anchor. It does NOT disable
// verification (RootCAs, not InsecureSkipVerify) and it does NOT touch the uTLS
// ClientHello: the replicated codex-rs (JA3 e4d448cd...) / claude-cli spec is built
// by ApplyPreset independently of RootCAs, so the on-wire fingerprint is identical
// whether or not this override is set. The strict no-downgrade behavior is also
// unchanged.
//
// The grep-able guard contract (also asserted by TestOAuthRefreshRootCAsSeamIsNil
// DefaultedAndTestOnly): no non-test file in this repository may assign a non-nil
// value to testOnlyRefreshRootCAs or call SetOAuthRefreshRootCAsForTest.
var testOnlyRefreshRootCAs *x509.CertPool

// SetOAuthRefreshRootCAsForTest installs pool as the certificate trust anchor for
// every OAuth refresh uTLS client constructed AFTER this call, and returns a
// restore func that reinstates the previous value. Passing nil restores the
// production default (system root store). It exists solely for tests that must
// reach a self-signed OAuth mock through the real strict-uTLS handshake; the
// returned restore func MUST be deferred so later tests are unaffected.
//
// Callers are serial with respect to this global (the OAuth refresh tests do not
// run in parallel), mirroring the existing http.DefaultTransport test overrides in
// the same suites.
func SetOAuthRefreshRootCAsForTest(pool *x509.CertPool) (restore func()) {
	previous := testOnlyRefreshRootCAs
	testOnlyRefreshRootCAs = pool
	return func() { testOnlyRefreshRootCAs = previous }
}
