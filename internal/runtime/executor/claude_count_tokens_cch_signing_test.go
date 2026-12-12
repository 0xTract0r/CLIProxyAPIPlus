package executor

import (
	"regexp"
	"testing"
)

// cchBillingPattern 抽取 billing-header 里的 5 位 cch 占位。
var cchBillingPattern = regexp.MustCompile(`(x-anthropic-billing-header:[^"]*?\bcch=)([0-9a-f]{5})(;)`)

func cchFromBody(t *testing.T, body []byte) string {
	t.Helper()
	match := cchBillingPattern.FindSubmatch(body)
	if match == nil {
		t.Fatalf("expected billing header with cch in body: %s", string(body))
	}
	return string(match[2])
}

// Archived: the three former count_tokens CCH-signing cases
// (TestClaudeExecutorCountTokens_OAuthSignsCCHWithXXHash64 / SameBodyYieldsSameCCHAsMessages /
// NonOAuthKeepsSha256) asserted that count_tokens issues an UPSTREAM request against a custom
// (non-anthropic) base_url and backfills cch. v8 deliberately changed this: only Anthropic's
// first-party origin runs upstream count_tokens; every custom/third-party base keeps LOCAL
// estimation and sends nothing upstream (shouldUseClaudeUpstreamTokenCount; commit 3e70208d4
// "keep custom token counts local"). Those cases' premise (upstream count_tokens on a custom
// base) no longer exists, so they were archived. The deliberate current behavior is guarded by
// TestShouldUseClaudeUpstreamTokenCount and TestResponsesMidSessionSystemItemLocalCountTokensKeepsTopLevel,
// and the OAuth/anthropic-base cch algorithm itself by claude_signing_test.go. The shared
// cchBillingPattern / cchFromBody helpers are retained here because claude_executor_realpath_*_test.go
// still use them.
