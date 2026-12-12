package claude

// ④ 若后续真机抓包决定 OAuth 控制面采用上游 Axios 画像，这些上游 transport 测试需恢复。
//
// fork 并未采用上游 Axios/HelloCustom 的 OAuth 控制面 transport（claudeOAuthTLSClientHelloSpec /
// newClaudeOAuthTLSConfig / 每代理 sessionCache / claudeOAuthRequestHeaderOrder 等符号在 fork 中
// 不存在）。fork 的 utls_transport.go 用的是纯 HelloChrome_Auto + fail-closed dialer + http2 连接缓存，
// 并把 CYCLE 的握手时限 reader 注入到 createConnection。所以上游那套断言 Axios 画像的 OAuth transport
// 用例在本 fork 里是在测“被替换掉的上游代码”，本次按 ④ 裁决移除；只保留并适配对应 CYCLE 握手时限
// reader 的 TestUtlsRoundTripperBoundsTLSHandshake。

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

type claudeTestDialer struct {
	conn net.Conn
}

func (d claudeTestDialer) Dial(_, _ string) (net.Conn, error) {
	return d.conn, nil
}

// TestUtlsRoundTripperBoundsTLSHandshake 断言 fork 的握手时限 reader：当 refresh single-flight 把
// claudeRefreshHandshakeTimeoutContextKey 写入 ctx 时，createConnection 必须用它给 TLS 握手加一道
// 时限，使面对一个静默对端（net.Pipe，永不读取 ClientHello）的握手快速失败而不是永久挂起。
func TestUtlsRoundTripperBoundsTLSHandshake(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer func() {
		if errClose := serverConn.Close(); errClose != nil {
			t.Errorf("server connection close returned error: %v", errClose)
		}
	}()

	transport := &utlsRoundTripper{dialer: claudeTestDialer{conn: clientConn}}
	ctx := context.WithValue(context.Background(), claudeRefreshHandshakeTimeoutContextKey{}, 20*time.Millisecond)
	startedAt := time.Now()
	_, err := transport.createConnection(ctx, "example.com", "example.com:443")
	if err == nil {
		t.Fatal("expected TLS handshake timeout")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("error = %v, want timeout error", err)
	}
	if elapsed := time.Since(startedAt); elapsed > time.Second {
		t.Fatalf("TLS handshake took %s, want less than one second", elapsed)
	}
}
