package ccbridge

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

// Run the real executor and its direct transport in a subprocess so the
// transport cache and the local TLS peer never affect other tests.
func TestVisionExplicitDirect(t *testing.T) {
	if os.Getenv("TEST_VISION_DIRECT_PEER") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestVisionExplicitDirect$")
		cmd.Env = append(os.Environ(), "TEST_VISION_DIRECT_PEER=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	const model = "private-vision-fixture"
	const base = "https://example.com/v1"
	const source = "channel:fixture"
	var calls atomic.Int32
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		data, _ := io.ReadAll(req.Body)
		if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer "+visionFixtureKey || req.Header.Get("X-Session-Id") != "" ||
			gjson.GetBytes(data, "model").String() != model || gjson.GetBytes(data, "messages.0.content.1.image_url.url").String() != visionSample() {
			t.Error("incorrect direct dispatch")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"red, blue"}}]}`)
	}))
	defer peer.Close()
	transport := peer.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = func(*http.Request) (*url.URL, error) { return nil, fmt.Errorf("environment proxy used") }
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "example.com:443" {
			return nil, fmt.Errorf("unexpected address")
		}
		return (&net.Dialer{}).DialContext(ctx, network, peer.Listener.Addr().String())
	}
	http.DefaultTransport = transport

	for _, manual := range []bool{true, false} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			r := visionFixture(t)
			start := calls.Load()
			channel := util.OpenAICompatibleProviderKey("fixture")
			cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
				Name: "fixture", BaseURL: base, APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: visionFixtureKey}},
			}}}
			a := &auth.Auth{ID: "vision-direct-fixture", Provider: channel, Attributes: map[string]string{
				"compat_name": "fixture", "base_url": base, "provider_key": channel, "api_key": visionFixtureKey,
			}}
			if !manual {
				cfg.OpenAICompatibility[0].Models = []config.OpenAICompatibilityModel{{Name: model, InputModalities: []string{"image"}}}
				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(a.ID, channel, []*registry.ModelInfo{{ID: model, SupportedInputModalities: []string{"image"}}})
				t.Cleanup(func() { reg.UnregisterClient(a.ID) })
			}
			r.manager.SetConfig(cfg)
			r.manager.RegisterExecutor(runtimeexecutor.NewOpenAICompatExecutor(channel, cfg))
			if _, err := r.manager.Register(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			current := visionManagement(t, r, nil, 200)
			if !current.Get(`vision_sources.#(id=="channel:fixture").direct_available`).Bool() {
				t.Fatal("missing option")
			}
			fields := current.Get("routes.0").Value().(map[string]any)
			delete(fields, "id")
			fields["vision_source"], fields["vision_model"] = source, model
			change := gin.H{"revision": current.Get("revision").String(), "action": "test_vision", "id": legacyID, "settings": fields}
			if got := visionManagement(t, r, change, 502).Get("error").String(); got != "vision_proxy" {
				t.Fatal(got)
			}
			fields["vision_direct"] = true
			for _, other := range []string{"claude", "codex", "custom-openai", "custom-anthropic"} {
				fields["vision_source"] = other
				visionManagement(t, r, change, 400)
			}
			fields["vision_source"] = source
			if calls.Load() != start {
				t.Fatal("implicit direct connection")
			}
			if got := visionManagement(t, r, change, 200).Get("text").String(); got != "red, blue" {
				t.Fatal(got)
			}
			if visionManagement(t, r, nil, 200).Get("revision").String() != current.Get("revision").String() {
				t.Fatal("sample persisted")
			}
			change["action"] = "update"
			saved := visionManagement(t, r, change, 200)
			if !saved.Get("routes.0.vision_direct").Bool() {
				t.Fatal("missing consent")
			}
			// An older client may update an unrelated field.
			delete(fields, "vision_direct")
			change["revision"] = saved.Get("revision").String()
			saved = visionManagement(t, r, change, 200)
			file, err := loadRoutes(r.path)
			if err != nil || !file.Routes[0].directVision() {
				t.Fatal("lost stored choice")
			}
			b := r.bridge(file.Routes[0], file.Scope)
			if got, err := b.vision(t.Context(), visionSample(), "read"); err != nil || got != "red, blue" {
				t.Fatalf("saved direct: %v", err)
			}
			// A new transport binding takes precedence over stored consent.
			r.manager.SetRoundTripperProvider(visionTransport{t, sendFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"finish_reason":"stop","message":{"content":"configured transport"}}]}`))}, nil
			})})
			if got, err := b.vision(t.Context(), visionSample(), "read"); err != nil || got != "configured transport" {
				t.Fatalf("ignored configured transport: %v", err)
			}
			r.manager.SetRoundTripperProvider(nil)
			selected, _ := r.manager.GetByID(a.ID)
			if selected.ProxyURL != "" || cfg.ProxyURL != "" || cfg.OpenAICompatibility[0].APIKeyEntries[0].ProxyURL != "" {
				t.Fatal("mutated shared credentials")
			}
			fields["vision_direct"] = false
			change["revision"] = saved.Get("revision").String()
			visionManagement(t, r, change, 200)
			file, err = loadRoutes(r.path)
			if err != nil || file.Routes[0].directVision() {
				t.Fatal("cannot revoke direct")
			}
			revoked := r.bridge(file.Routes[0], file.Scope)
			if b.visionTarget == revoked.visionTarget {
				t.Fatal("cache key did not change")
			}
			if _, err := revoked.vision(t.Context(), visionSample(), "read"); err == nil {
				t.Fatal("still allowed")
			}
			if calls.Load() != start+2 {
				t.Fatal("unexpected requests")
			}
		})
	}
}

func TestPrivateVisionDirectScope(t *testing.T) {
	key := config.OpenAICompatibilityAPIKey{APIKey: visionFixtureKey}
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name: "fixture", BaseURL: visionFixtureURL, APIKeyEntries: []config.OpenAICompatibilityAPIKey{key},
	}}}
	a := &auth.Auth{ID: "vision-scope", Provider: util.OpenAICompatibleProviderKey("fixture"), Attributes: map[string]string{
		"api_key": visionFixtureKey, "compat_name": "fixture", "base_url": visionFixtureURL,
	}}
	opts := executor.Options{Alt: executor.PrivateVisionAlt, Metadata: map[string]any{executor.PrivateVisionDirectKey: true, "cc_vision_source": "channel:fixture", "cc_vision_target": visionFixtureURL}}
	if !auth.PrivateVisionDirectAllowed(cfg, a, opts) {
		t.Fatal("direct not available")
	}
	for _, scope := range []string{"global", "other-key", "account", "target", "normal", "disabled"} {
		c := *cfg
		c.OpenAICompatibility = append([]config.OpenAICompatibility(nil), cfg.OpenAICompatibility...)
		ac := a.Clone()
		o := opts
		switch scope {
		case "global":
			c.ProxyURL = "http://proxy.invalid"
		case "other-key":
			c.OpenAICompatibility[0].APIKeyEntries = append(c.OpenAICompatibility[0].APIKeyEntries, config.OpenAICompatibilityAPIKey{APIKey: "second-key", ProxyURL: "malformed"})
		case "account":
			ac.ProxyURL = "http://proxy.invalid"
		case "target":
			ac.Attributes["base_url"] = "https://other.example.org"
		case "normal":
			o.Alt = ""
		case "disabled":
			c.OpenAICompatibility[0].Disabled = true
		}
		if auth.PrivateVisionDirectAllowed(&c, ac, o) {
			t.Fatalf("accepted %s", scope)
		}
	}
}
