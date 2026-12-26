package utlsclient

import "net/http"

// newServingHTTPClientForTest reproduces helps.NewUtlsHTTPClientForProfile(ctx, nil, nil, 0, profileID)
// for the infra path (auth == nil, no injected context RoundTripper). The helps serving constructor
// only layers the account egress guard and the ctx-RoundTripper override on top of this exact object
// graph; neither applies when auth == nil and no "cliproxy.roundtripper" is set on the context, so the
// client built here is byte-identical to that path. The uTLS round tripper (profile resolution,
// customSpecID, disableFallback / no-downgrade) and the fallback wrapper are produced verbatim by the
// same leaf constructors the serving client delegates to, so the fingerprint / fail-closed assertions
// the migrated white-box tests make are unchanged.
//
// It lives in the utlsclient package only so the white-box tests that assert against the unexported
// *utlsRoundTripper / *fallbackRoundTripper can build the same codex serving client without importing
// helps (which would create the helps -> utlsclient import cycle the leaf split exists to break).
func newServingHTTPClientForTest(profileID string) *http.Client {
	return &http.Client{Transport: NewFallbackRoundTripper(NewServingUtlsRoundTripper("", profileID), StandardTransportForProxy(""))}
}

// newDefaultServingHTTPClientForTest reproduces helps.NewUtlsHTTPClient(ctx, nil, nil, 0): the
// codex-facing serving client whose default profile is utlsHTTPClientDefaultProfileID (codex-rs).
func newDefaultServingHTTPClientForTest() *http.Client {
	return newServingHTTPClientForTest(utlsHTTPClientDefaultProfileID)
}
