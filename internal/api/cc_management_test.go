package api

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
	"golang.org/x/crypto/nacl/box"
)

func TestCCManagement(t *testing.T) {
	const route = "/v0/management/config/cc-bridge"
	const old = "cck_syntheticOldTestOnly"
	const next = "cck_syntheticNewTestOnly"
	const admin = "admin-fixture"
	scope := session.CallerScope("test-key")
	path := filepath.Join(t.TempDir(), "private")
	t.Setenv("CPA_CC_CONFIG", path)
	t.Setenv("MANAGEMENT_PASSWORD", admin)
	s := newTestServer(t)
	s.cfg.APIKeys = []string{"test-key", "second"}
	s.applyAccessConfig(nil, s.cfg)
	call := func(method, url, key string, data any, want int) gjson.Result {
		t.Helper()
		raw, _ := json.Marshal(data)
		req := httptest.NewRequest(method, url, bytes.NewReader(raw))
		req.RemoteAddr = "127.0.0.1:9527"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s status %d want %d", method, url, w.Code, want)
		}
		for _, v := range []string{old, next, scope, "caller_scope", "api_key"} {
			if strings.Contains(w.Body.String(), v) {
				t.Fatal("secret in response")
			}
		}
		return gjson.ParseBytes(w.Body.Bytes())
	}
	call("GET", route, "test-key", nil, 401)
	call("PATCH", route, "test-key", nil, 401)
	if call("GET", route, admin, nil, 200).Get("configured").Bool() {
		t.Fatal("enabled without file")
	}
	if err := os.WriteFile(path, []byte(`{"api_key":"`+old+`","caller_scope":"`+scope+`","vision_model":"gpt-6.2-sol"}`), 0600); err != nil {
		t.Fatal(err)
	}
	state := call("GET", route, admin, nil, 200)
	if state.Get("settings.alias").String() != "cc-1214-sol" {
		t.Fatal("legacy settings")
	}
	patch := state.Get("settings").Value().(map[string]any)
	patch["revision"] = state.Get("revision").String()
	for _, field := range []string{"api_key", "caller_scope", "base_url", "key_box"} {
		patch[field] = "invalid"
		call("PATCH", route, admin, patch, 400)
		delete(patch, field)
	}
	for _, field := range []string{"alias", "upstream_model", "display_name", "description"} {
		before := patch[field]
		prefix := "cc-"
		if field == "upstream_model" {
			prefix = "deepseek-"
		}
		patch[field] = prefix + "cck_notapublicsetting"
		call("PATCH", route, admin, patch, 400)
		patch[field] = before
	}
	patch["alias"] = "gpt-6.2-sol"
	call("PATCH", route, admin, patch, 400)
	patch["alias"] = "ds-team"
	patch["display_name"] = "Desktop private"
	patch["description"] = "Test description"
	patch["upstream_model"] = "deepseek-v4.1-flash"
	patch["vision_model"] = "gpt-6.1-sol"
	updated := call("PATCH", route, admin, patch, 200)
	call("PATCH", route, admin, patch, 409)
	raw, _ := os.ReadFile(path)
	if gjson.GetBytes(raw, "api_key").String() != old || gjson.GetBytes(raw, "caller_scope").String() != scope {
		t.Fatal("identity changed")
	}
	for _, url := range []string{"/v1/models", "/v1/models?client_version=1"} {
		visible := call("GET", url, "test-key", nil, 200)
		if !strings.Contains(visible.Raw, "ds-team") || !strings.Contains(visible.Raw, "Desktop private") || !strings.Contains(visible.Raw, "Test description") {
			t.Fatal("catalog mismatch")
		}
		if strings.Contains(call("GET", url, "second", nil, 200).Raw, "ds-team") {
			t.Fatal("exposed private catalog")
		}
	}
	for _, m := range []string{"ds-team", "cc-1214-sol", "deepseek-v4.1-flash"} {
		call("POST", "/v1/responses", "second", map[string]string{"model": m, "input": "fixture"}, 404)
		call("POST", "/v1/chat/completions", "test-key", map[string]string{"model": m, "input": "fixture"}, 404)
	}
	pub, err := base64.StdEncoding.DecodeString(updated.Get("key_public").String())
	if err != nil || len(pub) != 32 {
		t.Fatal("public key unavailable")
	}
	ephem, secret, err := box.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var nonce [24]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	rev := updated.Get("revision").String()
	payload := box.Seal(nil, []byte(rev+"\n"+next), &nonce, (*[32]byte)(pub), secret)
	patch["revision"] = rev
	patch["key_box"] = base64.StdEncoding.EncodeToString(append(append(ephem[:], nonce[:]...), payload...))
	patch["disabled"] = true
	patch["alias"] = "ds-renamed"
	patch["upstream_model"] = "deepseek-next"
	call("PATCH", route, admin, patch, 200)
	for _, id := range []string{"ds-team", "ds-renamed", "deepseek-v4.1-flash", "deepseek-next"} {
		call("POST", "/v1/responses", "test-key", map[string]string{"model": id, "input": "fixture"}, 404)
	}
	raw, _ = os.ReadFile(path)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 || gjson.GetBytes(raw, "api_key").String() != next || gjson.GetBytes(raw, "caller_scope").String() != scope {
		t.Fatal("rotation")
	}
	if strings.Contains(call("GET", "/v1/models", "test-key", nil, 200).Raw, "ds-team") {
		t.Fatal("disabled model present")
	}
	call("POST", "/v1/responses", "test-key", map[string]string{"model": "ds-team", "input": "fixture"}, 404)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ds-team", "ds-renamed", "deepseek-v4.1-flash", "deepseek-next"} {
		call("POST", "/v1/responses", "test-key", map[string]string{"model": id, "input": "fixture"}, 404)
	}
	names, err := os.ReadFile(path + ".reserved")
	if err != nil || bytes.Contains(names, []byte("ds-team")) || bytes.Contains(names, []byte("cck_")) {
		t.Fatal("unsafe name reservations")
	}
}
