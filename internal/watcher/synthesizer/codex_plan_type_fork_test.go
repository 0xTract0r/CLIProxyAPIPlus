package synthesizer

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// codexPlanFileFixture mirrors the shape of a real production Codex auth file:
// the top-level plan_type is the folded value the quota poller writes
// (registry.NormalizeCodexSubscriptionPlan: promax -> pro), while the id_token
// claim and quota_snapshot.usage keep the raw subscription.
func codexPlanFileFixture(rawPlan, topLevelPlan string) map[string]any {
	return map[string]any{
		"type":          "codex",
		"email":         "user@example.com",
		"proxy_url":     "direct",
		"access_token":  "access",
		"refresh_token": "refresh",
		"account_id":    "acc-123",
		"expired":       "2099-01-01T00:00:00Z",
		"last_refresh":  "2026-12-01T00:00:00Z",
		"plan_type":     topLevelPlan,
		"id_token":      makeTestCodexJWT(rawPlan),
		"quota_snapshot": map[string]any{
			"usage": map[string]any{"plan_type": rawPlan},
		},
	}
}

// TestSynthesizeCodexPlanTypeFile_PromaxUltrafastEligible drives the real
// file -> synthesizer -> Auth -> CodexUltrafastEligible chain. Upstream
// 456d4c371 made the synthesizer prefer the folded top-level plan_type, so a
// Pro Max account surfaced as "pro" and lost Ultrafast eligibility
// (production c6c3d3ab1 returned ultrafast_eligible=true for the same file).
func TestSynthesizeCodexPlanTypeFile_PromaxUltrafastEligible(t *testing.T) {
	tests := []struct {
		name         string
		rawPlan      string
		topLevelPlan string
		wantAttr     string
		wantEligible bool
	}{
		{name: "promax folded to pro at top level", rawPlan: "promax", topLevelPlan: "pro", wantAttr: "promax", wantEligible: true},
		{name: "plain pro", rawPlan: "pro", topLevelPlan: "pro", wantAttr: "pro", wantEligible: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "codex-"+tt.rawPlan+".json")
			data, errMarshal := json.Marshal(codexPlanFileFixture(tt.rawPlan, tt.topLevelPlan))
			if errMarshal != nil {
				t.Fatalf("marshal fixture: %v", errMarshal)
			}
			if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
				t.Fatalf("write fixture: %v", errWrite)
			}
			// Use the directory synthesizer (the watcher's full-scan path) so the
			// bytes really come from disk.
			auths, errSynth := NewFileSynthesizer().Synthesize(&SynthesisContext{
				Config:      &config.Config{},
				AuthDir:     dir,
				Now:         time.Now(),
				IDGenerator: NewStableIDGenerator(),
			})
			if errSynth != nil || len(auths) != 1 {
				t.Fatalf("Synthesize() = %d auths, err %v; want 1", len(auths), errSynth)
			}
			auth := auths[0]
			if got := auth.Attributes["plan_type"]; got != tt.wantAttr {
				t.Fatalf("Attributes[plan_type] = %q, want raw %q", got, tt.wantAttr)
			}
			if got, _ := auth.Metadata["plan_type"].(string); got != tt.topLevelPlan {
				t.Fatalf("top-level Metadata[plan_type] = %q, want untouched %q", got, tt.topLevelPlan)
			}
			if got := auth.CodexUltrafastEligible(); got != tt.wantEligible {
				t.Fatalf("CodexUltrafastEligible() = %v, want %v", got, tt.wantEligible)
			}
		})
	}
}

// TestSynthesizeCodexPlanType_UnparsableTokenDoesNotDefaultFree pins the
// production behavior for a file whose id_token cannot be parsed and which has
// no top-level plan_type: no plan attribute is set (upstream defaulted to
// "free", which excludes the account from free-disallowed selection and
// image_gen injection). A parsable token without a plan claim still defaults to
// "free" (covered by TestSynthesizeAuthFile_CodexPlanType).
func TestSynthesizeCodexPlanType_UnparsableTokenDoesNotDefaultFree(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "codex-bad-token.json")
	data := []byte(`{"type":"codex","email":"user@example.com","id_token":"not-a-jwt"}`)
	if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
		t.Fatalf("write fixture: %v", errWrite)
	}
	auths, errSynth := SynthesizeAuthFile(&SynthesisContext{
		Config:      &config.Config{},
		AuthDir:     dir,
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	}, path, data)
	if errSynth != nil || len(auths) != 1 {
		t.Fatalf("SynthesizeAuthFile() = %d auths, err %v; want 1", len(auths), errSynth)
	}
	if got, exists := auths[0].Attributes["plan_type"]; exists {
		t.Fatalf("Attributes[plan_type] = %q, want unset for an unparsable id_token", got)
	}
}
