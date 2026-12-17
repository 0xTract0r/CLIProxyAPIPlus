package helps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

// errAccountProxyURLMissing is returned by the blocking transport installed for
// accounts that have no resolved proxy_url. It is surfaced verbatim to the caller
// so that the egress failure reason is unambiguous in logs and error responses.
var errAccountProxyURLMissing = errors.New("account proxy_url missing: refusing direct egress to prevent IP exposure")

// blockingRoundTripper is an http.RoundTripper that never performs any network
// I/O. It is installed for account-scoped HTTP clients whose effective proxy_url
// resolved to empty. Returning an error before any dial guarantees the real
// client IP is never exposed to the upstream provider via an accidental direct
// connection. It deliberately has no fallback path.
type blockingRoundTripper struct{}

// RoundTrip always fails without opening a connection.
func (blockingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errAccountProxyURLMissing
}

// accountProxyBlockReason reports why an account-scoped proxy setting must be
// refused for direct egress, or "" when it is safe to use. An empty setting
// returns "empty_proxy_url"; a present-but-malformed/unsupported setting
// (proxyutil.ModeInvalid) returns "invalid_proxy_url". The explicit
// "direct"/"none" sentinels and any valid proxy URL return "" (allowed):
// choosing direct egress explicitly is an operator decision, and a valid URL
// routes through that proxy.
func accountProxyBlockReason(proxyURL string) string {
	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" {
		return "empty_proxy_url"
	}
	setting, err := proxyutil.Parse(trimmed)
	if err != nil || setting.Mode == proxyutil.ModeInvalid {
		return "invalid_proxy_url"
	}
	return ""
}

// maskEgressAuthID returns a log-safe, partially masked account identifier so
// egress-blocked logs can be correlated per account without printing the full
// auth ID (which may embed an email or file path). It never includes the proxy
// URL or any credential material.
func maskEgressAuthID(authID string) string {
	trimmed := strings.TrimSpace(authID)
	if trimmed == "" {
		return "<unknown>"
	}
	if len(trimmed) <= 8 {
		return trimmed[:1] + "***"
	}
	return trimmed[:4] + "***" + trimmed[len(trimmed)-2:]
}

// logEgressBlocked emits a redacted structured warning that account egress was
// blocked. It deliberately logs only the reason, a masked auth ID and an
// optional site; it NEVER logs the proxy URL or credentials.
func logEgressBlocked(reason, authID, site string) {
	fields := log.Fields{
		"event":   "egress_blocked",
		"reason":  reason,
		"auth_id": maskEgressAuthID(authID),
	}
	if strings.TrimSpace(site) != "" {
		fields["site"] = site
	}
	log.WithFields(fields).Warn("blocking account egress: refusing direct connection to prevent IP exposure")
}

// hasContextRoundTripper reports whether the context carries an explicitly injected
// RoundTripper. Such a transport is a deliberate caller-controlled egress decision,
// so it is not treated as the accidental "no proxy at all" direct path.
func hasContextRoundTripper(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	rt, ok := ctx.Value("cliproxy.roundtripper").(http.RoundTripper)
	return ok && rt != nil
}

// httpClientCache caches HTTP clients by derived transport key to enable connection reuse.
var (
	httpClientCache      = make(map[string]*http.Client)
	httpClientCacheMutex sync.RWMutex
)

// proxyPoolClientCacheKey derives the httpClientCache key for the pooled explicit-proxy
// path. It folds the connection-pool fence coordinates (publisher + generation) of the
// config snapshot into the key so a cached client can never outlive the fence.
//
// Without this, the httpClientCache lookup short-circuits and returns a cached client
// BEFORE pooledTransport runs the per-service generation fence (see pooledTransport):
// the cache key was only the proxy string, which is shared across every publisher and
// generation, so a retired publisher's snapshot (or a superseded generation) would keep
// being served a stale POOLED client instead of the fenced unpooled transport. Giving
// each (proxy, publisher, generation) its own entry lets the fence apply to cached
// clients too; retired/superseded entries are dropped by RetireProxyPoolPublisher /
// AdvanceProxyPoolGeneration. A nil cfg or a generation-0 snapshot (non-SDK callers that
// never publish through the fence) is never fenced, so its entry is stable and pooling is
// unaffected — it simply keys under publisher 0 / generation 0.
//
// This only adjusts the connection-pool cache lifecycle. It does NOT touch the account
// egress fail-close guard (accountProxyBlockReason / blockingRoundTripper), which runs
// earlier and is unchanged.
func proxyPoolClientCacheKey(proxyURL string, cfg *config.Config) string {
	var publisher, generation uint64
	if cfg != nil {
		publisher = cfg.ProxyPoolPublisher
		generation = cfg.ProxyPoolGeneration
	}
	return proxyURL + proxyPoolClientCachePublisherToken(publisher) + "gen=" + strconv.FormatUint(generation, 10)
}

// proxyPoolClientCachePublisherToken is the key fragment identifying every cached client
// that belongs to one publisher. The leading and trailing NUL bytes (which can never
// appear in a proxy URL or the "direct"/"none" sentinels) make substring matching exact,
// so evicting publisher 5 never accidentally matches publisher 50.
func proxyPoolClientCachePublisherToken(publisher uint64) string {
	return "\x00pub=" + strconv.FormatUint(publisher, 10) + "\x00"
}

// evictPooledClientsForPublisher drops every httpClientCache entry built for publisher's
// snapshots. It mirrors the proxyTransportCache.detachMatching performed by
// RetireProxyPoolPublisher / AdvanceProxyPoolGeneration so the client-level cache is
// invalidated in lockstep with the transport-level fence. Those callers already detach
// the underlying pooled transports and close their idle connections, so this only needs
// to drop the now-stale client references. It takes the client mutex itself and must be
// called with the fence lock released.
func evictPooledClientsForPublisher(publisher uint64) {
	token := proxyPoolClientCachePublisherToken(publisher)
	httpClientCacheMutex.Lock()
	for key := range httpClientCache {
		if strings.Contains(key, token) {
			delete(httpClientCache, key)
		}
	}
	httpClientCacheMutex.Unlock()
}

// newProxyAwareHTTPClient creates an HTTP client with proper proxy configuration priority:
// 1. Use runtime transport_profile if supported for this auth (highest priority)
// 2. Use auth.ProxyURL if configured
// 3. Use cfg.ProxyURL if auth proxy is not configured
// 4. Use RoundTripper from context if neither are configured
//
// This function caches HTTP clients by derived transport key to enable TCP/TLS connection reuse.
//
// Parameters:
//   - ctx: The context containing optional RoundTripper
//   - cfg: The application configuration
//   - auth: The authentication information
//   - timeout: The client timeout (0 means no timeout)
//
// Returns:
//   - *http.Client: An HTTP client with configured proxy or transport
func newProxyAwareHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, timeout time.Duration) *http.Client {
	// Test-only serving transport override (see serving_transport_test_seam.go).
	// Absent on every production request, so the core-managed uTLS / proxy path
	// below is byte-for-byte unchanged (the on-wire ClientHello/JA3 is unaffected).
	// It is set ONLY by an executor test that must intercept serving traffic the
	// core-managed uTLS transport would otherwise dial to the real upstream host.
	if rt, ok := servingTransportTestOverride(ctx); ok {
		httpClient := &http.Client{Transport: rt}
		if timeout > 0 {
			httpClient.Timeout = timeout
		}
		return httpClient
	}

	// Resolve the account egress proxy with priority request-proxy
	// (coreexecutor.WithRequestProxyURL) > auth.ProxyURL > cfg.ProxyURL. Upstream
	// #6013 wired the per-request override here; the fork egress-guard refactor
	// dropped it, so a plugin/per-request proxy was silently ignored and traffic
	// fell back to the account/global proxy. Resolving it here — BEFORE the egress
	// guard below — restores request>auth>global while keeping the T041 fail-closed
	// guard intact: when the effective proxy is empty or invalid, accountProxyBlockReason
	// below still blocks. For normal subscription serving opts.ProxyURL is empty, so
	// the effective value equals auth.ProxyURL and the on-wire output is unchanged.
	proxyURL := effectiveProxyURL(ctx, cfg, auth)

	// The "direct"/"none" sentinels mean intentional direct egress, not a proxy. When
	// the caller also injected an explicit context RoundTripper (a deliberate
	// per-request transport decision, e.g. the per-account transport from
	// WithAuthTransport or a test mock), honor that RoundTripper instead of building a
	// fresh direct transport that would ignore it. This mirrors the empty-proxy context
	// path below: an explicit context RoundTripper always wins over an accidental direct
	// dialer. Without a context RoundTripper the sentinel still builds a direct transport.
	if proxyURL != "" && hasContextRoundTripper(ctx) {
		if setting, errParse := proxyutil.Parse(proxyURL); errParse == nil && setting.Mode == proxyutil.ModeDirect {
			proxyURL = ""
		}
	}

	// Global egress guard. When an account-scoped request resolves to no proxy at
	// all (empty) OR to a present-but-invalid proxy_url, the fall-through below
	// would build a direct transport (the utls dialer defaults to proxy.Direct, and
	// an invalid proxy makes buildProxyTransport return nil so the client keeps a
	// direct transport), exposing the real server IP to the upstream provider (a
	// past incident). Instead, hand back a client whose transport always errors
	// before any dial, so no network I/O ever happens. This runs before the runtime
	// transport profile and proxy cache branches.
	//
	// The literal "direct"/"none" sentinels and any VALID proxy URL are allowed:
	// choosing direct egress explicitly is an operator decision, and a valid proxy
	// routes through that proxy. Only empty and invalid values are blocked (see
	// accountProxyBlockReason).
	//
	// auth == nil indicates an infrastructure call (e.g. model registry updates) that
	// is not account egress; those are intentionally left untouched.
	//
	// An explicitly injected context RoundTripper ("cliproxy.roundtripper") is treated
	// as a deliberate caller-controlled egress path (it carries its own proxy/transport
	// decision) and is therefore not an accidental direct connection; in that case the
	// no-proxy fall-through below routes through that RoundTripper instead of a direct
	// dialer, so it is not blocked here.
	if reason := accountProxyBlockReason(proxyURL); auth != nil && reason != "" && !hasContextRoundTripper(ctx) {
		logEgressBlocked(reason, auth.ID, "")
		httpClient := &http.Client{Transport: blockingRoundTripper{}}
		if timeout > 0 {
			httpClient.Timeout = timeout
		}
		return httpClient
	}

	baseURLHost := RuntimeTransportHostFromContext(ctx)
	if baseURLHost == "" {
		baseURLHost = runtimeTransportBaseURLHost(auth)
	}
	// Route A (JA4H "_hd"): replay real claude-cli request-header wire order +
	// casing on the claude serving/quota transport when the config flag is on.
	// The flag is folded into the cache key (claude auths only) so a hot config
	// toggle yields a distinct cached transport instead of reusing a stale one.
	replayClaudeHeaderOrder := ClaudeWireHeaderOrderReplayEnabled(cfg)
	if transportKey := RuntimeTransportProfileCacheKeyForHost(proxyURL, baseURLHost, auth); transportKey != "" {
		// Fold the header-order flag into the cache key using the SAME provider
		// resolution as the wrapping gate (BuildRuntimeTransportRoundTripperWithOptions
		// switches on ResolveRuntimeTransportProfile(auth).Provider). Keying off the
		// raw auth.Provider instead would miss the edge where auth.Provider is empty
		// but account_settings transport_profile.provider == "claude", letting a hot
		// flag toggle reuse a stale cached transport.
		if replayClaudeHeaderOrder {
			if profile := ResolveRuntimeTransportProfile(auth); profile != nil && profile.Provider == "claude" {
				transportKey += "|claude_hdr_order=v1"
			}
		}
		httpClientCacheMutex.RLock()
		if cachedClient, ok := httpClientCache[transportKey]; ok {
			httpClientCacheMutex.RUnlock()
			if timeout > 0 {
				return &http.Client{Transport: cachedClient.Transport, Timeout: timeout}
			}
			return cachedClient
		}
		httpClientCacheMutex.RUnlock()

		if transport, ok := BuildRuntimeTransportRoundTripperWithOptions(proxyURL, auth, RuntimeTransportRoundTripperOptions{ReplayClaudeHeaderOrder: replayClaudeHeaderOrder}); ok && transport != nil {
			httpClient := &http.Client{Transport: transport}
			if timeout > 0 {
				httpClient.Timeout = timeout
			}
			httpClientCacheMutex.Lock()
			httpClientCache[transportKey] = httpClient
			httpClientCacheMutex.Unlock()
			return httpClient
		}
	}

	// Only cache explicit proxy transports. The no-proxy path may depend on a
	// context-scoped RoundTripper, so reusing a cached empty-key client would
	// accidentally discard per-request transport injection.
	if proxyURL != "" {
		cacheKey := proxyPoolClientCacheKey(proxyURL, cfg)
		httpClientCacheMutex.RLock()
		if cachedClient, ok := httpClientCache[cacheKey]; ok {
			httpClientCacheMutex.RUnlock()
			if timeout > 0 {
				return &http.Client{
					Transport: cachedClient.Transport,
					Timeout:   timeout,
				}
			}
			return cachedClient
		}
		httpClientCacheMutex.RUnlock()
	}

	// Create new client
	httpClient := &http.Client{}
	if timeout > 0 {
		httpClient.Timeout = timeout
	}

	// If we have a proxy URL configured, set up the transport (proxyURL 已在上方 fork egress 守卫处解析)
	if proxyURL != "" {
		if transport := pooledProxyTransport(proxyURL, cfg, auth); transport != nil {
			httpClient.Transport = transport
			// Cache the client under a fence-scoped key so a retired or superseded
			// snapshot is not served this pooled client from the lookup above.
			httpClientCacheMutex.Lock()
			httpClientCache[proxyPoolClientCacheKey(proxyURL, cfg)] = httpClient
			httpClientCacheMutex.Unlock()
			return httpClient
		}
		// If proxy setup failed, log and fall through to context RoundTripper
		log.Debugf("failed to setup proxy from URL: %s, falling back to context transport", proxyutil.Redact(proxyURL))
	}

	// Priority 4: Use RoundTripper from context (typically from RoundTripperFor)
	if rt, ok := ctx.Value("cliproxy.roundtripper").(http.RoundTripper); ok && rt != nil {
		httpClient.Transport = rt
	}

	return httpClient
}

// MERGE-DECISION: keep-both —— newProxyAwareHTTPClient 保 fork fail-closed egress 守卫(706a893d，空/非法 proxy_url 不直连)；
// 另加导出 wrapper NewProxyAwareHTTPClient（上游签名，供 gemini/meta/antigravity/pluginhost 等大写调用方），
// 在 fork 的 egress-guarded client 之上套上游 httptransport.Decorate。丢上游空代理 pooled 回退（与 fork fail-closed 冲突）。
// MERGE-REVIEW: wrapper 为重构——上游调用方现统一经 fork fail-closed 守卫（更贴反关联；antigravity 注释亦预期 NewProxyAwareHTTPClient 报告并应用阻断）。
func NewProxyAwareHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, timeout time.Duration) (clientOut *http.Client) {
	defer func() { clientOut = httptransport.Decorate(ctx, clientOut) }()
	return newProxyAwareHTTPClient(ctx, cfg, auth, timeout)
}

// proxyPoolKey identifies one cached pool. publisher isolates the runtime that
// published the config, kind separates transports with different TLS fingerprints,
// scope isolates credentials, proxy is the normalized proxy setting, and the
// remaining fields fold in every setting that changes the built transport.
type proxyPoolKey struct {
	publisher   uint64
	kind        proxyPoolKind
	scope       string
	proxy       string
	idle        time.Duration
	max         int
	invalidIdle string
}

// proxyPoolKind separates transports that cannot share a pool. The standard
// transport and the Claude Code uTLS transport differ in TLS fingerprint, HTTP
// version support, and header framing, so a transport built for one must never be
// handed to the other even when the proxy and pool settings match.
type proxyPoolKind uint8

const (
	proxyPoolKindStandard proxyPoolKind = iota
	proxyPoolKindClaudeCode
)

const (
	// proxyPoolDefaultIdleConnTimeout bounds how long an idle pooled connection
	// may survive before net/http closes it.
	//
	// Measured on 2026-10-29 against ollama.com through the local transparent
	// proxy, which is the upstream this pool was introduced for: a pooled
	// HTTP/2 connection was still reused after 120s, 180s, 300s and 600s of
	// idleness, and a bare HTTP/1.1 connection survived an idle 600s without a
	// close. 600s is therefore a lower bound on the upstream window, not a
	// limit. The 90s that used to bound this path was net/http's own
	// DefaultTransport IdleConnTimeout, a client-side timer rather than an
	// upstream cutoff. 300s stays well inside the observed window while still
	// recycling sockets, and it keeps the 31-300s request gaps that a 30s window
	// throws away.
	proxyPoolDefaultIdleConnTimeout = 300 * time.Second

	// proxyPoolDefaultMaxIdleConnsPerHost mirrors net/http's
	// DefaultMaxIdleConnsPerHost, so enabling the pool never retains more idle
	// sockets per upstream host than the standard library default.
	proxyPoolDefaultMaxIdleConnsPerHost = 2

	// proxyPoolKeepAlivePeriod is the TCP keepalive interval stamped on every
	// dialed upstream connection. Keepalive is what turns a silently dead peer
	// (NAT timeout, killed proxy, dropped mobile link) into an error in tens of
	// seconds instead of a request that blocks on TCP retransmits. It matches
	// net/http's DefaultTransport dialer and only probes idle sockets, so it
	// never truncates a long stream that is still flowing.
	proxyPoolKeepAlivePeriod = 30 * time.Second

	// proxyPoolCapacity bounds how many credential-scoped pools stay alive.
	//
	// The pool scales by eviction, not by sizing for the largest deployment:
	//   - 1 key: one entry, warm forever.
	//   - 100 keys: one entry each, nothing is evicted.
	//   - 100000 keys: the 512 most recently used credentials keep their pools
	//     and the rest fall back to the historical one-transport-per-request
	//     behavior, so memory stays at 512 transports and at most
	//     capacity*max idle sockets. Eviction only closes idle connections;
	//     in-flight requests keep their transport to completion.
	proxyPoolCapacity = 512
)

var proxyTransportCache = NewTransportCache[proxyPoolKey](proxyPoolCapacity)

// proxyPoolFence tracks the current snapshot generation of every runtime that
// publishes configs. Fencing is per publisher: a reload in one service must never
// retire the snapshots another service is still serving, because retiring a live
// snapshot silently turns that service's pooling into a fresh transport per request.
// One small entry per runtime is retained for the process lifetime.
var proxyPoolFence struct {
	sync.RWMutex
	nextPublisher  uint64
	nextGeneration uint64
	current        map[uint64]uint64
}

// RegisterProxyPoolPublisher reserves one publisher identity per runtime. Pass the
// result to AdvanceProxyPoolGeneration on every publication.
func RegisterProxyPoolPublisher() uint64 {
	proxyPoolFence.Lock()
	defer proxyPoolFence.Unlock()
	proxyPoolFence.nextPublisher++
	return proxyPoolFence.nextPublisher
}

// AdvanceProxyPoolGeneration publishes cfg as the current snapshot of publisher and
// retires only that publisher's older snapshots. cfg must be a private snapshot not
// yet visible to request handlers. Pass 0 when the caller owns no publisher (direct
// SDK embedding, helper probes, tests); those snapshots fence each other.
func AdvanceProxyPoolGeneration(publisher uint64, cfg *config.Config) {
	if cfg == nil {
		return
	}
	proxyPoolFence.Lock()
	proxyPoolFence.nextGeneration++
	generation := proxyPoolFence.nextGeneration
	if proxyPoolFence.current == nil {
		proxyPoolFence.current = make(map[uint64]uint64)
	}
	proxyPoolFence.current[publisher] = generation
	cfg.ProxyPoolPublisher = publisher
	cfg.ProxyPoolGeneration = generation
	// Retire this publisher's pools only, while the fence excludes its snapshots: a
	// purged-then-refilled cache would resurrect transports built from retired
	// settings. Purging the whole cache would close the idle connections of every
	// other runtime on each reload of this one. Detach under the fence lock and
	// close idle sockets after unlocking so socket teardown never blocks RLockers.
	toClose := proxyTransportCache.detachMatching(func(key proxyPoolKey) bool { return key.publisher == publisher })
	proxyPoolFence.Unlock()
	for _, t := range toClose {
		t.CloseIdleConnections()
	}
	// Invalidate this publisher's client-level cache in lockstep with the transport
	// detach above, so a superseded generation is rebuilt (and refenced) rather than
	// served a stale pooled client by newProxyAwareHTTPClient's cache lookup.
	evictPooledClientsForPublisher(publisher)
}

// RetireProxyPoolPublisher closes all pooled transports owned by publisher and
// removes its fence state when the owning service shuts down. Any snapshot carrying
// a non-zero generation for this publisher will see current[publisher]==0 and remain
// fenced out of the shared cache.
func RetireProxyPoolPublisher(publisher uint64) {
	if publisher == 0 {
		return
	}
	proxyPoolFence.Lock()
	delete(proxyPoolFence.current, publisher)
	toClose := proxyTransportCache.detachMatching(func(key proxyPoolKey) bool { return key.publisher == publisher })
	proxyPoolFence.Unlock()
	for _, t := range toClose {
		t.CloseIdleConnections()
	}
	// Drop this retired publisher's cached clients too; otherwise its retired snapshot
	// would keep hitting a cached pooled client and bypass the fence that now resolves
	// it to an unpooled transport.
	evictPooledClientsForPublisher(publisher)
}

// ResetProxyTransports closes idle connections in cached explicit proxy transports
// and drops the derived-key HTTP client cache. The httpClientCache entries key only
// on the proxy string (e.g. the "direct" sentinel) and are NOT scoped per auth, so a
// test that builds a client while http.DefaultTransport is swapped to a local-dial
// transport would otherwise leave a stale, wrong-dialer client cached under that key
// for every later test on the same proxy string. Purging both here keeps the reset a
// complete proxy-transport reset. This helper is test-support only (no production
// caller), so clearing the live map is safe.
func ResetProxyTransports() {
	proxyTransportCache.Purge()
	httpClientCacheMutex.Lock()
	for key, client := range httpClientCache {
		if client != nil {
			if tr, ok := client.Transport.(*http.Transport); ok && tr != nil {
				tr.CloseIdleConnections()
			}
		}
		delete(httpClientCache, key)
	}
	httpClientCacheMutex.Unlock()
}

func pooledProxyTransport(proxyURL string, cfg *config.Config, auth *cliproxyauth.Auth) *http.Transport {
	tr, pooled := pooledTransport(proxyPoolKindStandard, proxyURL, cfg, auth, func() (*http.Transport, error) {
		return buildPooledBaseTransport(proxyURL)
	})
	if pooled {
		return tr
	}
	// Off unless this credential carries a connection-pool block. There is
	// deliberately no global switch: pooling one api key must never change the
	// transport lifecycle of another provider or OAuth identity. Without the
	// block every request keeps the historical behavior of a fresh transport.
	return buildProxyTransport(proxyURL)
}

// pooledTransport resolves one credential's pool for a transport kind. pooled is
// false when the credential did not opt in or its proxy setting cannot be pooled, so
// the caller keeps its historical transport.
func pooledTransport(kind proxyPoolKind, proxyURL string, cfg *config.Config, auth *cliproxyauth.Auth, build func() (*http.Transport, error)) (*http.Transport, bool) {
	settings, enabled := resolveProxyPoolSettings(auth)
	if !enabled {
		return nil, false
	}
	setting, errParse := proxyutil.Parse(proxyURL)
	if errParse != nil {
		return nil, false
	}
	// When pooling against an empty proxy-url (net/http's inherited environment
	// proxy), cloning http.DefaultTransport requires it to be a *http.Transport.
	// If an SDK embedder installed a non-*http.Transport (e.g. mTLS, tracing, custom
	// routing), decline pooling so the request keeps using the installed default
	// instead of being replaced by an empty transport.
	if kind == proxyPoolKindStandard && strings.TrimSpace(proxyURL) == "" {
		if base, ok := http.DefaultTransport.(*http.Transport); !ok || base == nil {
			return nil, false
		}
	}
	idle := proxyPoolDefaultIdleConnTimeout
	invalidIdle := ""
	if raw := strings.TrimSpace(settings.IdleConnTimeout); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil {
			if d <= 0 {
				return unpooledTransport(build), true
			}
			idle = d
		} else {
			invalidIdle = raw
		}
	}
	max := proxyPoolDefaultMaxIdleConnsPerHost
	if settings.MaxIdleConnsPerHost != nil {
		if *settings.MaxIdleConnsPerHost <= 0 {
			return unpooledTransport(build), true
		}
		max = *settings.MaxIdleConnsPerHost
	}
	var publisher uint64
	if cfg != nil {
		publisher = cfg.ProxyPoolPublisher
	}
	cacheProxy, poolLabel := proxyPoolCacheTarget(setting)
	key := proxyPoolKey{
		publisher:   publisher,
		kind:        kind,
		scope:       proxyPoolScope(auth),
		proxy:       cacheProxy,
		idle:        idle,
		max:         max,
		invalidIdle: invalidIdle,
	}
	// Only a snapshot that carries a retired generation is fenced. Generation 0 means
	// the config was never published through the SDK generation fence (direct api
	// callers, helper probes, tests), so it cannot be stale and must still pool;
	// treating it as stale would silently disable pooling for every non-SDK caller
	// that builds its own config.Config. The read lock is held across the cache lookup
	// so a concurrent publication cannot purge the cache and watch this snapshot refill
	// it with a transport built from retired settings.
	if cfg != nil && cfg.ProxyPoolGeneration != 0 {
		proxyPoolFence.RLock()
		defer proxyPoolFence.RUnlock()
		if cfg.ProxyPoolGeneration != proxyPoolFence.current[cfg.ProxyPoolPublisher] {
			return unpooledTransport(build), true
		}
	}
	tr, err := proxyTransportCache.Get(key, func() (*http.Transport, error) {
		tr, errBuild := build()
		if errBuild != nil {
			return nil, errBuild
		}
		if tr == nil {
			return nil, fmt.Errorf("build returned no transport")
		}
		if invalidIdle != "" {
			log.Warnf("proxy connection pool: invalid idle-conn-timeout %q, using %s", invalidIdle, proxyPoolDefaultIdleConnTimeout)
		}
		tr.IdleConnTimeout = idle
		tr.MaxIdleConnsPerHost = max
		// A cloned default transport keeps MaxIdleConns=100, which across 512
		// credential pools would allow 51200 idle sockets. Bound the whole pool
		// of one credential instead: at most max idle sockets in total.
		tr.MaxIdleConns = max
		if dial := tr.DialContext; dial != nil {
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, errDial := dial(ctx, network, addr)
				if errDial != nil {
					return nil, errDial
				}
				return stampProxyKeepAlive(conn), nil
			}
		}
		log.Debugf("proxy connection pool: created transport kind=%d %s scope=%s idle=%s max=%d", kind, poolLabel, proxyPoolSecretScope("scope:", key.scope), idle, max)
		return tr, nil
	})
	if err != nil {
		log.Errorf("proxy connection pool: %v", err)
		return nil, true
	}
	return tr, true
}

// resolveProxyPoolSettings resolves the pooling settings carried by one api-key
// credential. Writing the connection-pool block is the opt-in, so an omitted
// `enabled` means enabled and only an explicit `enabled: false` turns pooling off
// (a key opting out of its group). Omitted fields fall back to the pool defaults.
func resolveProxyPoolSettings(auth *cliproxyauth.Auth) (config.ProxyConnectionPoolConfig, bool) {
	override := proxyPoolOverride(auth)
	if override == nil {
		return config.ProxyConnectionPoolConfig{}, false
	}
	if override.Enabled != nil && !*override.Enabled {
		return config.ProxyConnectionPoolConfig{}, false
	}
	return config.ProxyConnectionPoolConfig{
		Enabled:             override.Enabled,
		IdleConnTimeout:     strings.TrimSpace(override.IdleConnTimeout),
		MaxIdleConnsPerHost: override.MaxIdleConnsPerHost,
	}, true
}

func proxyPoolOverride(auth *cliproxyauth.Auth) *cliproxyauth.ProxyConnectionPoolOverride {
	if auth == nil {
		return nil
	}
	return auth.ProxyConnectionPool
}

// proxyPoolCacheTarget returns the cache key and redacted log label for a parsed
// proxy setting. Authenticated proxies fold a short SHA-256 digest of user:pass
// into the cache key instead of raw credentials: each proxy identity (including
// sticky-session residential proxy usernames) keeps its own pool, rotating proxy
// credentials immediately switches pools, and plaintext secrets never sit in the
// cache key or logs.
func proxyPoolCacheTarget(setting proxyutil.Setting) (cacheProxy, poolLabel string) {
	switch setting.Mode {
	case proxyutil.ModeDirect:
		// "direct" and "none" are the same setting and must not consume two slots.
		return "direct", "direct"
	case proxyutil.ModeInherit:
		return "inherit", "inherit"
	default:
		redacted := proxyutil.Redact(setting.Raw)
		if setting.URL != nil && setting.URL.User != nil {
			return redacted + "#" + proxyPoolSecretScope("proxyauth:", setting.URL.User.String()), redacted
		}
		return setting.Raw, redacted
	}
}

// proxyPoolAnonymousScope is the pool scope for requests that carry no credential.
const proxyPoolAnonymousScope = "anonymous"

// proxyPoolScope identifies the credential that owns a pool.
//
// Pooling must never mix accounts on one TCP/TLS connection: a shared connection
// correlates distinct identities upstream, and a rotated key would keep reusing a
// socket that was opened with the old one. Every credential therefore gets its own
// pool, mirroring the Antigravity executor's credential-scoped pools. The scope is
// only ever compared, never logged, so it cannot leak credential material.
func proxyPoolScope(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return proxyPoolAnonymousScope
	}
	var identity string
	if id := strings.TrimSpace(auth.ID); id != "" {
		identity = "id:" + id
	} else if auth.Attributes != nil {
		if path := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributePath]); path != "" {
			identity = "path:" + path
		} else if source := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeSource]); source != "" {
			identity = "source:" + source
		}
	}
	// Auth.Label is deliberately not used: it is an optional human readable label
	// with no uniqueness guarantee, so two identities sharing a label would share a
	// pool. Fold in digested credential material even when an ID/path/source is
	// present so rotating an API key or token in-place under a stable Auth.ID
	// switches pools instead of reusing a socket opened with the old secret.
	secret := proxyPoolCredentialSecretScope(auth)
	if identity != "" && secret != "" {
		return identity + "#" + secret
	}
	if identity != "" {
		return identity
	}
	if secret != "" {
		return secret
	}
	return proxyPoolAnonymousScope
}

func proxyPoolCredentialSecretScope(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if refresh := authMetadataString(auth.Metadata, "refresh_token"); refresh != "" {
		return proxyPoolSecretScope("refresh:", refresh)
	}
	if access := authMetadataString(auth.Metadata, "access_token"); access != "" {
		return proxyPoolSecretScope("token:", access)
	}
	if auth.Attributes != nil {
		if apiKey := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeAPIKey]); apiKey != "" {
			return proxyPoolSecretScope("apikey:", apiKey)
		}
	}
	return ""
}

// proxyPoolSecretScope derives a scope from secret material. Only a short digest is
// retained, so a pool key cannot be turned back into the credential it came from.
func proxyPoolSecretScope(prefix, secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return prefix + hex.EncodeToString(digest[:8])
}

func authMetadataString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, ok := metadata[key]
	if !ok {
		return ""
	}
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

// unpooledTransport constructs a one-off transport for an opted-in credential that
// must bypass the shared cache (zero/negative pool bounds or a fenced config
// generation). It uses the kind's own builder so an unpooled uTLS transport keeps
// its TLS fingerprint. DisableKeepAlives is always set: no cache owns this transport,
// so any connection left in its idle list would survive until an idle timer fires.
func unpooledTransport(build func() (*http.Transport, error)) *http.Transport {
	tr, errBuild := build()
	if errBuild != nil {
		log.Errorf("%v", errBuild)
		return nil
	}
	if tr != nil {
		tr.DisableKeepAlives = true
	}
	return tr
}

// buildPooledBaseTransport builds the transport a pool entry starts from. An empty
// proxy setting keeps net/http's inherited environment-proxy behavior and only takes
// ownership of the pool; explicit settings go through proxyutil as before.
func buildPooledBaseTransport(proxyURL string) (*http.Transport, error) {
	if strings.TrimSpace(proxyURL) == "" {
		if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
			return base.Clone(), nil
		}
		return nil, fmt.Errorf("http.DefaultTransport is not *http.Transport")
	}
	tr, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
	if errBuild != nil {
		return nil, errBuild
	}
	return tr, nil
}

// stampProxyKeepAlive enables TCP keepalive on a freshly dialed upstream
// connection. Direct and HTTP-proxy transports inherit net/http's keepalive dialer,
// but the SOCKS5 path dials through proxy.Direct, which leaves keepalive at the OS
// default of hours; a peer that died silently would then pin a pooled connection for
// that long. Keepalive only probes idle sockets, so a live stream is never cut.
func stampProxyKeepAlive(conn net.Conn) net.Conn {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return conn
	}
	if err := tcp.SetKeepAlive(true); err != nil {
		return conn
	}
	if err := tcp.SetKeepAlivePeriod(proxyPoolKeepAlivePeriod); err != nil {
		return conn
	}
	return conn
}

var devinTransportCache = NewTransportCache[string](DefaultTransportCacheCapacity)

// NewDevinHTTPClient creates an HTTP client customized for Devin Connect-RPC upstream.
// Suppresses automatic Accept-Encoding: gzip while preserving connection reuse across requests.
func NewDevinHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, timeout time.Duration) (clientOut *http.Client) {
	defer func() { clientOut = httptransport.Decorate(ctx, clientOut) }()
	// A request proxy replaces both the injected round tripper and credential/global proxy.
	// Respect explicitly injected context RoundTripper only when no request override is set.
	if cliproxyexecutor.RequestProxyURL(ctx) == "" && ctx != nil {
		if rt, ok := ctx.Value("cliproxy.roundtripper").(http.RoundTripper); ok && rt != nil {
			if tr, ok := rt.(*http.Transport); ok {
				key := fmt.Sprintf("rt:%p", tr)
				cloned, err := devinTransportCache.Get(key, func() (*http.Transport, error) {
					c := tr.Clone()
					c.DisableCompression = true
					return c, nil
				})
				if err == nil && cloned != nil {
					return &http.Client{
						Transport: cloned,
						Timeout:   timeout,
					}
				}
			}
			return &http.Client{
				Transport: devinNoGzipRoundTripper{base: rt},
				Timeout:   timeout,
			}
		}
	}

	proxyURL := effectiveProxyURL(ctx, cfg, auth)

	tr, err := devinTransportCache.Get(proxyURL, func() (*http.Transport, error) {
		var base *http.Transport
		if proxyURL != "" {
			base = buildProxyTransport(proxyURL)
		}
		if base == nil {
			if dt, ok := http.DefaultTransport.(*http.Transport); ok {
				base = dt.Clone()
			} else {
				base = &http.Transport{}
			}
		}
		base.DisableCompression = true
		return base, nil
	})
	if err != nil || tr == nil {
		tr = &http.Transport{DisableCompression: true}
	}

	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}

type devinNoGzipRoundTripper struct {
	base http.RoundTripper
}

func (rt devinNoGzipRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Accept-Encoding") == "" {
		req.Header.Set("Accept-Encoding", "identity")
	}
	return rt.base.RoundTrip(req)
}

func effectiveProxyURL(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) string {
	if proxyURL := cliproxyexecutor.RequestProxyURL(ctx); proxyURL != "" {
		return proxyURL
	}
	if auth != nil {
		if proxyURL := strings.TrimSpace(auth.ProxyURL); proxyURL != "" {
			return proxyURL
		}
	}
	if cfg != nil {
		return strings.TrimSpace(cfg.ProxyURL)
	}
	return ""
}

// buildProxyTransport creates an HTTP transport configured for the given proxy URL.
// It supports SOCKS5, HTTP, and HTTPS proxy protocols.
//
// Parameters:
//   - proxyURL: The proxy URL string (e.g., "socks5://user:pass@host:port", "http://host:port")
//
// Returns:
//   - *http.Transport: A configured transport, or nil if the proxy URL is invalid
func buildProxyTransport(proxyURL string) *http.Transport {
	transport, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
	if errBuild != nil {
		log.Errorf("%v", errBuild)
		return nil
	}
	return transport
}
