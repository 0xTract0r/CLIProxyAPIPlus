package convtitle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

type routeStub struct {
	home       bool
	selected   *auth.Auth
	selectErr  error
	executeErr error
	chosen     []string
	kind       string
	provider   string
	model      string
	req        executor.Request
	opts       executor.Options
	private    bool
	inherited  bool
}

type inboundKey struct{}

func (r *routeStub) HomeEnabled() bool { return r.home }
func (r *routeStub) SelectAuthByKind(_ context.Context, provider, model, kind string, _ executor.Options) (*auth.Auth, error) {
	r.provider, r.model, r.kind = provider, model, kind
	return r.selected, r.selectErr
}

func (r *routeStub) Execute(ctx context.Context, providers []string, req executor.Request, opts executor.Options) (executor.Response, error) {
	r.chosen, r.req, r.opts = providers, req, opts
	r.private, r.inherited = executor.IsPrivateTitleContext(ctx), ctx.Value(inboundKey{}) != nil
	body := `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Reading club"}}]}`
	if r.provider == "codex" {
		body = `{"status":"completed","error":null,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Reading club"}]}]}`
	}
	return executor.Response{Payload: []byte(body)}, r.executeErr
}

func titleCredential(provider string, apiKey bool) *auth.Auth {
	a := &auth.Auth{
		ID: "fixed-id", Provider: provider, Attributes: map[string]string{},
		Metadata: map[string]any{"email": "user@example.invalid", "type": provider, "access_token": "test-value"},
	}
	if apiKey {
		a.Attributes["api_key"] = "test-value"
		a.Metadata = nil
	}
	return a
}

func TestBoundTitleRoutes(t *testing.T) {
	for _, tc := range []struct {
		provider, model, expectedKind string
	}{
		{"codex", Model, auth.AuthKindOAuth},
		{"codex", "gpt-other", auth.AuthKindOAuth},
		{"claude", "claude-model", auth.AuthKindOAuth},
		{"gemini", "gemini-flash", auth.AuthKindAPIKey},
		{"gemini-cli", "gemini-flash", auth.AuthKindOAuth},
		{"openai:other", "family/model", auth.AuthKindAPIKey},
	} {
		t.Run(tc.provider+"-"+tc.model, func(t *testing.T) {
			id := strings.TrimPrefix(tc.provider, "openai:")
			a := titleCredential(id, tc.expectedKind == auth.AuthKindAPIKey)
			if id == "other" {
				id = "openai-compatible-other"
				a.Provider = id
				a.Attributes["compat_name"] = "Other"
				a.Attributes["provider_key"] = id
				a.Attributes["base_url"] = "https://compat.example.invalid/v1"
			}
			r := &routeStub{selected: a}
			ctx := context.WithValue(context.Background(), inboundKey{}, "inbound-credential")
			if tc.model != Model {
				ctx = WithTarget(ctx, Target{Provider: tc.provider, Model: tc.model})
			}
			got, err := NewGenerator(r)(ctx, "sample")
			if got != "Reading club" || err != nil {
				t.Fatalf("got %q, error=%v (kind=%s)", got, err, a.AuthKind())
			}
			if r.kind != tc.expectedKind || r.model != tc.model || r.req.Model != tc.model || r.provider != id || len(r.chosen) != 1 || r.chosen[0] != id {
				t.Fatal("route not pinned")
			}
			if !r.private || r.inherited || r.opts.Headers != nil || r.opts.Query != nil || !executor.PrivateTitleMatches(r.opts, id, tc.model, a.ID) {
				t.Fatal("private dispatch not bound or inherited caller values")
			}
			if executor.PrivateTitleMatches(r.opts, id, "substituted", a.ID) || executor.PrivateTitleMatches(r.opts, "wrong", tc.model, a.ID) || executor.PrivateTitleMatches(r.opts, id, tc.model, "different") {
				t.Fatal("accepted a changed route")
			}
			payload := gjson.ParseBytes(r.req.Payload)
			if payload.Get("model").String() != tc.model || payload.Get("tools").Exists() || strings.Contains(string(r.req.Payload), "inbound-credential") {
				t.Fatal("unsafe body")
			}
			if id == "codex" {
				if r.opts.Metadata[executor.DisallowFreeAuthMetadataKey] != true || payload.Get("input.0.content.0.text").String() != "sample" {
					t.Fatal("codex policy changed")
				}
			} else if r.opts.SourceFormat.String() != "openai" || payload.Get("messages.1.content").String() != "sample" || payload.Get("messages.#").Int() != 2 {
				t.Fatal("chat translator envelope missing")
			}
		})
	}
}

func TestBoundTitleRejectsWrongRoute(t *testing.T) {
	invalid := []Target{{}, {"bad", "m"}, {"openai:codex", "m"}, {"openai:https://untrusted.invalid", "m"}, {"claude", "x\ny"}, {"gemini", "m?q"}}
	for _, target := range invalid {
		r := &routeStub{selected: titleCredential("codex", false)}
		if _, err := NewGenerator(r)(WithTarget(context.Background(), target), "sample"); err == nil || IsRetryable(err) || r.provider != "" {
			t.Fatal("invalid target passed selection")
		}
	}
	a := titleCredential("codex", false)
	a.Attributes["base_url"] = "https://untrusted.invalid/"
	for _, r := range []*routeStub{{home: true}, {selected: a}, {selected: titleCredential("codex", true)}, {selected: titleCredential("claude", false)}} {
		if _, err := NewGenerator(r)(context.Background(), "sample"); err == nil || IsRetryable(err) || len(r.chosen) > 0 {
			t.Fatal("wrong credential or policy denial retried")
		}
	}
	compat := titleCredential("other", true)
	compat.Attributes["compat_name"] = "other"
	for _, base := range []string{"", "https://user@untrusted.invalid", "http://untrusted.invalid", "https://untrusted.invalid/v1?key=x", "https://untrusted.invalid/v1#secret"} {
		compat.Attributes["base_url"] = base
		if ProviderForAuth(compat) != "" {
			t.Fatal("invalid compatibility endpoint allowed")
		}
	}
	opts := executor.Options{Alt: executor.PrivateTitleAlt, Metadata: map[string]any{}}
	executor.MarkPrivateTitle(opts.Metadata)
	if !executor.PrivateTitleMatches(opts, "codex", Model, "id") || executor.PrivateTitleMatches(opts, "codex", "other", "id") {
		t.Fatal("legacy marker no longer restricted to Luna")
	}
	opts.Metadata[executor.PrivateTitleMetadataKey] = map[string]any{"model": Model}
	if executor.PrivateTitleMatches(opts, "codex", Model, "id") {
		t.Fatal("forged marker accepted")
	}
}

type routeStatus int

func (s routeStatus) StatusCode() int { return int(s) }
func (s routeStatus) Error() string   { return "untrusted-secret" }

func TestBoundTitleRetryClassification(t *testing.T) {
	for _, code := range []int{400, 401, 402, 403, 404, 409, 429, 500, 501, 502, 503, 504} {
		r := &routeStub{selected: titleCredential("codex", false), executeErr: fmt.Errorf("provider: %w", routeStatus(code))}
		_, err := NewGenerator(r)(context.Background(), "sample")
		want := code == 401 || code == 402 || code == 429 || code == 500 || code == 502 || code == 503 || code == 504
		if err == nil || IsRetryable(err) != want || strings.Contains(err.Error(), "untrusted-secret") {
			t.Errorf("status %d retry classification or error redaction failed", code)
		}
	}
	for _, code := range []string{"auth_not_found", "auth_unavailable", "executor_not_found", "invalid_auth_kind", "home_unavailable"} {
		r := &routeStub{selectErr: &auth.Error{Code: code, Message: "untrusted-secret", HTTPStatus: 503}}
		_, err := NewGenerator(r)(context.Background(), "sample")
		if err == nil || IsRetryable(err) != (code != "invalid_auth_kind" && code != "home_unavailable") || strings.Contains(err.Error(), "untrusted-secret") {
			t.Errorf("auth code %q classification failed", code)
		}
	}
	for _, err := range []error{context.Canceled, context.DeadlineExceeded, errors.New("429"), nil} {
		if IsRetryable(err) {
			t.Error("ambiguous or cancelled attempt retried")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := &routeStub{selectErr: routeStatus(401)}
	if _, err := NewGenerator(r)(ctx, "sample"); err == nil || IsRetryable(err) || r.provider != "" {
		t.Fatal("cancelled request dispatched")
	}
	for _, raw := range []string{`{"error":{"message":"secret"}}`, `{"choices":[{"message":{"role":"assistant","content":"secret"},"finish_reason":"length"}]}`, `{}`, `bad`} {
		if got, err := parseTitle([]byte(raw), false); err == nil || IsRetryable(err) || got != "" {
			t.Error("accepted malformed result")
		}
	}
}
