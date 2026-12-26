package helps

import (
	"context"
	"net/http"
)

// servingTransportTestOverrideKey is a TEST-ONLY context key. Production code
// NEVER sets it: the only setter is WithServingTransportOverrideForTest, whose
// name and doc make it unusable outside tests, and a grep guard
// (TestServingTransportOverrideSeamHasNoProductionSetter) walks the module to
// assert no non-test file references the key or the setter.
//
// Anti-correlation invariant: when this key is absent (every production request),
// newProxyAwareHTTPClient / NewUtlsHTTPClientForProfile build the EXACT uTLS /
// core-managed transport they always have, so the on-wire ClientHello/JA3 is
// byte-for-byte unchanged. The override only takes effect for an executor-level
// test that must intercept serving traffic (Execute / ExecuteStream / CountTokens)
// without a real network dial, in the case where the account's core-managed uTLS
// transport takes priority over a plain context RoundTripper and would otherwise
// dial the real upstream host (long-standing fork behavior, identical in a8ac0c20).
//
// It deliberately does NOT reuse "cliproxy.roundtripper": that string key is also
// set in production by Manager.WithAuthTransport (the per-account proxy transport),
// so honoring it over the uTLS path would change the production serving fingerprint.
// This dedicated key is the test-only signal that is provably never set in prod.
type servingTransportTestOverrideKey struct{}

// WithServingTransportOverrideForTest returns a context that forces the claude /
// codex serving HTTP client to use rt as its transport instead of building the
// uTLS / core-managed transport. It is for tests ONLY; production MUST never call
// it. A nil rt is a no-op so the production path is kept.
func WithServingTransportOverrideForTest(ctx context.Context, rt http.RoundTripper) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if rt == nil {
		return ctx
	}
	return context.WithValue(ctx, servingTransportTestOverrideKey{}, rt)
}

// servingTransportTestOverride reports the test-only forced serving transport, if
// any. It returns ok=false in production (the key is never set), so callers keep
// their uTLS / core-managed transport unchanged.
func servingTransportTestOverride(ctx context.Context) (http.RoundTripper, bool) {
	if ctx == nil {
		return nil, false
	}
	rt, ok := ctx.Value(servingTransportTestOverrideKey{}).(http.RoundTripper)
	return rt, ok && rt != nil
}
