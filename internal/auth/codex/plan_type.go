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
// on every file reload and dropped Auth.CodexUltrafastEligible /
// CodexSubscriptionTier, which are documented to read the unfolded claim.
// Production (c6c3d3ab1) only ever filled the attribute from the claim.
//
// An empty or unparsable id_token is treated as "no token" (falls back to the
// top-level value, else ""), matching production rather than defaulting to
// "free": a free classification excludes the account from free-disallowed
// selection and from image_gen tool injection.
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
