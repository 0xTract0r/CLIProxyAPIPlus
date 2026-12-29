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

// TestRefreshedPlanType pins the refresh-path precedence: the new token's claim
// wins, otherwise the account keeps its current plan (attribute, then top-level
// metadata) and only an account with no known plan falls to "free". Unlike the
// cold-load resolver, a parsable token without a plan claim must NOT demote a
// known plan to "free".
func TestRefreshedPlanType(t *testing.T) {
	tests := []struct {
		name      string
		idToken   string
		attribute string
		metadata  map[string]any
		want      string
	}{
		{"new claim wins over current", makePlanTypeTestJWT("promax"), "pro", map[string]any{"plan_type": "pro"}, "promax"},
		{"new claim can change the plan", makePlanTypeTestJWT("team"), "promax", nil, "team"},
		{"parsable token without claim keeps current attribute", makePlanTypeTestJWT(""), "promax", map[string]any{"plan_type": "pro"}, "promax"},
		{"unparsable token keeps current attribute", "not-a-jwt", "promax", nil, "promax"},
		{"no attribute falls back to top-level metadata", "not-a-jwt", "", map[string]any{"plan_type": "pro"}, "pro"},
		{"parsable token without claim, no attribute, top-level metadata", makePlanTypeTestJWT(""), "", map[string]any{"plan_type": "plus"}, "plus"},
		{"unknown placeholder is not a known plan", makePlanTypeTestJWT(""), "unknown", map[string]any{"plan_type": "unknown"}, DefaultPlanType},
		{"no known plan at all defaults to free", makePlanTypeTestJWT(""), "", nil, DefaultPlanType},
		{"empty token and nothing known defaults to free", "", " ", map[string]any{}, DefaultPlanType},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RefreshedPlanType(tt.idToken, tt.attribute, tt.metadata); got != tt.want {
				t.Fatalf("RefreshedPlanType() = %q, want %q", got, tt.want)
			}
		})
	}
}
