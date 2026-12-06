package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func directClaudeMessagesContext() context.Context {
	return context.Background()
}

func directClaudeOAuthAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		Attributes: map[string]string{
			"api_key": "sk-ant-oat-direct-messages-test",
		},
		Metadata: claudeOAuthTestMetadata(),
	}
}

func TestApplyClaudeCloak_DirectMessagesPreservesCallerBody(t *testing.T) {
	payload := []byte(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"caller system"}],"thinking":{"type":"adaptive","display":"summarized"},"tools":[{"name":"caller_tool"}],"messages":[{"role":"user","content":"hello"}]}`)

	authNever := directClaudeOAuthAuth()
	authNever.Attributes["cloak_mode"] = "never"
	got, cloaked, err := applyCloaking(directClaudeMessagesContext(), &config.Config{}, authNever, payload, "sk-ant-oat-direct-messages-test", false, true)
	if err != nil {
		t.Fatalf("applyCloaking() error = %v", err)
	}
	if cloaked {
		t.Fatal("applyCloaking() cloaked = true, want direct Messages passthrough when cloak_mode is never")
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("direct Messages body changed: got %s, want %s", got, payload)
	}
}

// fork(anticorr): on api.anthropic.com a direct Messages request carrying a FOREIGN
// (non-claude-cli) caller User-Agent is cloaked to the native CLI shape — the caller
// fingerprint must never reach Anthropic. resolveClaudeWirePolicy's auto branch cloaks a
// plain api_key with a non-claude-cli UA (ShouldCloak("auto", <non-claude UA>)=true), and
// applyClaudeManagedProtocolHeaders pins X-App=cli on first-party egress (a8ac0c20
// invariant). Upstream's "preserve caller fingerprint" is the caller-owned semantics the
// fork intentionally overrides on first-party Anthropic egress.
func TestApplyClaudeHeaders_DirectMessagesCloaksForeignCallerFingerprint(t *testing.T) {
	ctx := directClaudeMessagesContext()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	incoming := http.Header{
		"User-Agent":     {"pi (darwin; arm64)"},
		"Anthropic-Beta": {"caller-beta-2099-01-01"},
	}
	body := []byte(`{"model":"claude-opus-5-5","thinking":{"type":"adaptive","display":"summarized"}}`)

	if err := applyClaudeHeaders(req, directClaudeAPIKeyAuth(), "sk-ant-api03-direct-messages-test", false, nil, body, &config.Config{}, incoming, false); err != nil {
		t.Fatalf("applyClaudeHeaders() error = %v", err)
	}
	if got := req.Header.Get("User-Agent"); got == incoming.Get("User-Agent") || !strings.HasPrefix(got, "claude-cli/") {
		t.Fatalf("User-Agent = %q, want cloaked claude-cli shape instead of the foreign caller UA", got)
	}
	if got := helps.HeaderValueCaseInsensitive(req.Header, "X-App"); got != "cli" {
		t.Fatalf("X-App = %q, want cli pinned on first-party Anthropic egress", got)
	}
	// The caller's own beta survives (union), but the claude-cli floor is added so the
	// outbound Anthropic-Beta matches the native CLI set rather than the raw caller value.
	betas := helps.HeaderValueCaseInsensitive(req.Header, "Anthropic-Beta")
	if !strings.Contains(betas, "caller-beta-2099-01-01") {
		t.Fatalf("Anthropic-Beta = %q, want caller beta preserved in the union", betas)
	}
	if !strings.Contains(betas, "claude-code-20250219") {
		t.Fatalf("Anthropic-Beta = %q, want claude-code CLI floor added by the cloak", betas)
	}
}

// fork(anticorr): a direct Messages request to api.anthropic.com from a FOREIGN caller
// (non-claude-cli UA, plain api_key) is cloaked to the native CLI wire+body shape — the
// claude-cli UA, X-App=cli, the claude-cli beta floor, and the injected CLI identity +
// billing system blocks. The caller's own content (system text, tool names, thinking
// display) still rides through; only the fingerprint is normalized to claude-cli so the
// foreign shape never reaches Anthropic. Upstream's "preserve caller shape" is the
// caller-owned semantics the fork intentionally overrides on first-party egress.
func TestClaudeExecutor_DirectMessagesOfficialUpstreamCloaksForeignCaller(t *testing.T) {
	var seenBody []byte
	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_direct","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	incoming := http.Header{
		"User-Agent":     {"pi (darwin; arm64)"},
		"Anthropic-Beta": {"caller-beta-2099-01-01"},
	}
	auth := directClaudeAPIKeyAuth()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	payload := []byte(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"caller system","cache_control":{"type":"ephemeral"}}],"thinking":{"type":"adaptive","display":"summarized"},"tools":[{"name":"caller_tool","description":"caller tool","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hello"}],"max_tokens":32}`)

	_, err := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      incoming,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := seenHeaders.Get("User-Agent"); got == incoming.Get("User-Agent") || !strings.HasPrefix(got, "claude-cli/") {
		t.Fatalf("User-Agent = %q, want cloaked claude-cli shape instead of foreign caller UA; headers=%v", got, seenHeaders)
	}
	if got := helps.HeaderValueCaseInsensitive(seenHeaders, "X-App"); got != "cli" {
		t.Fatalf("X-App = %q, want cli on first-party Anthropic egress; headers=%v", got, seenHeaders)
	}
	betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta")
	if !strings.Contains(betas, "caller-beta-2099-01-01") {
		t.Fatalf("Anthropic-Beta = %q, want caller beta preserved in the union", betas)
	}
	if !strings.Contains(betas, "claude-code-20250219") {
		t.Fatalf("Anthropic-Beta = %q, want claude-code CLI floor added by the cloak", betas)
	}
	if !ojson.GetBytes(seenBody, "system.#(text==\"You are Claude Code, Anthropic's official CLI for Claude.\")").Exists() {
		t.Fatal("cloaked direct Messages request must carry the CLI identity system block")
	}
	if !strings.Contains(string(seenBody), "x-anthropic-billing-header:") {
		t.Fatalf("cloaked direct Messages request must carry the billing header: %s", seenBody)
	}
	// Caller content still rides through the cloak.
	if got := ojson.GetBytes(seenBody, "thinking.display").String(); got != "summarized" {
		t.Fatalf("thinking.display = %q, want summarized preserved", got)
	}
	if got := ojson.GetBytes(seenBody, "tools.0.name").String(); got != "caller_tool" {
		t.Fatalf("tool name = %q, want caller_tool preserved (default api key cloak does not alias tools)", got)
	}
	// Default api-key cloak injects device_id but does NOT synthesize a CLI account_uuid.
	rawUserID := ojson.GetBytes(seenBody, "metadata.user_id").String()
	if got := ojson.Get(rawUserID, "device_id").String(); got == "" {
		t.Fatalf("metadata.user_id has no synthetic device_id: %s", rawUserID)
	}
	if got := ojson.Get(rawUserID, "account_uuid").String(); got != "" {
		t.Fatalf("account_uuid = %q, default api key cloak must not synthesize a CLI account_uuid", got)
	}
}

func directClaudeAPIKeyAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		Attributes: map[string]string{
			"api_key": "sk-ant-api03-direct-messages-test",
		},
	}
}

// fork(anticorr): a cloaked direct Messages api_key request (foreign caller UA) egresses
// the UNION of the claude-cli beta floor and the caller's own beta — the caller beta
// survives but the native CLI set is added so the wire matches claude-cli. A plain api
// key still gets no oauth beta (that stays an OAuth/fingerprint-profile signal).
func TestApplyClaudeHeaders_DirectMessagesAPIKeyUnionsCLIFloorBetas(t *testing.T) {
	ctx := directClaudeMessagesContext()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	incoming := http.Header{
		"User-Agent":     {"pi (darwin; arm64)"},
		"Anthropic-Beta": {"caller-beta-2099-01-01"},
	}
	body := []byte(`{"model":"claude-opus-5-5","thinking":{"type":"adaptive","display":"summarized"}}`)

	if err := applyClaudeHeaders(req, directClaudeAPIKeyAuth(), "sk-ant-api03-direct-messages-test", false, nil, body, &config.Config{}, incoming, false); err != nil {
		t.Fatalf("applyClaudeHeaders() error = %v", err)
	}
	betas := req.Header.Get("Anthropic-Beta")
	if !strings.Contains(betas, "caller-beta-2099-01-01") {
		t.Fatalf("Anthropic-Beta = %q, want caller beta preserved in the union", betas)
	}
	if !strings.Contains(betas, "claude-code-20250219") {
		t.Fatalf("Anthropic-Beta = %q, want claude-code CLI floor added by the cloak", betas)
	}
	if strings.Contains(betas, "oauth-2025-04-20") {
		t.Fatalf("Anthropic-Beta = %q, a plain api key must not add the oauth beta", betas)
	}
}

func TestApplyClaudeHeaders_DirectMessagesOAuthInjectsOAuthBetaWhenEmpty(t *testing.T) {
	ctx := directClaudeMessagesContext()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	incoming := http.Header{
		"User-Agent": {"pi (darwin; arm64)"},
	}
	body := []byte(`{"model":"claude-opus-5-5","thinking":{"type":"adaptive","display":"summarized"}}`)

	auth := directClaudeOAuthAuth()
	if err := applyClaudeHeaders(req, auth, "sk-ant-oat-direct-messages-test", false, nil, body, &config.Config{}, incoming, false); err != nil {
		t.Fatalf("applyClaudeHeaders() error = %v", err)
	}
	betas := req.Header.Get("Anthropic-Beta")
	if !strings.Contains(betas, "oauth-2025-04-20") || !strings.Contains(betas, "claude-code-20250219") {
		t.Fatalf("Anthropic-Beta = %q, want oauth-2025-04-20 and claude-code-20250219 for OAuth", betas)
	}
}

func TestClaudeExecutor_PreserveCallerFingerprintAlignsSessionIDWithBody(t *testing.T) {
	var seenBody []byte
	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_direct","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	incoming := http.Header{
		"User-Agent":                  {"pi (darwin; arm64)"},
		"X-Claude-Code-Session-Id":    {"forged-session-a"},
		"X-Claude-Code-Request-Class": {"forged-class"},
	}
	auth := directClaudeOAuthAuth()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	payload := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hello"}],"max_tokens":32}`)

	_, err := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      incoming,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	headerSession := seenHeaders.Get("X-Claude-Code-Session-Id")
	if headerSession == "forged-session-a" {
		t.Fatalf("X-Claude-Code-Session-Id forwarded forged unconfirmed session %q", headerSession)
	}
	if headerSession == "" {
		t.Fatal("X-Claude-Code-Session-Id is empty, want authoritative session ID")
	}

	// Verify header session matches session_id embedded in metadata.user_id:
	rawUserID := ojson.GetBytes(seenBody, "metadata.user_id").String()
	bodySession := ojson.Get(rawUserID, "session_id").String()
	if bodySession == "" {
		t.Fatalf("metadata.user_id has no session_id: %s", rawUserID)
	}
	if headerSession != bodySession {
		t.Fatalf("header session %q != body session %q", headerSession, bodySession)
	}

	// Verify unconfirmed caller's X-Claude-Code-Request-Class was not leaked:
	if got := seenHeaders.Get("X-Claude-Code-Request-Class"); got != "" {
		t.Fatalf("X-Claude-Code-Request-Class = %q, want stripped for unconfirmed caller", got)
	}
}

func TestApplyClaudeCloakThinkingDisplay(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		model string
		want  string
	}{
		{name: "opus adaptive", model: "claude-opus-5-5", body: `{"model":"claude-opus-5-5","thinking":{"type":"adaptive"}}`, want: "updates"},
		{name: "fable enabled", model: "claude-fable-5-1", body: `{"model":"claude-fable-5-1","thinking":{"type":"enabled"}}`, want: "updates"},
		{name: "sonnet adaptive", model: "claude-sonnet-5", body: `{"model":"claude-sonnet-5","thinking":{"type":"adaptive"}}`, want: "updates"},
		{name: "explicit summarized", model: "claude-opus-5-5", body: `{"model":"claude-opus-5-5","thinking":{"type":"adaptive","display":"summarized"}}`, want: "summarized"},
		{name: "explicit omitted", model: "claude-sonnet-5", body: `{"model":"claude-sonnet-5","thinking":{"type":"adaptive","display":"omitted"}}`, want: "omitted"},
		{name: "disabled", model: "claude-opus-5-5", body: `{"model":"claude-opus-5-5","thinking":{"type":"disabled"}}`, want: ""},
		{name: "legacy model", model: "claude-opus-4-6", body: `{"model":"claude-opus-4-6","thinking":{"type":"adaptive"}}`, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := applyClaudeCloakThinkingDisplay([]byte(test.body), false)
			if display := ojson.GetBytes(got, "thinking.display").String(); display != test.want {
				t.Fatalf("model=%s thinking.display = %q, want %q; body=%s", test.model, display, test.want, got)
			}
		})
	}
}
