package ccbridge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
)

func TestPrivateProviderDestinations(t *testing.T) {
	for _, url := range []string{"https://api.example.com", "https://api.example.com/v1", "https://api.example.com:443/team_A/completions-v2"} {
		if !validBaseURL(url) {
			t.Fatal("valid HTTPS base rejected")
		}
	}
	for _, url := range []string{"http://api.example.com/v1", "https://example.com:22", "https://example.com:/v1", "https://localhost", "https://127.0.0.1", "https://[::1]", "https://internal.lan", "https://x.local", "https://metadata.google.internal", "https://a.example/path?token", "https://a.example/#secret", "https://user@a.example/secret", "https://a.example/../v1", "https://a.example/%2F%2Ftest", "https://a.example//next", "https://a.example\\other.com", "https://x.2130706433", "https://a.example/v1\n"} {
		if validBaseURL(url) {
			t.Errorf("accepted invalid base URL %q", url)
		}
	}
	for _, addr := range []string{"127.0.0.1:443", "169.254.169.254:443", "10.0.0.1:443", "192.168.0.1:443", "172.17.0.2:443", "100.100.100.200:443", "168.63.129.16:443", "198.18.0.3:443", "[::1]:443", "[::ffff:10.0.0.1]:443", "[fe80::1%en0]:443", "[fc00::1]:443", "[64:ff9b::7f00:1]:443", "[2002:7f00:1::]:443", "8.8.8.8:80", "example.org:443"} {
		if checkDestination(context.Background(), "tcp", addr, nil) == nil {
			t.Fatal("unsafe address allowed", addr)
		}
	}
	for _, addr := range []string{"1.1.1.1:443", "[2606:4700:4700::1111]:443"} {
		if checkDestination(context.Background(), "tcp", addr, nil) != nil {
			t.Fatal("public address blocked", addr)
		}
	}
}

func TestPrivateProviderDispatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	t.Setenv("CPA_CC_CONFIG", path)
	scope := session.CallerScope("owner")
	cc := routeRecord{routeView: routeView{ID: legacyID, routeFields: routeFields{Settings: Settings{Alias: "ds-active", Upstream: upstream, Vision: "gpt-6.2-sol", DisplayName: "DS"}, Provider: "Compute Cheap", BaseURL: defaultURL}}, Key: "cck_fixtureOriginal"}
	other := routeRecord{routeView: routeView{ID: strings.Repeat("a", 32), routeFields: routeFields{Settings: Settings{Alias: "custom-fast", Upstream: "lab/model", Vision: "off", DisplayName: "Fast"}, Provider: "Provider", BaseURL: "https://api.example.com/v1"}}, Key: "test-provider-only"}
	f := routeFile{Version: 2, Scope: scope, Routes: []routeRecord{cc, other}}
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	r := New(auth.NewManager(nil, nil, nil))
	for _, name := range []string{Alias, cc.Alias, other.Alias} {
		expected := cc
		if name == other.Alias {
			expected = other
		}
		b := r.active(name)
		if b == nil || b.id != expected.ID || b.client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
			t.Fatal("wrong binding or redirect policy")
		}
		if expected.ID != legacyID && (b.client.Transport != providerTransport || providerTransport.Proxy != nil || providerTransport.DialContext == nil) {
			t.Fatal("unsafe provider transport")
		}
		calls := 0
		b.client.Transport = sendFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			body, _ := io.ReadAll(req.Body)
			if req.URL.String() != expected.BaseURL+completions || len(req.Header) != 2 || req.Header.Get("Authorization") != "Bearer "+expected.Key || gjson.GetBytes(body, "model").String() != expected.Upstream {
				t.Fatal("cross-provider leak")
			}
			if (expected.ID == legacyID) != gjson.GetBytes(body, "reasoning_effort").Exists() {
				t.Fatal("unexpected effort")
			}
			if containsMedia(string(body)) || strings.Contains(string(body), "owner") {
				t.Fatal("private metadata or picture forwarded")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
		})
		raw := `{"model":"` + name + `","input":"hello"}`
		if request(t, b, raw, "second", "thread", false, false).Code != 404 {
			t.Fatal("unauthorized")
		}
		if request(t, b, raw, "owner", "thread", false, false).Code != 200 || calls != 1 {
			t.Fatal("route not available")
		}
		if expected.ID != legacyID {
			raw = `{"model":"custom-fast","input":[{"role":"user","content":[{"type":"input_image","image_url":"` + pngFixture(t, 3) + `"}]}]}`
			if request(t, b, raw, "owner", "thread", false, false).Code != 502 || calls != 1 {
				t.Fatal("text-only did not fail closed")
			}
		}
	}
}
