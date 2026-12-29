package utlsclient

// RuntimeHelloObserver is implemented by round trippers that can report the
// runtime (actually-used) ClientHello state, so the provider TLS probe can
// distinguish "TLS profile configured/enforced by the builder" from "the
// fingerprint actually used at runtime". A round tripper that silently
// downgraded from HelloCustom to the Chrome-like fallback reports Downgraded.
type RuntimeHelloObserver interface {
	RuntimeHelloState() RuntimeHelloState
}

// RuntimeHelloState captures the runtime ClientHello observability for a utls
// round tripper. ConfiguredHello is the expected ClientHello identifier;
// LastHandshakeHello is the identifier used by the most recent successful
// handshake; FallbackCount is how many times a silent downgrade occurred;
// Downgraded is true when FallbackCount > 0 or LastHandshakeHello differs from
// ConfiguredHello. RetryCount is how many extra configured-ClientHello handshake
// attempts were made (transient-failure retries that reused the same
// fingerprint). HardFailCount is how many times the configured ClientHello
// exhausted retries and failed WITHOUT downgrading (strict mode, e.g. the claude
// HelloCustom no-downgrade profile). For the claude strict profile FallbackCount
// is always 0 and a failure shows up in HardFailCount instead.
type RuntimeHelloState struct {
	ConfiguredHello    string `json:"configured_hello,omitempty"`
	LastHandshakeHello string `json:"last_handshake_hello,omitempty"`
	FallbackCount      int64  `json:"fallback_count"`
	RetryCount         int64  `json:"retry_count"`
	HardFailCount      int64  `json:"hard_fail_count"`
	Downgraded         bool   `json:"downgraded"`
}
