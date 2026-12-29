package helps

import (
	"errors"
	"net/http"
	"testing"

	utls "github.com/refraction-networking/utls"
)

// fakeRuntimeHelloObserver is a fixed-state RuntimeHelloObserver. The real
// fallback accounting that produces this state (a failed primary dial that
// records FallbackCount/Downgraded on the uTLS round tripper) is exercised by
// the utlsclient package white-box tests
// (TestFallbackRoundTripperForwardsRuntimeHelloState plus the dialTLSContext
// fallback/strict/success tests), which moved there with the now-unexported
// *fallbackRoundTripper / *utlsRoundTripper. Here we only need an observer whose
// state applyRuntimeHelloState must fold into the probe result, so a fixed fake
// avoids reaching into the utlsclient leaf's unexported types from package helps.
type fakeRuntimeHelloObserver struct {
	state RuntimeHelloState
}

func (f fakeRuntimeHelloObserver) RuntimeHelloState() RuntimeHelloState { return f.state }

func (fakeRuntimeHelloObserver) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("fakeRuntimeHelloObserver is not a real transport")
}

func TestApplyRuntimeHelloStateFoldsIntoProbeResult(t *testing.T) {
	t.Parallel()

	observer := fakeRuntimeHelloObserver{state: RuntimeHelloState{
		ConfiguredHello: utls.HelloCustom.Str(),
		FallbackCount:   1,
		Downgraded:      true,
	}}

	result := ProviderTLSProbeResult{}
	applyRuntimeHelloState(&result, observer)

	if result.RuntimeHelloConfigured != utls.HelloCustom.Str() {
		t.Fatalf("RuntimeHelloConfigured = %q, want %q", result.RuntimeHelloConfigured, utls.HelloCustom.Str())
	}
	if result.RuntimeHelloFallbackCount != 1 {
		t.Fatalf("RuntimeHelloFallbackCount = %d, want 1", result.RuntimeHelloFallbackCount)
	}
	if !result.RuntimeHelloDowngraded {
		t.Fatal("RuntimeHelloDowngraded = false, want true")
	}
}

func TestApplyRuntimeHelloStateNoOpForNonObserver(t *testing.T) {
	t.Parallel()

	result := ProviderTLSProbeResult{RuntimeHelloConfigured: "sentinel"}
	applyRuntimeHelloState(&result, http.DefaultTransport)
	if result.RuntimeHelloConfigured != "sentinel" {
		t.Fatalf("applyRuntimeHelloState mutated result for non-observer transport: %q", result.RuntimeHelloConfigured)
	}
}
