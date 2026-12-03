// Package claude provides authentication functionality for Anthropic's Claude API.
// This file implements a custom HTTP transport using utls to bypass TLS fingerprinting.
package claude

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	tls "github.com/refraction-networking/utls"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/http2"
	"golang.org/x/net/proxy"
)

// claudeRefreshHandshakeTimeoutContextKey carries a per-refresh TLS handshake
// timeout (consumed on the OAuth control-plane uTLS dial path). The value is set
// by anthropic_auth.go's refresh single-flight (claudeRefreshHandshakeTimeout).
//
// ④ OAuth 控制面 TLS（lead 裁决=keep-both 加 reader）：保留 fork 版 utls_transport.go 的纯
// transport（HelloChrome_Auto + fail-closed dialer + http2 连接缓存），并把上游的握手时限
// reader 注入到 createConnection —— 读取此 key，若 > 0 就用 context.WithTimeout 包一层
// handshakeCtx 并以 HandshakeContext 限制 TLS 握手。anthropic_auth.go 写入的值不再悬空。
// 注意：fork 并未采用上游 Axios/HelloCustom OAuth transport，因此 utls_transport_test.go 里
// 期望上游 dialTLSContext / claudeOAuth* HelloCustom 画像的用例仍待 ④ 真机抓包决策，本次不动。
type claudeRefreshHandshakeTimeoutContextKey struct{}

// utlsRoundTripper implements http.RoundTripper using utls with Chrome fingerprint
// to bypass Cloudflare's TLS fingerprinting on Anthropic domains.
type utlsRoundTripper struct {
	// mu protects the connections map and pending map
	mu sync.Mutex
	// connections caches HTTP/2 client connections per host
	connections map[string]*http2.ClientConn
	// pending tracks hosts that are currently being connected to (prevents race condition)
	pending map[string]*sync.Cond
	// dialer is used to create network connections, supporting proxies
	dialer proxy.Dialer
}

const anthropicHTTPClientTimeout = 60 * time.Second

// newUtlsRoundTripper creates a new utls-based round tripper with optional proxy support
func newUtlsRoundTripper(cfg *config.SDKConfig) *utlsRoundTripper {
	var dialer proxy.Dialer = proxy.Direct
	if cfg != nil {
		proxyDialer, mode, errBuild := proxyutil.BuildDialer(cfg.ProxyURL)
		if errBuild != nil {
			// Fail-closed on an invalid proxy_url: never silently fall back to a
			// direct dial (which would expose the real server IP under the account
			// identity). Empty proxy is ModeInherit and keeps proxy.Direct.
			log.Errorf("claude utls: egress_blocked reason=invalid_proxy_url proxy=%s: %v", proxyutil.Redact(cfg.ProxyURL), errBuild)
			dialer = proxyutil.BlockingDialer()
		} else if mode != proxyutil.ModeInherit && proxyDialer != nil {
			dialer = proxyDialer
		}
	}

	return &utlsRoundTripper{
		connections: make(map[string]*http2.ClientConn),
		pending:     make(map[string]*sync.Cond),
		dialer:      dialer,
	}
}

func (t *utlsRoundTripper) waitForPendingConnection(ctx context.Context, host string, cond *sync.Cond) (*http2.ClientConn, error) {
	wakeOnCancelDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			t.mu.Lock()
			cond.Broadcast()
			t.mu.Unlock()
		case <-wakeOnCancelDone:
		}
	}()
	defer close(wakeOnCancelDone)

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cond.Wait()
		if h2Conn, ok := t.connections[host]; ok && h2Conn.CanTakeNewRequest() {
			return h2Conn, nil
		}
		if _, stillPending := t.pending[host]; !stillPending {
			return nil, nil
		}
	}
}

// getOrCreateConnection gets an existing connection or creates a new one.
// It uses a per-host locking mechanism to prevent multiple goroutines from
// creating connections to the same host simultaneously.
func (t *utlsRoundTripper) getOrCreateConnection(ctx context.Context, host, addr string) (*http2.ClientConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	t.mu.Lock()

	// Check if connection exists and is usable
	if h2Conn, ok := t.connections[host]; ok && h2Conn.CanTakeNewRequest() {
		t.mu.Unlock()
		return h2Conn, nil
	}

	// Check if another goroutine is already creating a connection
	if cond, ok := t.pending[host]; ok {
		// Wait for the other goroutine to finish
		h2Conn, err := t.waitForPendingConnection(ctx, host, cond)
		if err != nil {
			t.mu.Unlock()
			return nil, err
		}
		if h2Conn != nil {
			t.mu.Unlock()
			return h2Conn, nil
		}
		// Connection still not available, we'll create one
	}

	// Mark this host as pending
	cond := sync.NewCond(&t.mu)
	t.pending[host] = cond
	t.mu.Unlock()

	// Create connection outside the lock
	h2Conn, err := t.createConnection(ctx, host, addr)

	t.mu.Lock()
	defer t.mu.Unlock()

	// Remove pending marker and wake up waiting goroutines
	delete(t.pending, host)
	cond.Broadcast()

	if err != nil {
		return nil, err
	}

	// Store the new connection
	t.connections[host] = h2Conn
	return h2Conn, nil
}

func (t *utlsRoundTripper) dialWithContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	type dialResult struct {
		conn net.Conn
		err  error
	}
	resultCh := make(chan dialResult, 1)
	go func() {
		conn, err := t.dialer.Dial(network, addr)
		resultCh <- dialResult{conn: conn, err: err}
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-resultCh:
		return result.conn, result.err
	}
}

func closeConnectionOnCancel(ctx context.Context, conn net.Conn) func() {
	cancelWatchDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-cancelWatchDone:
		}
	}()
	return func() { close(cancelWatchDone) }
}

// createConnection creates a new HTTP/2 connection with Chrome TLS fingerprint.
// Chrome's TLS fingerprint is closer to Node.js/OpenSSL (which real Claude Code uses)
// than Firefox, reducing the mismatch between TLS layer and HTTP headers.
func (t *utlsRoundTripper) createConnection(ctx context.Context, host, addr string) (*http2.ClientConn, error) {
	conn, err := t.dialWithContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := conn.SetDeadline(time.Time{}); err != nil && !errors.Is(err, net.ErrClosed) {
			log.Debugf("failed to clear utls connection deadline for %s: %v", host, err)
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		if errDeadline := conn.SetDeadline(deadline); errDeadline != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("failed to set connection deadline: %w", errDeadline)
		}
	}
	stopCancelWatcher := closeConnectionOnCancel(ctx, conn)
	defer stopCancelWatcher()

	tlsConfig := &tls.Config{ServerName: host}
	tlsConn := tls.UClient(conn, tlsConfig, tls.HelloChrome_Auto)

	// ④ OAuth 控制面 TLS 握手时限 reader：消费 anthropic_auth.go 的 refresh single-flight
	// 写入的 claudeRefreshHandshakeTimeoutContextKey（上游 reader 逻辑）。只对 TLS 握手加一道
	// 时限；fork 的纯 transport、fail-closed dialer、HelloChrome_Auto ClientHello 画像全部
	// 不变。无该 key 时 handshakeCtx 退回原 ctx，行为与之前一致。
	handshakeCtx := ctx
	if handshakeTimeout, _ := ctx.Value(claudeRefreshHandshakeTimeoutContextKey{}).(time.Duration); handshakeTimeout > 0 {
		var cancelHandshake context.CancelFunc
		handshakeCtx, cancelHandshake = context.WithTimeout(ctx, handshakeTimeout)
		defer cancelHandshake()
	}
	if err := tlsConn.HandshakeContext(handshakeCtx); err != nil {
		conn.Close()
		return nil, err
	}

	tr := &http2.Transport{}
	h2Conn, err := tr.NewClientConn(tlsConn)
	if err != nil {
		tlsConn.Close()
		return nil, err
	}

	return h2Conn, nil
}

// RoundTrip implements http.RoundTripper
func (t *utlsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	host := req.URL.Host
	addr := host
	if !strings.Contains(addr, ":") {
		addr += ":443"
	}

	// Get hostname without port for TLS ServerName
	hostname := req.URL.Hostname()

	h2Conn, err := t.getOrCreateConnection(ctx, hostname, addr)
	if err != nil {
		return nil, err
	}

	resp, err := h2Conn.RoundTrip(req)
	if err != nil {
		// Connection failed, remove it from cache
		t.mu.Lock()
		if cached, ok := t.connections[hostname]; ok && cached == h2Conn {
			delete(t.connections, hostname)
		}
		t.mu.Unlock()
		return nil, err
	}

	return resp, nil
}

// NewAnthropicHttpClient creates the OAuth control-plane HTTP client. Runtime
// Claude requests may use account transport profiles, but OAuth token exchange
// must avoid the legacy uTLS-only HTTP/2 path because a proxy/TLS mismatch can
// leave remote Management Center re-auth stuck after callback submission.
// It accepts optional SDK configuration for proxy settings.
func NewAnthropicHttpClient(cfg *config.SDKConfig) *http.Client {
	proxyURL := ""
	if cfg != nil {
		proxyURL = strings.TrimSpace(cfg.ProxyURL)
	}
	transport, mode, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
	if errBuild != nil || mode == proxyutil.ModeInvalid {
		// Fail-closed: a present-but-invalid proxy_url must NOT fall back to the
		// default (direct) transport, which would expose the real server IP under
		// the account's OAuth identity. Return a client whose transport always
		// errors before any dial. Empty (ModeInherit) and explicit direct
		// (ModeDirect) keep the normal path below.
		log.Errorf("claude oauth: egress_blocked reason=invalid_proxy_url proxy=%s: %v", proxyutil.Redact(proxyURL), errBuild)
		return &http.Client{Transport: proxyutil.BlockingRoundTripper()}
	}
	if transport == nil {
		if mode == proxyutil.ModeDirect {
			transport = proxyutil.NewDirectTransport()
		} else if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok && defaultTransport != nil {
			transport = defaultTransport.Clone()
		} else {
			transport = &http.Transport{}
		}
	}
	transport.TLSHandshakeTimeout = 15 * time.Second
	transport.ResponseHeaderTimeout = 45 * time.Second
	transport.ExpectContinueTimeout = 1 * time.Second
	transport.ForceAttemptHTTP2 = true

	// native Claude Code 2.1.220 OAuth plain client: no blanket http.Client.Timeout.
	// The granular transport timeouts set above (TLSHandshakeTimeout 15s,
	// ResponseHeaderTimeout 45s) plus the caller's context deadline bound the
	// request, keeping the control-plane profile internally consistent.
	return &http.Client{
		Transport: transport,
	}
}
