package management

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps/utlsclient"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func promaxTestIDToken(plan string) string {
	payload, _ := json.Marshal(map[string]any{
		"email": "promax@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acc-promax",
			"chatgpt_plan_type":  plan,
		},
	})
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// reloadCodexAuthFile re-synthesizes the auth from the bytes on disk, which is
// exactly what the file watcher does after every persist.
func reloadCodexAuthFile(t *testing.T, dir, path string) *coreauth.Auth {
	t.Helper()
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read auth file: %v", errRead)
	}
	auths, errSynth := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{
		Config:      &config.Config{AuthDir: dir},
		AuthDir:     dir,
		Now:         time.Now(),
		IDGenerator: synthesizer.NewStableIDGenerator(),
	}, path, data)
	if errSynth != nil || len(auths) != 1 {
		t.Fatalf("SynthesizeAuthFile() = %d auths, err %v; want 1", len(auths), errSynth)
	}
	return auths[0]
}

func diskPlanType(t *testing.T, path string) string {
	t.Helper()
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read auth file: %v", errRead)
	}
	var disk map[string]any
	if errUnmarshal := json.Unmarshal(data, &disk); errUnmarshal != nil {
		t.Fatalf("decode auth file: %v", errUnmarshal)
	}
	plan, _ := disk["plan_type"].(string)
	return plan
}

func ultrafastEligibleViaAccountSettings(t *testing.T, auth *coreauth.Auth) bool {
	t.Helper()
	typed, _ := getAccountSettingsRaw(t, auth)
	return typed.AccountSettings.UltrafastEligible
}

// TestCodexPromaxPlanTypeSurvivesRefreshAndQuotaPoll is the flapping
// regression for the Pro Max (Pro 500) Ultrafast eligibility loss:
//
//	load (top-level folded "pro") -> real token refresh (raw "promax") ->
//	real quota poll (folds "promax" -> "pro") -> watcher reload ->
//	folded "pro" on disk -> watcher reload.
//
// Every stage must keep Attributes["plan_type"] == "promax" and
// ultrafast_eligible == true. Before the fix the synthesizer preferred the
// folded top-level value (upstream 456d4c371), so any reload of a file whose
// top-level plan_type was "pro" made the account ineligible.
func TestCodexPromaxPlanTypeSurvivesRefreshAndQuotaPoll(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	path := filepath.Join(dir, "codex-promax.json")
	initial := map[string]any{
		"type":          "codex",
		"email":         "promax@example.com",
		"proxy_url":     "direct",
		"access_token":  "old-access",
		"refresh_token": "old-refresh",
		"account_id":    "acc-promax",
		"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"last_refresh":  "2026-12-01T00:00:00Z",
		"plan_type":     "pro",
		"id_token":      promaxTestIDToken("promax"),
		"quota_snapshot": map[string]any{
			"usage": map[string]any{"plan_type": "promax"},
		},
	}
	raw, _ := json.Marshal(initial)
	if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
		t.Fatalf("write auth file: %v", errWrite)
	}

	// Stage 0: file load (production shape: top-level folded to "pro").
	loaded := reloadCodexAuthFile(t, dir, path)
	if got := loaded.Attributes["plan_type"]; got != "promax" {
		t.Fatalf("load: Attributes[plan_type] = %q, want promax", got)
	}
	if !ultrafastEligibleViaAccountSettings(t, loaded) {
		t.Fatal("load: ultrafast_eligible = false, want true")
	}

	// Stage 1: real token refresh through the codex executor (no network: the
	// test-only refresh transport seam serves a promax id_token).
	refreshCalls := 0
	t.Cleanup(utlsclient.SetOAuthRefreshTransportForTest(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		refreshCalls++
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
		}
		body, _ := json.Marshal(map[string]any{
			"access_token":  "new-access",
			"refresh_token": "new-refresh",
			"id_token":      promaxTestIDToken("promax"),
			"token_type":    "bearer",
			"expires_in":    3600,
		})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
			Request:    req,
		}, nil
	})))
	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(dir)
	cfg := &config.Config{AuthDir: dir}
	manager := coreauth.NewManager(store, nil, nil)
	manager.RegisterExecutor(executor.NewCodexExecutor(cfg))
	if _, errRegister := manager.Register(context.Background(), loaded); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	if _, errRefresh := manager.ForceRefreshAuth(context.Background(), loaded.ID); errRefresh != nil {
		t.Fatalf("ForceRefreshAuth() error = %v", errRefresh)
	}
	if refreshCalls != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", refreshCalls)
	}
	refreshed, ok := manager.GetByID(loaded.ID)
	if !ok {
		t.Fatal("auth missing after refresh")
	}
	if got := refreshed.Attributes["plan_type"]; got != "promax" {
		t.Fatalf("refresh: Attributes[plan_type] = %q, want promax", got)
	}
	if got := diskPlanType(t, path); got != "promax" {
		t.Fatalf("refresh: disk plan_type = %q, want raw promax", got)
	}
	if got := reloadCodexAuthFile(t, dir, path).Attributes["plan_type"]; got != "promax" {
		t.Fatalf("refresh+reload: Attributes[plan_type] = %q, want promax", got)
	}

	// Stage 2: real quota poller write. The wham/usage payload reports
	// "promax"; inferCodexPlanType folds it to "pro" and persists that as the
	// top-level plan_type (fork display/catalog behavior, unchanged here).
	quotaExec := &quotaSnapshotTestExecutor{
		provider: "codex",
		body:     `{"plan_type":"promax","rate_limit":{"primary_window":{"used_percent":10}}}`,
	}
	manager.RegisterExecutor(quotaExec)
	handler := NewHandlerWithoutConfigFilePath(cfg, manager)
	current, _ := manager.GetByID(loaded.ID)
	if _, errQuota := handler.refreshQuotaSnapshot(context.Background(), current, defaultQuotaSnapshotTestPolicy()); errQuota != nil {
		t.Fatalf("refreshQuotaSnapshot() error = %v", errQuota)
	}
	polled, _ := manager.GetByID(loaded.ID)
	if _, ok := polled.Metadata[quotaSnapshotMetadataKey].(map[string]any); !ok {
		t.Fatal("quota poll: quota_snapshot not written; the poller stage did not run")
	}
	if got := polled.Attributes["plan_type"]; got != "promax" {
		t.Fatalf("quota poll: in-memory Attributes[plan_type] = %q, want promax", got)
	}
	if !ultrafastEligibleViaAccountSettings(t, polled) {
		t.Fatal("quota poll: ultrafast_eligible = false, want true")
	}

	// Stage 3: watcher reload of whatever the poller persisted. (In v8 the
	// codex persist path treats plan_type as a disk-authoritative outer
	// credential key once the file carries refresh_token/last_refresh, so the
	// folded value does not reach disk here; Stage 4 covers the case where it
	// does.)
	assertPromaxReload(t, dir, path, "quota poll+reload")

	// Stage 4: the folded "pro" lands on disk anyway — exactly what production
	// c6c3d3ab1's poller left in every Pro Max file, and what v8's poller writes
	// for a file without refresh_token/last_refresh. The raw claim must still
	// win on the next reload, so eligibility can never flip with the poller.
	var disk map[string]any
	data, _ := os.ReadFile(path)
	if errUnmarshal := json.Unmarshal(data, &disk); errUnmarshal != nil {
		t.Fatalf("decode auth file: %v", errUnmarshal)
	}
	disk["plan_type"] = "pro"
	folded, _ := json.Marshal(disk)
	if errWrite := os.WriteFile(path, folded, 0o600); errWrite != nil {
		t.Fatalf("write folded auth file: %v", errWrite)
	}
	if got := diskPlanType(t, path); got != "pro" {
		t.Fatalf("folded write: disk plan_type = %q, want pro", got)
	}
	assertPromaxReload(t, dir, path, "folded top-level+reload")
}

func assertPromaxReload(t *testing.T, dir, path, stage string) {
	t.Helper()
	reloaded := reloadCodexAuthFile(t, dir, path)
	if got := reloaded.Attributes["plan_type"]; got != "promax" {
		t.Fatalf("%s: Attributes[plan_type] = %q, want promax (flap)", stage, got)
	}
	if !reloaded.CodexUltrafastEligible() {
		t.Fatalf("%s: CodexUltrafastEligible() = false, want true (flap)", stage)
	}
	if !ultrafastEligibleViaAccountSettings(t, reloaded) {
		t.Fatalf("%s: ultrafast_eligible = false, want true (flap)", stage)
	}
}
