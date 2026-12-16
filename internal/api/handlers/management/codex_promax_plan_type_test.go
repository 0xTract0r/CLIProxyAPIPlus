package management

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// promaxAuthFileFixture is the real production shape of a Pro Max auth file:
// top-level plan_type already folded to "pro" by the quota poller, raw
// "promax" in the id_token claim and quota_snapshot.usage.
func promaxAuthFileFixture() map[string]any {
	return map[string]any{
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
}

func writeAuthFileJSON(t *testing.T, path string, content map[string]any) {
	t.Helper()
	raw, errMarshal := json.Marshal(content)
	if errMarshal != nil {
		t.Fatalf("marshal auth file: %v", errMarshal)
	}
	if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
		t.Fatalf("write auth file: %v", errWrite)
	}
}

// promaxStageAuth builds the in-memory Auth for a stage directly from the
// file's metadata with the correct raw attribute, NOT through the
// synthesizer. That keeps every stage's detection power independent of the
// load stage: on a build whose synthesizer is broken the load subtest fails
// on its own while the refresh / quota-poll stages still exercise their own
// code.
func promaxStageAuth(path string, metadata map[string]any) *coreauth.Auth {
	name := filepath.Base(path)
	return &coreauth.Auth{
		ID:       name,
		FileName: name,
		Provider: "codex",
		Status:   coreauth.StatusActive,
		ProxyURL: "direct",
		Attributes: map[string]string{
			coreauth.AttributePath:   path,
			coreauth.AttributeSource: path,
			"plan_type":              "promax",
		},
		Metadata: metadata,
	}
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

func assertPromaxAuth(t *testing.T, auth *coreauth.Auth, stage string) {
	t.Helper()
	if got := auth.Attributes["plan_type"]; got != "promax" {
		t.Fatalf("%s: Attributes[plan_type] = %q, want promax (flap)", stage, got)
	}
	if !auth.CodexUltrafastEligible() {
		t.Fatalf("%s: CodexUltrafastEligible() = false, want true (flap)", stage)
	}
	if !ultrafastEligibleViaAccountSettings(t, auth) {
		t.Fatalf("%s: ultrafast_eligible = false, want true (flap)", stage)
	}
}

func assertPromaxReload(t *testing.T, dir, path, stage string) {
	t.Helper()
	assertPromaxAuth(t, reloadCodexAuthFile(t, dir, path), stage)
}

// TestCodexPromaxPlanTypeSurvivesRefreshAndQuotaPoll is the flapping
// regression for the Pro Max (Pro 500) Ultrafast eligibility loss. Each stage
// is an independent subtest with its own fixture and an explicitly built Auth
// (promaxStageAuth), so a regression in one stage is reported by that stage
// even when another stage is broken too:
//
//	load            folded top-level "pro" file -> synthesizer -> must read promax
//	refresh         real executor token refresh (promax claim) -> memory/disk/reload
//	quota-poll      real quota poller (folds promax -> pro) -> memory + reload
//	folded-reload   folded "pro" on disk (production c6c3d3ab1 shape) -> reload
//
// Before the fix the synthesizer preferred the folded top-level value
// (upstream 456d4c371), so any reload of a file whose top-level plan_type was
// "pro" made the account ineligible. The refresh/quota-poll stages also run a
// reload, so on such a build they fail at their reload step; their in-memory
// assertions (written by the stage's own code) are checked first.
func TestCodexPromaxPlanTypeSurvivesRefreshAndQuotaPoll(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("load", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "codex-promax.json")
		writeAuthFileJSON(t, path, promaxAuthFileFixture())
		assertPromaxReload(t, dir, path, "load")
	})

	t.Run("refresh", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "codex-promax.json")
		fixture := promaxAuthFileFixture()
		writeAuthFileJSON(t, path, fixture)

		// Real token refresh through the codex executor (no network: the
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
		auth := promaxStageAuth(path, fixture)
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}
		if _, errRefresh := manager.ForceRefreshAuth(context.Background(), auth.ID); errRefresh != nil {
			t.Fatalf("ForceRefreshAuth() error = %v", errRefresh)
		}
		if refreshCalls != 1 {
			t.Fatalf("token endpoint calls = %d, want 1", refreshCalls)
		}
		refreshed, ok := manager.GetByID(auth.ID)
		if !ok {
			t.Fatal("auth missing after refresh")
		}
		assertPromaxAuth(t, refreshed, "refresh (memory)")
		if got := diskPlanType(t, path); got != "promax" {
			t.Fatalf("refresh: disk plan_type = %q, want raw promax", got)
		}
		assertPromaxReload(t, dir, path, "refresh+reload")
	})

	t.Run("quota-poll", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "codex-promax.json")
		fixture := promaxAuthFileFixture()
		writeAuthFileJSON(t, path, fixture)

		// Real quota poller write. The wham/usage payload reports "promax";
		// inferCodexPlanType folds it to "pro" for the top-level plan_type
		// (fork display/catalog behavior, unchanged by this fix).
		store := sdkAuth.NewFileTokenStore()
		store.SetBaseDir(dir)
		cfg := &config.Config{AuthDir: dir}
		manager := coreauth.NewManager(store, nil, nil)
		manager.RegisterExecutor(&quotaSnapshotTestExecutor{
			provider: "codex",
			body:     `{"plan_type":"promax","rate_limit":{"primary_window":{"used_percent":10}}}`,
		})
		auth := promaxStageAuth(path, fixture)
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}
		handler := NewHandlerWithoutConfigFilePath(cfg, manager)
		current, _ := manager.GetByID(auth.ID)
		if _, errQuota := handler.refreshQuotaSnapshot(context.Background(), current, defaultQuotaSnapshotTestPolicy()); errQuota != nil {
			t.Fatalf("refreshQuotaSnapshot() error = %v", errQuota)
		}
		polled, _ := manager.GetByID(auth.ID)
		if _, ok := polled.Metadata[quotaSnapshotMetadataKey].(map[string]any); !ok {
			t.Fatal("quota poll: quota_snapshot not written; the poller stage did not run")
		}
		assertPromaxAuth(t, polled, "quota poll (memory)")
		// In v8 the codex persist path treats plan_type as a disk-authoritative
		// outer credential key once the file carries refresh_token /
		// last_refresh, so whatever is on disk now (folded or not) must reload
		// as promax; folded-reload covers the folded value explicitly.
		assertPromaxReload(t, dir, path, "quota poll+reload")
	})

	t.Run("folded-reload", func(t *testing.T) {
		// The folded "pro" on disk is what production c6c3d3ab1's poller left
		// in every Pro Max file, and what v8's poller writes for a file without
		// refresh_token/last_refresh. The raw claim must still win on reload so
		// eligibility can never flip with the poller.
		dir := t.TempDir()
		path := filepath.Join(dir, "codex-promax.json")
		fixture := promaxAuthFileFixture()
		fixture["last_refresh"] = time.Now().UTC().Format(time.RFC3339)
		fixture["refresh_token"] = "new-refresh"
		writeAuthFileJSON(t, path, fixture)
		if got := diskPlanType(t, path); got != "pro" {
			t.Fatalf("folded write: disk plan_type = %q, want pro", got)
		}
		assertPromaxReload(t, dir, path, "folded top-level+reload")
	})
}

// TestPatchAuthFileFields_PlanTypePatchKeepsClaimAttribute pins the management
// PATCH semantics (production c6c3d3ab1 parity): while the stored id_token
// carries a chatgpt_plan_type claim, an operator PATCH of top-level plan_type
// only changes Metadata; Attributes["plan_type"] keeps the raw claim, so a
// display-level edit can neither grant nor revoke Ultrafast eligibility.
// Without a usable claim the PATCHed value still becomes the attribute
// (upstream 456d4c371 behavior).
func TestPatchAuthFileFields_PlanTypePatchKeepsClaimAttribute(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name         string
		idToken      string
		initialAttr  string
		patchPlan    string
		wantAttr     string
		wantEligible bool
	}{
		{name: "claim promax, patch plus", idToken: promaxTestIDToken("promax"), initialAttr: "promax", patchPlan: "plus", wantAttr: "promax", wantEligible: true},
		{name: "claim pro, patch promax", idToken: promaxTestIDToken("pro"), initialAttr: "pro", patchPlan: "promax", wantAttr: "pro", wantEligible: false},
		{name: "no token, patch plus", idToken: "", initialAttr: "pro", patchPlan: "plus", wantAttr: "plus", wantEligible: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			authDir := t.TempDir()
			fileName := "codex-plan-patch.json"
			filePath := filepath.Join(authDir, fileName)
			metadata := map[string]any{"type": "codex", "plan_type": "pro"}
			if tt.idToken != "" {
				metadata["id_token"] = tt.idToken
			}
			writeAuthFileJSON(t, filePath, metadata)

			manager := coreauth.NewManager(nil, nil, nil)
			record := &coreauth.Auth{
				ID:         fileName,
				FileName:   fileName,
				Provider:   "codex",
				Attributes: map[string]string{"path": filePath, "plan_type": tt.initialAttr},
				Metadata:   metadata,
			}
			if _, errRegister := manager.Register(context.Background(), record); errRegister != nil {
				t.Fatalf("Register() error = %v", errRegister)
			}
			handler := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

			body := fmt.Sprintf(`{"name":%q,"plan_type":%q}`, fileName, tt.patchPlan)
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			req := httptest.NewRequest(http.MethodPatch, "/v0/management/auth-files/fields", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			ctx.Request = req
			handler.PatchAuthFileFields(ctx)
			if rec.Code != http.StatusOK {
				t.Fatalf("PatchAuthFileFields status = %d, body = %s", rec.Code, rec.Body.String())
			}

			auth, ok := manager.GetByID(fileName)
			if !ok || auth == nil {
				t.Fatal("auth not found after patch")
			}
			if got, _ := auth.Metadata["plan_type"].(string); got != tt.patchPlan {
				t.Fatalf("Metadata[plan_type] = %q, want patched %q", got, tt.patchPlan)
			}
			if got := auth.Attributes["plan_type"]; got != tt.wantAttr {
				t.Fatalf("Attributes[plan_type] = %q, want %q", got, tt.wantAttr)
			}
			if got := auth.CodexUltrafastEligible(); got != tt.wantEligible {
				t.Fatalf("CodexUltrafastEligible() = %v, want %v", got, tt.wantEligible)
			}
		})
	}
}
