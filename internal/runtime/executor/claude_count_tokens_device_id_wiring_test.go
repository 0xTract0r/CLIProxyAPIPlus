package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/tidwall/gjson"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// fork(anticorr) C1 guard — per-account synthetic device_id on the count_tokens
// path for a non-Anthropic gateway + unprofiled API key.
//
// device_id normalization is gateway-agnostic: the serving path
// (claude_executor_cloaking.go F1) rewrites metadata.user_id.device_id on EVERY
// claude serving request for a non-OAuth / non-claude-code-cli credential, gated
// only by !ProfileClaudeCodeCLI, never by the upstream origin. The count_tokens
// path (countTokensUpstream) must hold the same invariant: baseline a8ac0c20
// called helps.InjectAccountDeviceIDWithOptions(...,false) unconditionally so the
// same account that normalizes its device_id when serving does not leak a
// client-controlled device_id when counting tokens.
//
// The upstream PR#5047 merge reshaped count_tokens around a doc(ojson) pipeline
// where only the anthropic/claude-code-cli shape (directAnthropic ||
// alignCLICountTokensShape) runs doc.Delete("metadata"); the else branch
// (non-anthropic gateway, unprofiled API key — the live caller is Kimi, which
// calls countTokensUpstream directly with a Kimi base URL) was left with NO
// device_id handling, so an inbound metadata.user_id.device_id passes straight to
// the wire. That is both a cross-endpoint fingerprint tell (serving normalizes,
// count_tokens does not) and a client-controlled cross-account correlation vector.
//
// Red condition: the else branch in countTokensUpstream performs no device_id
// normalization (the MERGE-REVIEW placeholder state). The inbound sentinel
// device_id then survives to the wire and the first subtest fails.
//
// fabricate=false contract: the normalization only rewrites an EXISTING device_id
// inside metadata.user_id; it must never be weakened by the anthropic/CLI side,
// which still deletes metadata outright. The second subtest locks that stricter
// shape.
//
// Level: executor-wiring.
func TestClaudeExecutor_CountTokens_NonAnthropicGatewayNormalizesDeviceID(t *testing.T) {
	const sentinelDeviceID = "0000000000000000000000000000000000000000000000000000deadbeefcafe"

	t.Run("non-anthropic gateway api_key normalizes metadata.user_id.device_id", func(t *testing.T) {
		var seenBody []byte
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", kimiRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenBody, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"input_tokens":7}`)),
			}, nil
		}))

		authDir := t.TempDir()
		const apiKey = "kimi-count-tokens-device-id"
		auth := &cliproxyauth.Auth{
			ID:         "kimi-count-tokens-device-id-wiring",
			Provider:   "kimi",
			Attributes: map[string]string{},
			Metadata:   map[string]any{"access_token": apiKey},
		}

		// Inbound payload carries a recognizable sentinel device_id inside the
		// metadata.user_id JSON string (the exact wire shape Claude Code sends).
		payload := []byte(`{"model":"kimi-k2.5(max)","messages":[{"role":"user","content":"hello"}],` +
			`"metadata":{"user_id":"{\"device_id\":\"` + sentinelDeviceID + `\",\"account_uuid\":\"\",\"session_id\":\"sess-ct\"}"}}`)

		if _, errCount := NewKimiExecutor(&config.Config{AuthDir: authDir}).CountTokens(ctx, auth,
			cliproxyexecutor.Request{Model: "kimi-k2.5(max)", Payload: payload},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload}); errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		if len(seenBody) == 0 {
			t.Fatal("expected an upstream count_tokens request")
		}

		// Positive pin first: the request really arrived for this model, so the
		// device_id assertion below cannot pass vacuously.
		if got := ojson.GetBytes(seenBody, "model").String(); got == "" {
			t.Fatalf("upstream model is empty: %s", seenBody)
		}

		// metadata.user_id is a JSON *string* whose content is JSON; parse the
		// inner device_id out of the outbound wire body.
		userIDStr := gjson.GetBytes(seenBody, "metadata.user_id").String()
		if userIDStr == "" {
			t.Fatalf("outbound body has no metadata.user_id: %s", seenBody)
		}
		outboundDeviceID := gjson.Get(userIDStr, "device_id").String()
		if outboundDeviceID == "" {
			t.Fatalf("outbound metadata.user_id has no device_id: %q", userIDStr)
		}

		if outboundDeviceID == sentinelDeviceID {
			t.Fatalf("count_tokens device_id NOT normalized on the non-anthropic else branch: inbound sentinel %q reached the wire (InjectAccountDeviceIDDoc call site missing)", sentinelDeviceID)
		}

		// The rewrite must be the per-account synthetic value, not just any change
		// (blanking / random would also differ from the sentinel), and must equal
		// the value the serving path derives for the same account.
		want := helps.SyntheticDeviceID(authDir, auth, apiKey)
		if outboundDeviceID != want {
			t.Fatalf("outbound device_id = %q, want per-account synthetic %q", outboundDeviceID, want)
		}

		// fabricate=false: account_uuid and the caller's session_id survive; only
		// device_id is swapped.
		if got := gjson.Get(userIDStr, "session_id").String(); got != "sess-ct" {
			t.Fatalf("session_id = %q, want the caller value preserved (fabricate=false swaps device_id only)", got)
		}
	})

	t.Run("non-anthropic gateway preserves a flat-string metadata.user_id (no device_id JSON)", func(t *testing.T) {
		// Intent lock for the device_id normalization guard in countTokensUpstream.
		//
		// The else branch gates the InjectAccountDeviceIDDoc call on an inbound
		// metadata.user_id that is already a JSON string carrying a device_id field:
		//
		//   } else if userIDStr := doc.Get("metadata.user_id").String();
		//            userIDStr != "" && ojson.Get(userIDStr, "device_id").Exists() {
		//
		// That guard is an INTENTIONAL tightening over baseline a8ac0c20, not an
		// equivalent restoration. Literal a8ac0c20 called
		// InjectAccountDeviceIDWithOptions(...,false) unconditionally, and
		// fabricate=false only suppresses fabrication when metadata.user_id is
		// ENTIRELY MISSING — for a legacy flat-string user_id (which EXISTS but is
		// not device_id JSON), InjectAccountDeviceID* still replaces it wholesale
		// with a synthetic JSON user_id. This project deliberately does NOT do that
		// on count_tokens, so an opaque caller-owned user_id (the upstream PR#5045 /
		// PR#5047 "caller owns body" contract that Kimi relies on) is preserved
		// byte-for-byte.
		//
		// A future maintainer aligning count_tokens to the serving path might drop
		// the device_id-JSON guard and call InjectAccountDeviceIDDoc unconditionally;
		// that would silently rewrite this caller's "caller-user" into a synthetic
		// JSON object and break the Kimi caller-owned-body contract. This subtest
		// pins the preservation as deliberate so that regression is caught.
		var seenBody []byte
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", kimiRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenBody, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"input_tokens":5}`)),
			}, nil
		}))

		authDir := t.TempDir()
		const apiKey = "kimi-count-tokens-flatstring-user-id"
		auth := &cliproxyauth.Auth{
			ID:         "kimi-count-tokens-flatstring-user-id-wiring",
			Provider:   "kimi",
			Attributes: map[string]string{},
			Metadata:   map[string]any{"access_token": apiKey},
		}

		// Inbound metadata.user_id is a legacy flat string with no device_id field.
		payload := []byte(`{"model":"kimi-k2.5(max)","messages":[{"role":"user","content":"hello"}],` +
			`"metadata":{"user_id":"caller-user"}}`)

		if _, errCount := NewKimiExecutor(&config.Config{AuthDir: authDir}).CountTokens(ctx, auth,
			cliproxyexecutor.Request{Model: "kimi-k2.5(max)", Payload: payload},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload}); errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		if len(seenBody) == 0 {
			t.Fatal("expected an upstream count_tokens request")
		}

		// Positive pin first so the preservation assertions cannot pass vacuously.
		if got := ojson.GetBytes(seenBody, "model").String(); got == "" {
			t.Fatalf("upstream model is empty: %s", seenBody)
		}

		// The flat-string user_id survives untouched: it is neither normalized nor
		// replaced with a synthetic JSON object.
		if got := ojson.GetBytes(seenBody, "metadata.user_id").String(); got != "caller-user" {
			t.Fatalf("metadata.user_id = %q, want the flat-string caller value preserved (device_id guard must not rewrite a non-device_id user_id)", got)
		}

		// Defense in depth: assert no synthetic device_id leaked in. If the guard
		// were removed, "caller-user" would become {"device_id":"<synthetic>",...}
		// and this inner device_id would exist.
		userIDStr := gjson.GetBytes(seenBody, "metadata.user_id").String()
		if gjson.Get(userIDStr, "device_id").Exists() {
			synthetic := helps.SyntheticDeviceID(authDir, auth, apiKey)
			t.Fatalf("flat-string user_id was fabricated into device_id JSON (synthetic=%q): %q — the device_id guard was bypassed", synthetic, userIDStr)
		}
	})

	t.Run("anthropic gateway deletes metadata outright (stricter shape stays)", func(t *testing.T) {
		var seenBody []byte
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenBody, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"input_tokens":11}`)),
				Request:    req,
			}, nil
		})))
		auth := &cliproxyauth.Auth{
			ID:         "anthropic-count-tokens-device-id-wiring",
			Attributes: map[string]string{"api_key": "key-anthropic-ct"},
		}
		payload := []byte(`{"model":"claude-opus-4-6","messages":[{"role":"user","content":"hello"}],` +
			`"metadata":{"user_id":"{\"device_id\":\"` + sentinelDeviceID + `\",\"account_uuid\":\"\",\"session_id\":\"sess-ct\"}"}}`)
		if _, errCount := NewClaudeExecutor(&config.Config{}).CountTokens(ctx, auth,
			cliproxyexecutor.Request{Model: "claude-opus-4-6", Payload: payload},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload}); errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		if len(seenBody) == 0 {
			t.Fatal("expected an upstream count_tokens request")
		}
		if got := ojson.GetBytes(seenBody, "messages.#").Int(); got != 1 {
			t.Fatalf("upstream messages length = %d, want 1: %s", got, seenBody)
		}
		// api.anthropic.com rejects metadata on count_tokens, so the whole field is
		// deleted — stricter than normalization and must not regress to it.
		if got := ojson.GetBytes(seenBody, "metadata"); got.Exists() {
			t.Fatalf("anthropic count_tokens metadata = %s, want deleted outright", got.Raw)
		}
	})
}
