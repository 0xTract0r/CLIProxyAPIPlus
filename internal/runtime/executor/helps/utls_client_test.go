// ④ fork uTLS 反关联测试覆盖的回收点。
//
// 上游 (85225381d) 的 uTLS transport 设计被 fork 的 claude-cli / codex-rs uTLS
// ClientHello 复刻方案替换，相关叶子逻辑已抽到
// internal/runtime/executor/helps/utlsclient；JA3 / fingerprint / fail-closed /
// no-downgrade / ALPN / ClientHello padding/order 的 fork 反关联断言随之迁到该包的
// *_test.go（utls_clienthello_test.go、utls_codex_clienthello_test.go、
// utls_clienthello_padding_test.go、utls_retry_no_downgrade_test.go、
// oauth_refresh_utls_client_test.go、claude_header_order_test.go、
// proxy_egress_failclose_test.go 等）。
//
// 合并时下列上游独有测试仍引用 fork 已不存在的 anthropicRoundTripper /
// newClaudeCodeRoundTripper* / newClaudeCodeTLSConfig / fallbackRoundTripper /
// pooledClaudeCodeTransport（上游 OAuth / anthropic transport 画像），测的是 fork
// 已替换掉的上游代码，故一并删除：
//   - utls_client_alpn_test.go
//   - utls_client_handshake_timeout_test.go
//   - utls_client_resumption_test.go
//   - utls_proxy_pool_test.go
//   - transport_decorator_test.go
//   - proxy_pool_generation_test.go
//
// 本文件恢复 fork 版 utls_client_test.go：helps.NewUtlsHTTPClient 的 context
// RoundTripper 覆盖未随 uTLS 叶子迁到 utlsclient，因为该 serving 客户端带账号 egress
// guard 仍留在 helps；它同时提供 proxy_egress_failclose_test.go 依赖的
// utlsClientRoundTripFunc 类型。
//
// ④ 若后续真机抓包决定采上游 OAuth transport 画像，这些上游测试需恢复。
package helps

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type utlsClientRoundTripFunc func(*http.Request) (*http.Response, error)

func (f utlsClientRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestNewUtlsHTTPClientUsesContextRoundTripperForProtectedHost(t *testing.T) {
	t.Parallel()

	called := false
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", utlsClientRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		called = true
		if req.URL.Hostname() != "chatgpt.com" {
			t.Fatalf("hostname = %q, want chatgpt.com", req.URL.Hostname())
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("{}")),
			Request:    req,
		}, nil
	}))

	client := NewUtlsHTTPClient(ctx, nil, nil, 0)
	resp, err := client.Get("https://chatgpt.com/backend-api/codex/responses")
	if err != nil {
		t.Fatalf("client.Get returned error: %v", err)
	}
	if errClose := resp.Body.Close(); errClose != nil {
		t.Fatalf("response body close returned error: %v", errClose)
	}
	if !called {
		t.Fatal("expected context RoundTripper to handle protected host request")
	}
}
