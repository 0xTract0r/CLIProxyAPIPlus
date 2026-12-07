package executor

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// TestApplyCodexPromptCacheHeadersFallbackDerivesPerAccount is the fork(anticorr
// item6) guard for the websocket prompt_cache_key fallback. When the client does
// NOT provide a prompt_cache_key, the fallback must be derived PER ACCOUNT
// (codexIdentityConfuseUUID seeded with auth.ID), not from the account-independent
// helps.ProviderSessionUUID. Otherwise the SAME conversation session routed through
// account rotation egresses the SAME prompt_cache_key (body + session-id /
// Conversation_id headers) on two different accounts, cross-linking them upstream.
//
// It asserts three properties:
//   - two distinct accounts with the SAME session metadata get DIFFERENT fallback
//     keys (the regression this fix closes; account-independent derivation would make
//     these equal);
//   - the derived key matches codexIdentityConfuseUUID(auth.ID, "prompt-cache-session",
//     ProviderSessionUUID(...)), i.e. it is the per-account confusion of the stable
//     session UUID;
//   - the SAME account with the SAME session is stable across requests (prompt cache
//     hits preserved — OpenAI prompt cache is per-account, so per-account derivation
//     has zero cache loss).
func TestApplyCodexPromptCacheHeadersFallbackDerivesPerAccount(t *testing.T) {
	t.Parallel()

	// A stable execution-session identity that is shared by both accounts, so any
	// difference in the derived key comes ONLY from the account seed.
	sessionMeta := map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "ws-fallback-shared-session"}
	newReq := func() cliproxyexecutor.Request {
		return cliproxyexecutor.Request{
			Model:    "gpt-5-codex",
			Payload:  []byte(`{"input":"hi"}`),
			Metadata: sessionMeta,
		}
	}
	authA := &cliproxyauth.Auth{ID: "acct-ws-fallback-a", Provider: "codex"}
	authB := &cliproxyauth.Auth{ID: "acct-ws-fallback-b", Provider: "codex"}

	keyFor := func(t *testing.T, auth *cliproxyauth.Auth) string {
		t.Helper()
		// Interactions source format carries no client prompt_cache_key, so resolution
		// falls through to the per-account fallback under test.
		body, _, err := applyCodexPromptCacheHeadersWithContext(context.Background(), sdktranslator.FormatInteractions, newReq(), auth, []byte(`{"model":"gpt-5-codex"}`))
		if err != nil {
			t.Fatalf("applyCodexPromptCacheHeadersWithContext error: %v", err)
		}
		return ojson.GetBytes(body, "prompt_cache_key").String()
	}

	keyA := keyFor(t, authA)
	keyB := keyFor(t, authB)
	if keyA == "" || keyB == "" {
		t.Fatalf("fallback prompt_cache_key must be set for a non-empty session: keyA=%q keyB=%q", keyA, keyB)
	}
	if keyA == keyB {
		t.Fatalf("per-account fallback prompt_cache_key must differ between accounts (got identical %q); account-independent derivation cross-links accounts", keyA)
	}

	sessionUUID := helps.ProviderSessionUUID("codex", sessionMeta)
	if sessionUUID == "" {
		t.Fatalf("precondition: ProviderSessionUUID must be non-empty for the shared session metadata")
	}
	wantA := codexIdentityConfuseUUID("acct-ws-fallback-a", "prompt-cache-session", sessionUUID)
	if keyA != wantA {
		t.Fatalf("account A fallback prompt_cache_key = %q, want per-account confusion %q", keyA, wantA)
	}
	wantB := codexIdentityConfuseUUID("acct-ws-fallback-b", "prompt-cache-session", sessionUUID)
	if keyB != wantB {
		t.Fatalf("account B fallback prompt_cache_key = %q, want per-account confusion %q", keyB, wantB)
	}

	// Same account + same session is stable (zero cache loss).
	if keyA2 := keyFor(t, authA); keyA2 != keyA {
		t.Fatalf("same-account same-session fallback prompt_cache_key not stable: first=%q second=%q", keyA, keyA2)
	}
}
