package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/png"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/ccbridge"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
)

type inspectionCapture struct {
	codexSearchCaptureExecutor
	t     *testing.T
	calls int
}

func (e *inspectionCapture) Execute(ctx context.Context, _ *auth.Auth, req executor.Request, opts executor.Options) (executor.Response, error) {
	e.calls++
	if ctx.Value("gin") != nil || opts.Alt != executor.PrivateVisionAlt || len(opts.Headers) != 0 || req.Model != "gpt-6.2-sol" || !bytes.Equal(req.Payload, opts.OriginalRequest) || bytes.Contains(req.Payload, []byte("PRIVATE")) || bytes.Count(req.Payload, []byte("data:image")) != 1 {
		e.t.Error("unexpected vision request")
	}
	return executor.Response{}, errors.New("PRIVATE upstream failure")
}

func TestPrivateCCGateway(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".cc-1214-sol")
	t.Setenv("CPA_CC_CONFIG", path)
	s := newTestServer(t)
	s.cfg.APIKeys = []string{"test-key", "second"}
	s.applyAccessConfig(nil, s.cfg)
	m := s.handlers.AuthManager
	e := &inspectionCapture{t: t}
	m.RegisterExecutor(e)
	a := &auth.Auth{ID: "cc-fixture", Provider: "codex", Status: auth.StatusActive, ProxyURL: "direct"}
	if _, err := m.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "gpt-6.2-sol"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	call := func(key, path, payload string, expect int) string {
		t.Helper()
		method := "GET"
		if payload != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(payload))
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, r)
		if w.Code != expect {
			t.Fatalf("%s status %d want %d", path, w.Code, expect)
		}
		if strings.Contains(w.Body.String(), "PRIVATE") {
			t.Fatal("error leak")
		}
		return w.Body.String()
	}
	if strings.Contains(call("test-key", "/v1/models", "", 200), ccbridge.Alias) {
		t.Fatal("enabled without configuration")
	}
	data := []byte(`{"api_key":"fixture","caller_scope":"` + session.CallerScope("test-key") + `"}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/models", "/v1/models?client_version=1"} {
		if strings.Contains(call("second", path, "", 200), ccbridge.Alias) {
			t.Fatal("private catalog leaked")
		}
		visible := call("test-key", path, "", 200)
		if !strings.Contains(visible, ccbridge.Alias) {
			t.Fatalf("absent catalog entry %s", path)
		}
		if strings.Contains(path, "?") {
			model := gjson.Get(visible, `models.#(slug=="cc-1214-sol")`)
			if model.Get("input_modalities.1").String() != "image" || model.Get("prefer_websockets").Bool() || !model.Get("supported_in_api").Bool() {
				t.Fatal("invalid catalog")
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	payload := `{"model":"cc-1214-sol","input":[{"role":"user","content":[{"type":"input_text","text":"PRIVATE"},{"type":"input_image","image_url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(buf.Bytes()) + `"}]}]}`
	call("second", "/v1/responses", payload, 404)
	call("test-key", "/v1/chat/completions", payload, 404)
	call("test-key", "/v1/responses", strings.Replace(payload, ccbridge.Alias, "deepseek-v4.1-flash-1214-uncensored", 1), 404)
	call("test-key", "/v1/responses", payload, 502)
	if e.calls != 1 {
		t.Fatalf("vision calls %d", e.calls)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(call("test-key", "/v1/models", "", 200), ccbridge.Alias) {
		t.Fatal("unsafe configuration not revoked")
	}
	call("test-key", "/v1/responses", payload, 404)
}
