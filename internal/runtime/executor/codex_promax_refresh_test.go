package executor

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// TestCodexExecutorRefresh_PromaxStaysUltrafastEligible: a Pro Max account
// whose top-level plan_type was already folded to "pro" by the quota poller
// must come out of a token refresh with the raw "promax" plan and keep
// Ultrafast eligibility. Uses the real strict-uTLS refresh path against the
// local TLS mock (no network).
func TestCodexExecutorRefresh_PromaxStaysUltrafastEligible(t *testing.T) {
	proxyURL, teardown := startCodexMockOAuthServers(t, makeTestCodexRefreshJWT("promax", "acc-codex-promax"))
	defer teardown()

	executor := NewCodexExecutor(&config.Config{AuthDir: t.TempDir()})
	auth := &cliproxyauth.Auth{
		ID:       "test-codex-refresh-promax",
		Provider: "codex",
		ProxyURL: proxyURL,
		Metadata: map[string]any{
			"type":          "codex",
			"refresh_token": "valid-refresh-token-promax",
			"plan_type":     "pro",
			"id_token":      makeTestCodexRefreshJWT("promax", "acc-codex-promax"),
			"quota_snapshot": map[string]any{
				"usage": map[string]any{"plan_type": "promax"},
			},
		},
		Attributes: map[string]string{"plan_type": "promax"},
	}
	if !auth.CodexUltrafastEligible() {
		t.Fatal("precondition: CodexUltrafastEligible() = false before refresh")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	refreshed, errRefresh := executor.Refresh(ctx, auth)
	if errRefresh != nil {
		t.Fatalf("executor.Refresh error = %v", errRefresh)
	}
	if got := refreshed.Attributes["plan_type"]; got != "promax" {
		t.Fatalf("refreshed.Attributes[plan_type] = %q, want promax", got)
	}
	if got := refreshed.Metadata["plan_type"]; got != "promax" {
		t.Fatalf("refreshed.Metadata[plan_type] = %v, want raw promax", got)
	}
	if !refreshed.CodexUltrafastEligible() {
		t.Fatal("CodexUltrafastEligible() = false after refresh, want true")
	}
}

// TestCodexExecutorRefresh_UnparsableIDTokenKeepsCurrentPlan: a refresh
// response whose id_token cannot be parsed must not demote the account to
// "free" (upstream default). Production never touched plan_type on refresh;
// keeping the current raw plan avoids silently dropping a Pro Max account out
// of Ultrafast and into the free-plan exclusions.
func TestCodexExecutorRefresh_UnparsableIDTokenKeepsCurrentPlan(t *testing.T) {
	proxyURL, teardown := startCodexMockOAuthServers(t, "not-a-jwt")
	defer teardown()

	executor := NewCodexExecutor(&config.Config{AuthDir: t.TempDir()})
	auth := &cliproxyauth.Auth{
		ID:       "test-codex-refresh-bad-idtoken",
		Provider: "codex",
		ProxyURL: proxyURL,
		Metadata: map[string]any{
			"type":          "codex",
			"refresh_token": "valid-refresh-token-bad",
			"plan_type":     "pro",
		},
		Attributes: map[string]string{"plan_type": "promax"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	refreshed, errRefresh := executor.Refresh(ctx, auth)
	if errRefresh != nil {
		t.Fatalf("executor.Refresh error = %v", errRefresh)
	}
	if got := refreshed.Attributes["plan_type"]; got != "promax" {
		t.Fatalf("refreshed.Attributes[plan_type] = %q, want current promax (not free)", got)
	}
}

// TestCodexExecutorRefresh_ClaimlessIDTokenKeepsCurrentPlan (independent review
// scenario a): the refreshed id_token parses but carries no chatgpt_plan_type.
// A Pro Max account must stay "promax" (attribute and persisted metadata), not
// be demoted to upstream's "free" default — free would exclude it from
// free-disallowed selection, image_gen injection and the paid model catalog.
func TestCodexExecutorRefresh_ClaimlessIDTokenKeepsCurrentPlan(t *testing.T) {
	proxyURL, teardown := startCodexMockOAuthServers(t, makeTestCodexRefreshJWT("", "acc-codex-claimless"))
	defer teardown()

	executor := NewCodexExecutor(&config.Config{AuthDir: t.TempDir()})
	auth := &cliproxyauth.Auth{
		ID:       "test-codex-refresh-claimless",
		Provider: "codex",
		ProxyURL: proxyURL,
		Metadata: map[string]any{
			"type":          "codex",
			"refresh_token": "valid-refresh-token-claimless",
			"plan_type":     "pro",
			"quota_snapshot": map[string]any{
				"usage": map[string]any{"plan_type": "promax"},
			},
		},
		Attributes: map[string]string{"plan_type": "promax"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	refreshed, errRefresh := executor.Refresh(ctx, auth)
	if errRefresh != nil {
		t.Fatalf("executor.Refresh error = %v", errRefresh)
	}
	if got := refreshed.Attributes["plan_type"]; got != "promax" {
		t.Fatalf("refreshed.Attributes[plan_type] = %q, want current promax (not free)", got)
	}
	if got := refreshed.Metadata["plan_type"]; got != "promax" {
		t.Fatalf("refreshed.Metadata[plan_type] = %v, want promax (not free)", got)
	}
	if !refreshed.CodexUltrafastEligible() {
		t.Fatal("CodexUltrafastEligible() = false after claimless refresh, want true")
	}
}

// TestCodexExecutorRefresh_UnparsableIDTokenFallsBackToTopLevelPlan
// (independent review scenario b): the refreshed id_token cannot be parsed and
// the account has no plan attribute; the current top-level metadata plan_type
// ("pro") must be kept instead of falling to "free" via td.PlanType (which is
// always the claim or "free").
func TestCodexExecutorRefresh_UnparsableIDTokenFallsBackToTopLevelPlan(t *testing.T) {
	proxyURL, teardown := startCodexMockOAuthServers(t, "not-a-jwt")
	defer teardown()

	executor := NewCodexExecutor(&config.Config{AuthDir: t.TempDir()})
	auth := &cliproxyauth.Auth{
		ID:       "test-codex-refresh-toplevel-fallback",
		Provider: "codex",
		ProxyURL: proxyURL,
		Metadata: map[string]any{
			"type":          "codex",
			"refresh_token": "valid-refresh-token-toplevel",
			"plan_type":     "pro",
		},
		Attributes: map[string]string{},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	refreshed, errRefresh := executor.Refresh(ctx, auth)
	if errRefresh != nil {
		t.Fatalf("executor.Refresh error = %v", errRefresh)
	}
	if got := refreshed.Attributes["plan_type"]; got != "pro" {
		t.Fatalf("refreshed.Attributes[plan_type] = %q, want top-level pro (not free)", got)
	}
	if got := refreshed.Metadata["plan_type"]; got != "pro" {
		t.Fatalf("refreshed.Metadata[plan_type] = %v, want pro (not free)", got)
	}
}
