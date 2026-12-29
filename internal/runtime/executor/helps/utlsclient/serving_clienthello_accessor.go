package utlsclient

import (
	"net/http"

	tls "github.com/refraction-networking/utls"
)

// SelectedClientHello is a read-only snapshot of WHICH uTLS ClientHello a serving
// round tripper will present on the wire. It exists so callers outside this leaf
// package (notably the helps transport_profile tests) can assert the
// claude-vs-codex ClientHello / JA3 distinction without reaching into the
// unexported *utlsRoundTripper / *fallbackRoundTripper internals.
//
//   - HelloID is the configured utls ClientHelloID string, e.g. tls.HelloCustom.Str()
//     ("Custom") for the claude-cli and codex-rs replicas, or tls.HelloChrome_133.Str()
//     ("Chrome") for the Chrome-like presets.
//   - CustomSpecID names the replicated HelloCustom spec the dial path materializes.
//     Both the claude-cli and codex-rs profiles resolve to tls.HelloCustom, so HelloID
//     alone cannot disambiguate them; CustomSpecID is CodexRustlsClientHelloProfileID
//     for the codex-rs profile (JA3 e4d448cd...) and "" for the claude-cli profile
//     (whose HelloCustom path builds newClaudeCLIClientHelloSpec, JA3 d871d02c...).
//   - ALPN is the advertised ALPN protocol list of the resolved spec (claude-cli is
//     http/1.1 only).
//
// Reading a SelectedClientHello carries no live connection state and never alters
// ClientHello construction.
type SelectedClientHello struct {
	HelloID      string
	CustomSpecID string
	ALPN         []string
}

// IsCodexRustls reports whether the selection is the codex-rs (rustls) HelloCustom
// profile, as opposed to the claude-cli HelloCustom profile (both resolve to
// tls.HelloCustom, so only CustomSpecID disambiguates them).
func (s SelectedClientHello) IsCodexRustls() bool {
	return s.HelloID == tls.HelloCustom.Str() && s.CustomSpecID == CodexRustlsClientHelloProfileID
}

// IsClaudeCLI reports whether the selection is the claude-cli HelloCustom profile
// (HelloCustom with no codex customSpecID, so the dial path builds the real
// claude-cli ClientHelloSpec).
func (s SelectedClientHello) IsClaudeCLI() bool {
	return s.HelloID == tls.HelloCustom.Str() && s.CustomSpecID != CodexRustlsClientHelloProfileID
}

// SelectedServingClientHello reports the ClientHello that the given serving round
// tripper will present. rt may be the raw uTLS round tripper, or a serving
// fallbackRoundTripper whose protected-host leg is one; anything else returns
// ok=false. It is a pure, read-only accessor: it never mutates the round tripper
// and never changes how the ClientHello is constructed.
func SelectedServingClientHello(rt http.RoundTripper) (SelectedClientHello, bool) {
	utlsRT := servingUtlsLeg(rt)
	if utlsRT == nil {
		return SelectedClientHello{}, false
	}
	sel := SelectedClientHello{
		HelloID:      utlsRT.clientHello.Str(),
		CustomSpecID: utlsRT.customSpecID,
	}
	if spec, err := utlsRT.clientHelloSpec(utlsRT.clientHello); err == nil && spec != nil {
		for _, ext := range spec.Extensions {
			if alpn, ok := ext.(*tls.ALPNExtension); ok {
				sel.ALPN = append([]string(nil), alpn.AlpnProtocols...)
				break
			}
		}
	}
	return sel, true
}

// servingUtlsLeg unwraps rt to the concrete *utlsRoundTripper it drives: rt may be
// the raw uTLS round tripper, or a serving fallbackRoundTripper whose protected-host
// leg is one. Returns nil for anything else.
func servingUtlsLeg(rt http.RoundTripper) *utlsRoundTripper {
	switch v := rt.(type) {
	case *utlsRoundTripper:
		return v
	case *fallbackRoundTripper:
		if inner, ok := v.utls.(*utlsRoundTripper); ok {
			return inner
		}
	}
	return nil
}
