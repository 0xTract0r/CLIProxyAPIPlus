package api

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/ccbridge"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
	"golang.org/x/crypto/nacl/box"
)

func TestPrivateRoutesLifecycle(t *testing.T) {
	const endpoint = "/v0/management/config/private-routes"
	const catalog = "/v1/models?client_version=1"
	const admin = "admin-fixture"
	const existing = "cck_previousSynthetic"
	const key = "fixture-opaque-00001"
	const rotated = "fixture-opaque-00002"
	path := filepath.Join(t.TempDir(), "routes")
	t.Setenv("CPA_CC_CONFIG", path)
	t.Setenv("MANAGEMENT_PASSWORD", admin)
	s := newTestServer(t)
	s.cfg.APIKeys = []string{"test-key", "second"}
	s.applyAccessConfig(nil, s.cfg)
	scope := session.CallerScope("test-key")
	call := func(method, url, auth string, body any, status int) gjson.Result {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, url, bytes.NewReader(raw))
		req.RemoteAddr = "127.0.0.1:9000"
		req.Header.Set("Authorization", "Bearer "+auth)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d", method, url, w.Code, status)
		}
		for _, private := range []string{existing, key, rotated, "caller_scope", "api_key", scope} {
			if strings.Contains(w.Body.String(), private) {
				t.Fatal("private details in response")
			}
		}
		return gjson.ParseBytes(w.Body.Bytes())
	}
	call("GET", endpoint, "test-key", nil, 401)
	call("PATCH", endpoint, "test-key", nil, 401)
	if call("GET", endpoint, admin, nil, 200).Get("configured").Bool() {
		t.Fatal("unbound activation")
	}
	old := []byte(`{"api_key":"` + existing + `","caller_scope":"` + scope + `","alias":"ds-example"}`)
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	state := call("GET", endpoint, admin, nil, 200)
	if current, _ := os.ReadFile(path); !bytes.Equal(current, old) || state.Get("routes.0.id").String() != "legacy" {
		t.Fatal("legacy read changed config")
	}
	checkCatalog := func(want int) gjson.Result {
		t.Helper()
		visible := call("GET", catalog, "test-key", nil, 200)
		if !visible.Get("private_routes.ids").IsArray() || len(visible.Get("private_routes.ids").Array()) != want {
			t.Fatal("incomplete snapshot")
		}
		for _, url := range []string{catalog, "/v1/models"} {
			other := call("GET", url, "second", nil, 200)
			if strings.Contains(other.Raw, "private_route") || strings.Contains(other.Raw, "private-moon") {
				t.Fatal("unauthorized catalog")
			}
		}
		return visible
	}
	checkCatalog(1)
	patch := func(ch map[string]any, want int) gjson.Result {
		t.Helper()
		return call("PATCH", endpoint, admin, ch, want)
	}
	change := func(action, id string, fields map[string]any, secret string) map[string]any {
		t.Helper()
		rev := state.Get("revision").String()
		data := map[string]any{"action": action, "id": id, "revision": rev}
		if fields != nil {
			data["settings"] = fields
		}
		if secret != "" {
			public, err := base64.StdEncoding.DecodeString(state.Get("key_public").String())
			if err != nil || len(public) != 32 {
				t.Fatal("recipient")
			}
			ephem, sk, err := box.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			var nonce [24]byte
			if _, err = rand.Read(nonce[:]); err != nil {
				t.Fatal(err)
			}
			text := strings.Join([]string{rev, action, id, fields["base_url"].(string), secret}, "\n")
			ciphertext := box.Seal(nil, []byte(text), &nonce, (*[32]byte)(public), sk)
			data["key_box"] = base64.StdEncoding.EncodeToString(append(append(ephem[:], nonce[:]...), ciphertext...))
		}
		return data
	}
	fields := map[string]any{"provider_name": "Sample", "base_url": "https://api.example.com/v1", "alias": "private-moon", "display_name": "Moon", "description": "Text only", "upstream_model": "lab/model-1", "vision_model": "off", "disabled": false}
	if state.Get("routes.0.compaction_mode").String() != "standard" {
		t.Fatal("missing capability")
	}
	eligible := state.Get("routes.0").Value().(map[string]any)
	delete(eligible, "id")
	eligible["vision_model"] = "gpt-98-sol"
	patch(change("update", "legacy", eligible, ""), 400)
	visionRegistry := registry.GetGlobalRegistry()
	visionRegistry.RegisterClient("private-vision-fixture", "codex", []*registry.ModelInfo{{ID: "gpt-98-sol", SupportedInputModalities: []string{"text", "image"}}})
	t.Cleanup(func() { visionRegistry.UnregisterClient("private-vision-fixture") })
	state = patch(change("update", "legacy", eligible, ""), 200)
	if !state.Get(`vision_models.#(=="gpt-98-sol")`).Exists() {
		t.Fatal("missing vision option")
	}
	visionRegistry.UnregisterClient("private-vision-fixture")
	state = call("GET", endpoint, admin, nil, 200)
	if state.Get(`vision_models.#(=="gpt-98-sol")`).Exists() || state.Get("routes.0.vision_model").String() != "gpt-98-sol" {
		t.Fatal("offline choice lost or offered")
	}
	eligible["vision_model"] = "gpt-6.2-sol"
	eligible["recent_history_tokens"] = 90000
	patch(change("update", "legacy", eligible, ""), 400)
	eligible["recent_history_tokens"] = 80000
	state = patch(change("update", "legacy", eligible, ""), 200)
	delete(eligible, "recent_history_tokens")
	eligible["compaction_mode"] = "invalid"
	patch(change("update", "legacy", eligible, ""), 400)
	eligible["compaction_mode"] = "structured"
	state = patch(change("update", "legacy", eligible, ""), 200)
	delete(eligible, "compaction_mode")
	state = patch(change("update", "legacy", eligible, ""), 200)
	if state.Get("routes.0.recent_history_tokens").Int() != 80000 || state.Get("routes.0.compaction_mode").String() != "structured" {
		t.Fatal("old client lost choice")
	}
	fields["compaction_mode"] = "structured"
	patch(change("create", "", fields, key), 400)
	delete(fields, "compaction_mode")
	patch(change("create", "", fields, ""), 400)
	tampered := change("create", "", fields, key)
	fields["base_url"] = "https://changed.example.com/v1"
	patch(tampered, 400)
	fields["base_url"] = "https://api.example.com/v1"
	for _, param := range []string{"caller_scope", "api_key", "generation", "id"} {
		fields[param] = "not-allowed"
		patch(change("create", "", fields, key), 400)
		delete(fields, param)
	}
	// Neither an alias nor a raw upstream name can capture a registered
	// model behind a prefix, even during temporary suspension.
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("prefix-fixture", "codex", []*registry.ModelInfo{{ID: "org/sub/Public-Name"}})
	t.Cleanup(func() { reg.UnregisterClient("prefix-fixture") })
	reg.SuspendClientModel("prefix-fixture", "org/sub/Public-Name", "maintenance")
	for _, field := range []string{"alias", "upstream_model"} {
		original := fields[field]
		fields[field] = "public-name"
		patch(change("create", "", fields, key), 422)
		fields[field] = original
	}
	if ccbridge.Reserved("org/sub/Public-Name") {
		t.Fatal("shared model captured")
	}
	create := change("create", "", fields, key)
	state = patch(create, 200)
	patch(create, 409)
	if state.Get("routes.1.compaction_mode").Exists() {
		t.Fatal("unrelated route exposed mode")
	}
	id := state.Get("routes.1.id").String()
	if len(id) != 32 || state.Get("routes.1.alias").String() != "private-moon" {
		t.Fatal("missing new route")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("private permissions")
	}
	if stored, _ := os.ReadFile(path); gjson.GetBytes(stored, "api_key").Exists() || gjson.GetBytes(stored, "routes.0.api_key").String() != existing {
		t.Fatal("migration failed")
	}
	snapshot := checkCatalog(2)
	item := snapshot.Get(`models.#(slug=="private-moon")`)
	if item.Get("private_route_id").String() != id || item.Get("input_modalities.#").Int() != 1 || item.Get("prefer_websockets").Bool() || strings.Contains(snapshot.Raw, "api.example.com") {
		t.Fatal("unsafe catalog")
	}
	for _, m := range []string{"private-moon", "p/private-moon(high)", "lab/model-1", "p/lab/model-1", "cc-1214-sol", "ds-example"} {
		input := map[string]string{"model": m, "input": "test"}
		call("POST", "/v1/responses", "second", input, 404)
		call("POST", "/v1/chat/completions", "test-key", input, 404)
	}
	patch(change("create", "", fields, key), 422)
	patch(change("delete", "legacy", nil, ""), 400)
	fields["description"] = existing
	patch(change("update", id, fields, ""), 400)
	fields["description"] = "Updated"
	fields["base_url"] = "https://other.example.com/api/v2"
	patch(change("update", id, fields, ""), 400)
	patch(change("update", id, fields, key), 400)
	fields["vision_model"] = "gpt-6.2-sol"
	fields["alias"] = "private-moon-new"
	state = patch(change("update", id, fields, rotated), 200)
	if !checkCatalog(2).Get(`models.#(slug=="private-moon-new").supports_image_detail_original`).Bool() {
		t.Fatal("vision missing")
	}
	call("POST", "/v1/responses", "test-key", map[string]string{"model": "private-moon", "input": "test"}, 404)
	fields["disabled"] = true
	state = patch(change("update", id, fields, ""), 200)
	checkCatalog(1)
	call("POST", "/v1/responses", "test-key", map[string]string{"model": "private-moon-new", "input": "test"}, 404)
	state = patch(change("delete", id, nil, ""), 200)
	if stored, _ := os.ReadFile(path); bytes.Contains(stored, []byte(rotated)) {
		t.Fatal("deleted key retained")
	}
	patch(change("create", "", fields, key), 422)
	legacy := state.Get("routes.0").Value().(map[string]any)
	delete(legacy, "id")
	legacy["disabled"] = true
	patch(change("update", "legacy", legacy, ""), 200)
	checkCatalog(0)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	call("POST", "/v1/responses", "test-key", map[string]string{"model": "private-moon-new", "input": "test"}, 404)
}

func TestPrivateRoutesProtectSharedModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "route")
	t.Setenv("CPA_CC_CONFIG", path)
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("shared-fixture", "codex", []*registry.ModelInfo{{ID: "public-shared-model"}})
	t.Cleanup(func() { reg.UnregisterClient("shared-fixture") })
	if err := os.WriteFile(path+".reserved", []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if ccbridge.Reserved("public-shared-model(high)") || !ccbridge.Reserved("unknown-retired") || !ccbridge.Reserved("cc-1214-sol") {
		t.Fatal("unexpected routing after reservation read failure")
	}
}

func TestPrivateRoutesRestoreAlongsideHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes")
	t.Setenv("CPA_CC_CONFIG", path)
	digest := sha256.Sum256([]byte("retired"))
	if err := os.WriteFile(path+".reserved", []byte(fmt.Sprintf(`{"%x":true}`, digest)), 0600); err != nil {
		t.Fatal(err)
	}
	if !ccbridge.Reserved("retired") || ccbridge.Reserved("ds-restored") {
		t.Fatal("unexpected initial names")
	}
	data := []byte(`{"alias":"ds-restored","upstream_model":"deepseek-restored","api_key":"fixture-key","caller_scope":"` + session.CallerScope("owner") + `"}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"DS-restored", "org/ds-restored(high)", "deepseek-restored", "retired"} {
		if !ccbridge.Reserved(name) {
			t.Fatalf("unprotected after restore: %s", name)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if !ccbridge.Reserved("retired") {
		t.Fatal("lost retained names")
	}
}
