package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func titleCall(provider, model string, key bool) (*cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) {
	a := &cliproxyauth.Auth{
		ID: "title-auth", Provider: provider, Attributes: map[string]string{},
		Metadata: map[string]any{"email": "fixture@example.invalid", "type": provider, "access_token": "fixture"},
	}
	if key {
		a.Attributes["api_key"] = "fixture"
		a.Metadata = nil
	}
	body := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"test"}]}`)
	opts := cliproxyexecutor.Options{
		OriginalRequest: body,
		SourceFormat:    sdktranslator.FormatOpenAI,
		Alt:             cliproxyexecutor.PrivateTitleAlt,
		Metadata:        map[string]any{cliproxyexecutor.RequestedModelMetadataKey: model, cliproxyexecutor.PinnedAuthMetadataKey: a.ID},
	}
	cliproxyexecutor.BindPrivateTitle(opts.Metadata, provider, model, a.ID)
	return a, cliproxyexecutor.Request{Model: model, Payload: body}, opts
}

func TestPrivateTitleNativeBinding(t *testing.T) {
	ctx := cliproxyexecutor.WithPrivateTitleContext(context.Background())
	for _, provider := range []string{"gemini", "gemini-cli", "claude"} {
		t.Run(provider, func(t *testing.T) {
			a, req, opts := titleCall(provider, "prefix/test", provider == "gemini")
			req.Model = "test"
			a.Prefix = "prefix"
			allowed := func() bool { return privateTitleAllowed(ctx, provider, a, req, opts, nil) }
			if !allowed() {
				t.Fatal("valid route denied")
			}
			if privateTitleAllowed(context.Background(), provider, a, req, opts, nil) {
				t.Fatal("untrusted context allowed")
			}
			opts.Headers = http.Header{"user-token": {"untrusted"}}
			if allowed() {
				t.Fatal("inbound headers allowed")
			}
			opts.Headers = nil
			a.Attributes["base_url"] = "https://unexpected.invalid/"
			if allowed() {
				t.Fatal("unapproved destination")
			}
			delete(a.Attributes, "base_url")
			req.Model = "unexpected"
			if allowed() {
				t.Fatal("model substitution")
			}
			req.Model = "test"
			a.ID = "different"
			if allowed() {
				t.Fatal("credential substitution")
			}
			a.ID = "title-auth"
			opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey] = "other"
			if allowed() {
				t.Fatal("metadata mismatch")
			}
			opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey] = "prefix/test"
			req.Payload = []byte(`{"model":"other"}`)
			if allowed() {
				t.Fatal("modified input accepted")
			}
		})
	}
}

func TestPrivateTitleCompatibleBinding(t *testing.T) {
	ctx := cliproxyexecutor.WithPrivateTitleContext(context.Background())
	a, req, opts := titleCall("openai-compatible-my-provider", "prefix/local", true)
	a.Prefix = "prefix"
	a.Attributes["base_url"] = "https://example.invalid/v1/"
	a.Attributes["compat_name"] = "My-Provider"
	a.Attributes["provider_key"] = "openai-compatible-my-provider"
	req.Model = "upstream"
	cfg := &config.OpenAICompatibility{
		Name: "My-Provider", BaseURL: "https://example.invalid/v1", Prefix: "prefix",
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "fixture"}},
		Models:        []config.OpenAICompatibilityModel{{Name: "upstream", Alias: "local"}},
	}
	allowed := func() bool { return privateTitleAllowed(ctx, "openai-compatible-my-provider", a, req, opts, cfg) }
	if !allowed() {
		t.Fatal("matching provider, auth and alias denied")
	}
	if privateTitleAllowed(ctx, "openai-compatible-my-provider", a, req, opts, nil) {
		t.Fatal("missing configuration allowed")
	}
	req.Model = "wrong"
	if allowed() {
		t.Fatal("unmapped upstream model allowed")
	}
	req.Model = "upstream"
	cfg.Models[0].Alias = "someone-else"
	if allowed() {
		t.Fatal("unconfigured alias allowed")
	}
	cfg.Models[0].Alias = "local"
	cfg.Disabled = true
	if allowed() {
		t.Fatal("disabled provider allowed")
	}
	cfg.Disabled = false
	a.Attributes["api_key"] = "other"
	if allowed() {
		t.Fatal("unconfigured credential allowed")
	}
	a.Attributes["api_key"] = "fixture"
	a.Attributes["base_url"] = "https://different.invalid"
	if allowed() {
		t.Fatal("alternate endpoint allowed")
	}
	cfg.BaseURL = "http://example.invalid"
	a.Attributes["base_url"] = cfg.BaseURL
	if allowed() {
		t.Fatal("plain HTTP allowed")
	}
}

type titleRoundTrip func(*http.Request) (*http.Response, error)

func (f titleRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPrivateTitleTransport(t *testing.T) {
	n := 0
	base := &http.Client{Transport: titleRoundTrip(func(req *http.Request) (*http.Response, error) {
		n++
		if n > 1 {
			t.Fatal("redirect followed")
		}
		return &http.Response{Request: req, StatusCode: 307, Header: http.Header{"Location": {"https://other.invalid/target"}}, Body: io.NopCloser(strings.NewReader("secret"))}, nil
	})}
	req, err := http.NewRequest(http.MethodPost, "https://example.invalid/chat", strings.NewReader("test"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := privateTitleClient(base).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if base.CheckRedirect != nil || n != 1 || resp.StatusCode != 307 {
		t.Fatal("shared client changed or redirect followed")
	}
	out := cliproxyexecutor.Response{Headers: http.Header{"X-Secret": {"secret"}}}
	ctx := context.Background()
	err = statusErr{code: 429, msg: "secret"}
	privateTitleResult(ctx, &out, &err)
	var status cliproxyexecutor.StatusError
	if out.Headers != nil || strings.Contains(err.Error(), "secret") || !errors.As(err, &status) || status.StatusCode() != 429 {
		t.Fatal("error or headers leaked, or status lost")
	}
}

func TestPrivateTitleRejectsUnmarkedCalls(t *testing.T) {
	cfg := &config.Config{}
	a, req, opts := titleCall("gemini", "m", true)
	delete(opts.Metadata, cliproxyexecutor.PrivateTitleMetadataKey)
	type execute func(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	for _, dispatch := range []execute{(&ClaudeExecutor{}).Execute, NewGeminiExecutor(cfg).Execute, NewGeminiCLIExecutor(cfg).Execute, NewOpenAICompatExecutor("gemini", cfg).Execute} {
		_, err := dispatch(cliproxyexecutor.WithPrivateTitleContext(context.Background()), a, req, opts)
		var status cliproxyexecutor.StatusError
		if !errors.As(err, &status) || status.StatusCode() != 403 {
			t.Fatalf("forged metadata allowed: %v", err)
		}
	}
}

func TestPrivateTitleCompatTransport(t *testing.T) {
	a, req, opts := titleCall("openai-compatible-my-provider", "local", true)
	a.Attributes["base_url"] = "https://example.invalid/v1"
	a.Attributes["compat_name"] = "my-provider"
	a.Attributes["provider_key"] = "openai-compatible-my-provider"
	req.Model = "upstream"
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name: "my-provider", BaseURL: a.Attributes["base_url"],
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "fixture"}},
		Models:        []config.OpenAICompatibilityModel{{Name: "upstream", Alias: "local"}},
	}}}
	exec := NewOpenAICompatExecutor("openai-compatible-my-provider", cfg)
	calls := 0
	rt := titleRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls > 1 || r.URL.String() != "https://example.invalid/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("redirect, destination or authentication mismatch")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(body), `"model":"upstream"`) {
			t.Fatal("alias not resolved")
		}
		return &http.Response{Request: r, StatusCode: 307, Header: http.Header{"Location": {"https://other.invalid/"}}, Body: io.NopCloser(strings.NewReader("secret"))}, nil
	})
	ctx := context.WithValue(cliproxyexecutor.WithPrivateTitleContext(context.Background()), "cliproxy.roundtripper", rt)
	if _, ok := helps.NewProxyAwareHTTPClient(ctx, cfg, a, 0).Transport.(titleRoundTrip); !ok {
		t.Fatal("fixture transport not installed")
	}
	_, err := exec.Execute(ctx, a, req, opts)
	var status cliproxyexecutor.StatusError
	if calls != 1 || !errors.As(err, &status) || status.StatusCode() != 307 || strings.Contains(err.Error(), "secret") {
		t.Fatalf("calls=%d status=%v", calls, err)
	}
}
