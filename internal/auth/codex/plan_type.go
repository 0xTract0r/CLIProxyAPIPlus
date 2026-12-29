package codex

import "strings"

// ResolveAuthPlanType returns the value a Codex auth's Attributes["plan_type"]
// should hold for the given persisted credential metadata, or "" when no usable
// signal exists (caller leaves/clears the attribute).
//
// Precedence (fork(anticorr/Ultrafast)):
//  1. raw id_token `chatgpt_plan_type` claim (e.g. "promax");
//  2. top-level `plan_type`;
//  3. "free" only when the id_token parsed but carries no plan claim
//     (upstream 59baf7314 default).
//
// The raw claim must win: the fork quota poller rewrites the top-level
// `plan_type` with the folded plan (registry.NormalizeCodexSubscriptionPlan maps
// "promax" -> "pro") for display/model-catalog use, so upstream 456d4c371's
// "metadata first" order made a Pro Max (Pro 500) account read as plain "pro"
// on every file reload, which dropped Auth.CodexUltrafastEligible to false.
// Production (c6c3d3ab1) only ever filled the attribute from the claim.
//
// Side effect on Auth.CodexSubscriptionTier (intended, production parity): with
// the folded "pro" a Pro Max account resolved to CodexPro; with the raw
// "promax" it resolves to CodexTierUnknown (codexPlanTypeValues only maps
// pro/plus). The Codex base scheduling weight is always 0, so this only changes
// the adaptive log tier label and the management subscription_tier view.
//
// An empty or unparsable id_token is treated as "no token" (falls back to the
// top-level value, else ""), matching production rather than defaulting to
// "free": a free classification excludes the account from free-disallowed
// selection and from image_gen tool injection.
//
// This is the cold-load / persisted-file resolver (synthesizer, management
// PATCH). The token-refresh path must use RefreshedPlanType instead: there the
// account already has a known plan, and upstream's "free" default must not
// demote it.
func ResolveAuthPlanType(metadata map[string]any) string {
	tokenParsed := false
	if raw, ok := metadata["id_token"].(string); ok && strings.TrimSpace(raw) != "" {
		if claims, errParse := ParseJWTToken(strings.TrimSpace(raw)); errParse == nil && claims != nil {
			tokenParsed = true
			if pt := strings.TrimSpace(claims.CodexAuthInfo.ChatgptPlanType); pt != "" {
				return pt
			}
		}
	}
	if raw, ok := metadata["plan_type"].(string); ok && strings.TrimSpace(raw) != "" {
		return strings.TrimSpace(raw)
	}
	if tokenParsed {
		return DefaultPlanType
	}
	return ""
}

// IDTokenPlanClaim returns the raw `chatgpt_plan_type` claim of idToken, or ""
// when the token is empty, unparsable, or carries no plan claim.
func IDTokenPlanClaim(idToken string) string {
	idToken = strings.TrimSpace(idToken)
	if idToken == "" {
		return ""
	}
	claims, errParse := ParseJWTToken(idToken)
	if errParse != nil || claims == nil {
		return ""
	}
	return strings.TrimSpace(claims.CodexAuthInfo.ChatgptPlanType)
}

// RefreshedPlanType returns the plan to record after a token refresh.
//
// fork(Ultrafast): the refreshed id_token claim wins. When the new token has no
// plan claim — whether it parsed or not — the account keeps its current plan:
// first the current Attributes["plan_type"] (the raw claim from the last load),
// then the current top-level Metadata plan_type, and only when both are empty
// the upstream "free" default. Production (c6c3d3ab1) never rewrote plan_type
// on refresh; demoting a known plan to "free" would exclude the account from
// free-disallowed selection, image_gen injection and the paid model catalog.
//
// The literal placeholder "unknown" counts as "no plan", so upstream
// 59baf7314's contract (TestCodexExecutorRefresh_MissingPlanTypeDefaultsToFree:
// an account whose plan was "unknown" becomes "free" when the refreshed token
// has no plan claim) still holds.
func RefreshedPlanType(refreshedIDToken, currentAttribute string, currentMetadata map[string]any) string {
	if claim := IDTokenPlanClaim(refreshedIDToken); claim != "" {
		return claim
	}
	if current := knownCurrentPlan(currentAttribute); current != "" {
		return current
	}
	if raw, ok := currentMetadata["plan_type"].(string); ok {
		if current := knownCurrentPlan(raw); current != "" {
			return current
		}
	}
	return DefaultPlanType
}

func knownCurrentPlan(value string) string {
	value = strings.TrimSpace(value)
	if strings.EqualFold(value, "unknown") {
		return ""
	}
	return value
}
