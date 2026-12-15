package codex

import (
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
)

func makePlanTypeTestJWT(plan string) string {
	authInfo := map[string]any{"chatgpt_account_id": "acc-plan"}
	if plan != "" {
		authInfo["chatgpt_plan_type"] = plan
	}
	payload, _ := json.Marshal(map[string]any{
		"email":                       "user@example.com",
		"https://api.openai.com/auth": authInfo,
	})
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + "."
}

// TestResolveAuthPlanType pins the fork precedence: the raw id_token claim
// beats the folded top-level plan_type the quota poller writes (promax -> pro),
// while upstream's fallbacks still apply when no usable claim exists.
func TestResolveAuthPlanType(t *testing.T) {
	tests := []struct {
		name     string
		metadata map[string]any
		want     string
	}{
		{"promax claim beats folded top-level pro", map[string]any{"plan_type": "pro", "id_token": makePlanTypeTestJWT("promax")}, "promax"},
		{"claim beats differing top-level", map[string]any{"plan_type": "pro", "id_token": makePlanTypeTestJWT("team")}, "team"},
		{"top-level only", map[string]any{"plan_type": "pro"}, "pro"},
		{"top-level fills a token without plan claim", map[string]any{"plan_type": "plus", "id_token": makePlanTypeTestJWT("")}, "plus"},
		{"token without plan claim defaults to free", map[string]any{"id_token": makePlanTypeTestJWT("")}, DefaultPlanType},
		{"unparsable token falls back to top-level", map[string]any{"plan_type": "pro", "id_token": "not-a-jwt"}, "pro"},
		{"unparsable token alone yields no plan", map[string]any{"id_token": "not-a-jwt"}, ""},
		{"no signals", map[string]any{"type": "codex"}, ""},
		{"nil metadata", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResolveAuthPlanType(tt.metadata); got != tt.want {
				t.Fatalf("ResolveAuthPlanType() = %q, want %q", got, tt.want)
			}
		})
	}
}
