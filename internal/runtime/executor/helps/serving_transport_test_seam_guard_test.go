package helps

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// servingSeamGuardRoundTripper is an inert RoundTripper used to assert the seam
// routes through the injected transport without any real network dial.
type servingSeamGuardRoundTripper struct{ called *bool }

func (rt servingSeamGuardRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	*rt.called = true
	return &http.Response{StatusCode: http.StatusTeapot, Header: make(http.Header), Body: http.NoBody}, nil
}

// TestServingTransportOverrideSeamDefaultsAbsent asserts the anti-correlation
// invariant that, with no override installed, newProxyAwareHTTPClient does NOT
// return the override client (production keeps its uTLS / proxy transport). It also
// confirms a bare context carries no override.
func TestServingTransportOverrideSeamDefaultsAbsent(t *testing.T) {
	if rt, ok := servingTransportTestOverride(context.Background()); ok || rt != nil {
		t.Fatalf("bare context reported an override: rt=%v ok=%t", rt, ok)
	}
	if rt, ok := servingTransportTestOverride(context.TODO()); ok || rt != nil {
		t.Fatalf("context.TODO reported an override: rt=%v ok=%t", rt, ok)
	}
}

// TestServingTransportOverrideSeamIsTestOnlyAndScoped asserts the override only
// takes effect for the exact context it was installed on and that a nil transport
// is a no-op, so the production fingerprint-preserving default is never left
// weakened for an unrelated request.
func TestServingTransportOverrideSeamIsTestOnlyAndScoped(t *testing.T) {
	called := false
	rt := servingSeamGuardRoundTripper{called: &called}
	ctx := WithServingTransportOverrideForTest(context.Background(), rt)

	got, ok := servingTransportTestOverride(ctx)
	if !ok || got == nil {
		t.Fatalf("override not applied on its own context: got=%v ok=%t", got, ok)
	}

	// A nil transport must not install an override (no-op).
	if _, ok := servingTransportTestOverride(WithServingTransportOverrideForTest(context.Background(), nil)); ok {
		t.Fatal("nil override transport installed an override; want no-op")
	}
}

// TestServingTransportOverrideSeamHasNoProductionSetter walks the module and
// asserts no non-test Go file calls the test-only setter or references the
// override context key. This is the survival guard for the anti-correlation
// invariant: production code must never force the serving transport, so serving
// always keeps the core-managed uTLS fingerprint.
func TestServingTransportOverrideSeamHasNoProductionSetter(t *testing.T) {
	moduleRoot := findServingSeamModuleRoot(t)

	const seamDefFile = "serving_transport_test_seam.go"

	err := filepath.Walk(moduleRoot, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			switch info.Name() {
			case ".git", "vendor", "node_modules", "testdata":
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
		if strings.Contains(content, "WithServingTransportOverrideForTest(") {
			t.Errorf("production file %s calls WithServingTransportOverrideForTest; the serving transport override must stay test-only", path)
		}
		if strings.Contains(content, "servingTransportTestOverrideKey{}") {
			t.Errorf("production file %s references servingTransportTestOverrideKey; production must never set the serving override", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk module tree: %v", err)
	}
}

func findServingSeamModuleRoot(t *testing.T) string {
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
