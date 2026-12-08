package utlsclient

import (
	"crypto/x509"
	"net/http"
)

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

// testOnlyRefreshTransport is a full-transport test-only seam for the OAuth token
// exchange/refresh uTLS client (NewOAuthRefreshUtlsHTTPClient).
//
// Anti-correlation invariant: production MUST leave this nil. When nil, the refresh
// client is built with the strict uTLS round tripper exactly as before this seam
// existed, so the refresh ClientHello/JA3 (replicated codex-rs / claude-cli spec)
// is byte-for-byte unchanged. It is populated ONLY by tests via
// SetOAuthRefreshTransportForTest, so an executor-level refresh test can intercept
// the token-endpoint traffic (which otherwise dials auth.openai.com via uTLS)
// through an in-process RoundTripper without a real network dial.
//
// Unlike testOnlyRefreshRootCAs (which keeps uTLS and only swaps the trust anchor),
// this seam replaces the transport entirely; it is for refresh tests that cannot
// present the upstream OAuth certificate at all and must route through a plain mock.
// Both seams are production-nil and asserted test-only by the guard walk.
//
// The grep-able guard contract (asserted by the module walk in
// TestOAuthRefreshTransportSeamHasNoProductionSetter): no non-test file may assign a
// non-nil value to testOnlyRefreshTransport or call SetOAuthRefreshTransportForTest.
var testOnlyRefreshTransport http.RoundTripper

// SetOAuthRefreshTransportForTest installs rt as the transport for every OAuth
// refresh client constructed AFTER this call, and returns a restore func that
// reinstates the previous value. Passing nil restores the production default (the
// strict uTLS refresh client). It exists solely for refresh tests; the returned
// restore func MUST be deferred so later tests keep the production uTLS fingerprint.
//
// Callers are serial with respect to this global (the OAuth refresh tests do not
// run in parallel), mirroring SetOAuthRefreshRootCAsForTest and the existing
// http.DefaultTransport test overrides in the same suites.
func SetOAuthRefreshTransportForTest(rt http.RoundTripper) (restore func()) {
	previous := testOnlyRefreshTransport
	testOnlyRefreshTransport = rt
	return func() { testOnlyRefreshTransport = previous }
}
