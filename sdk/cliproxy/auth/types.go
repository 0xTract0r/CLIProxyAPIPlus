package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"

	"github.com/gin-gonic/gin"
	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
)

// PostAuthHook defines a function that is called after an Auth record is created
// but before it is persisted to storage. This allows for modification of the
// Auth record (e.g., injecting metadata) based on external context.
type PostAuthHook func(context.Context, *Auth) error

// RequestInfo holds information extracted from the HTTP request.
// It is injected into the context passed to PostAuthHook.
type RequestInfo struct {
	Query   url.Values
	Headers http.Header
}

type requestInfoKey struct{}

// WithRequestInfo returns a new context with the given RequestInfo attached.
func WithRequestInfo(ctx context.Context, info *RequestInfo) context.Context {
	return context.WithValue(ctx, requestInfoKey{}, info)
}

// GetRequestInfo retrieves the RequestInfo from the context, if present.
func GetRequestInfo(ctx context.Context) *RequestInfo {
	if val, ok := ctx.Value(requestInfoKey{}).(*RequestInfo); ok {
		return val
	}
	return nil
}

// Auth encapsulates the runtime state and metadata associated with a single credential.
type Auth struct {
	// ID uniquely identifies the auth record across restarts.
	ID string `json:"id"`
	// RegistrationEpoch tracks monotonic registration cycles across unregister/re-register.
	RegistrationEpoch uint64 `json:"registration_epoch,omitempty"`
	// CredentialVersion tracks monotonic credential replacements for secret material.
	CredentialVersion uint64 `json:"credential_version,omitempty"`
	// Generation tracks monotonic mutations to resolve scheduler/reconcile snapshot races.
	Generation uint64 `json:"generation,omitempty"`
	// Index is a stable runtime identifier derived from auth metadata (not persisted).
	Index string `json:"-"`
	// Provider is the upstream provider key (e.g. "gemini", "claude").
	Provider string `json:"provider"`
	// Prefix optionally namespaces models for routing (e.g., "teamA/gemini-3-pro-preview").
	Prefix string `json:"prefix,omitempty"`
	// FileName stores the relative or absolute path of the backing auth file.
	FileName string `json:"-"`
	// Storage holds the token persistence implementation used during login flows.
	Storage baseauth.TokenStorage `json:"-"`
	// CopilotCatalog holds this account's discovered routes in memory only.
	CopilotCatalog *copilot.Catalog `json:"-"`
	// CodexRefreshPatch carries an immutable pending credential update, never configuration.
	CodexRefreshPatch *codex.CredentialRefreshPatch `json:"-"`
	// Label is an optional human readable label for logging.
	Label string `json:"label,omitempty"`
	// Status is the lifecycle status managed by the AuthManager.
	Status Status `json:"status"`
	// StatusMessage holds a short description for the current status.
	StatusMessage string `json:"status_message,omitempty"`
	// Disabled indicates the auth is intentionally disabled by operator.
	Disabled bool `json:"disabled"`
	// Unavailable flags transient provider unavailability (e.g. quota exceeded).
	Unavailable bool `json:"unavailable"`
	// ProxyURL overrides the global proxy setting for this auth if provided.
	ProxyURL string `json:"proxy_url,omitempty"`
	// ProxyConnectionPool carries the connection-pool block of this api-key
	// credential. Nil means no pooling, which is the default. Pools are per
	// credential, so an override here never shares connections with another auth.
	ProxyConnectionPool *ProxyConnectionPoolOverride `json:"proxy_connection_pool,omitempty"`
	// Attributes stores provider specific metadata needed by executors (immutable configuration).
	Attributes map[string]string `json:"attributes,omitempty"`
	// Metadata stores runtime mutable provider state (e.g. tokens, cookies).
	Metadata map[string]any `json:"metadata,omitempty"`
	// Quota captures recent quota information for load balancers.
	Quota QuotaState `json:"quota"`
	// LastError stores the last failure encountered while executing or refreshing.
	LastError *Error `json:"last_error,omitempty"`
	// CreatedAt is the creation timestamp in UTC.
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt is the last modification timestamp in UTC.
	UpdatedAt time.Time `json:"updated_at"`
	// LastRefreshedAt records the last successful refresh time in UTC.
	LastRefreshedAt time.Time `json:"last_refreshed_at"`
	// NextRefreshAfter is the earliest time a refresh should retrigger.
	NextRefreshAfter time.Time `json:"next_refresh_after"`
	// RefreshFailures tracks consecutive refresh failures for exponential backoff (in-memory only).
	RefreshFailures int `json:"-"`
	// NextRetryAfter is the earliest time a retry should retrigger.
	NextRetryAfter time.Time `json:"next_retry_after"`
	// ModelStates tracks per-model runtime availability data.
	ModelStates map[string]*ModelState `json:"model_states,omitempty"`

	// CyberPolicyFlagCount counts how many times the upstream returned a
	// cyber_policy flag for this auth (currently Codex /v1/responses).
	CyberPolicyFlagCount int `json:"cyber_policy_flag_count,omitempty"`
	// LastCyberPolicyAt records the timestamp of the most recent cyber_policy hit.
	LastCyberPolicyAt time.Time `json:"last_cyber_policy_at,omitempty"`

	// AutoQuarantined marks that this credential was automatically quarantined
	// by the auth manager after repeated terminal authentication failures
	// (e.g. a revoked OAuth token producing HTTP 401 authentication_error)
	// within a short rolling window with zero intervening successes. It is
	// the canonical gating flag consulted by the selector/scheduler and is
	// intentionally distinct from the operator-controlled Disabled flag:
	// operators must explicitly flip Disabled and core never auto-clears it,
	// whereas AutoQuarantined is a heuristic safety net that core lifts by
	// itself the moment this credential is re-authenticated (see
	// saveTokenRecord in the management API) or produces a real successful
	// request (see MarkResult). See markAutoQuarantine / clearAutoQuarantine
	// in conductor.go.
	AutoQuarantined bool `json:"auto_quarantined,omitempty"`
	// QuarantineReason is a short, sanitized classification code describing
	// why AutoQuarantined was set (e.g. "terminal_auth_failure"). It never
	// echoes raw upstream error bodies, mirroring the sanitization used for
	// terminal refresh failures elsewhere in this file.
	QuarantineReason string `json:"quarantine_reason,omitempty"`
	// QuarantinedAt records when AutoQuarantined was most recently set.
	QuarantinedAt time.Time `json:"quarantined_at,omitempty"`

	// Runtime carries non-serialisable data used during execution (in-memory only).
	Runtime         any `json:"-"`
	temporaryLimits *temporaryLimitRuntime

	// RejectedAccessToken tracks the access token rejected by upstream 401 until a refresh succeeds.
	RejectedAccessToken string `json:"-"`
	// RejectedSIWCAccessToken tracks the nested SIWC access token rejected by upstream 401 until replaced.
	RejectedSIWCAccessToken string `json:"-"`
	// RejectedRefreshToken tracks the outer refresh token rejected as terminal until replaced.
	RejectedRefreshToken string `json:"-"`
	// RejectedSIWCRefreshToken tracks the nested SIWC refresh token rejected as terminal until replaced.
	RejectedSIWCRefreshToken string `json:"-"`
	// RenewalWarnedRefreshToken tracks the rejected refresh token that already emitted a terminal warning/event.
	RenewalWarnedRefreshToken string `json:"-"`
	// RequiresSignIn flags that automatic credential renewal failed with a terminal grant rejection.
	RequiresSignIn bool `json:"-"`
	// RefreshError stores the sanitized last refresh failure without being overwritten by request execution results.
	RefreshError *Error `json:"-"`
	// RenewalEventAt records when the deduplicated terminal renewal failure event was first observed for the current grant.
	RenewalEventAt time.Time `json:"-"`
	// AdoptedAt records when the current credential version was adopted into runtime state.
	AdoptedAt time.Time `json:"-"`
	// AdoptedGrantHash records the fingerprint of the credential grant when it was adopted into runtime state,
	// preserved across upstream automatic refresh rotations and reset when the credential grant is externally replaced.
	AdoptedGrantHash            string `json:"-"`
	antigravityEnumRegistration string
	// InferenceVerified reports whether the current credential version completed a real inference response.
	InferenceVerified bool `json:"-"`
	// LastInferenceVerifiedAt records when the current credential version last completed an inference response.
	LastInferenceVerifiedAt time.Time `json:"-"`
	// RenewalVerified reports whether the current credential version completed an automatic/proactive refresh cycle.
	RenewalVerified bool `json:"-"`
	// LastRenewalVerifiedAt records when the current credential version last completed a token refresh.
	LastRenewalVerifiedAt time.Time `json:"-"`

	Success int64 `json:"-"`
	Failed  int64 `json:"-"`

	// cooldownRecordedSeq is the execution sequence watermark captured when
	// the current auth-level cooldown was recorded. Successes from executions
	// stamped at or below it were dispatched before the cooldown existed and
	// must not clear it. Runtime only: zero after restart so restored
	// cooldowns can still be cleared by any success.
	cooldownRecordedSeq         uint64    `json:"-"`
	forceCooldownUntil          time.Time `json:"-"`
	quotaForceCooldownUntil     time.Time `json:"-"`
	credQuotaForceUntil         time.Time `json:"-"`
	credentialRetryAfter        time.Time `json:"-"`
	nonAuthCredentialRetryAfter time.Time `json:"-"`
	nonAuthCredentialLastError  *Error    `json:"-"`
	nonQuotaCooldownUntil       time.Time `json:"-"`
	forceCooldownSeeded         bool      `json:"-"`

	recentRequests recentRequestRing `json:"-"`
	indexAssigned  bool              `json:"-"`

	// MERGE-DECISION: keep-both — Auth struct 并入 fork(terminalAuthFailureStreak/dialBreaker/quarantineStateAt) 与上游(fileSnapshot) 字段，两边方法均保留
	// terminalAuthFailureStreak / terminalAuthFailureStreakStartAt track a
	// rolling in-memory streak of terminal auth/permission failures (see
	// isTerminalAuthQuarantineResultError) with zero intervening successes.
	// They are intentionally not persisted (like Success/Failed above): a
	// process restart simply starts the streak fresh, which is a strict
	// safety bias (never quarantines more eagerly than a live process would).
	// Once AutoQuarantined is set it IS persisted, so the quarantine itself
	// survives restarts even though the streak bookkeeping does not.
	terminalAuthFailureStreak        int       `json:"-"`
	terminalAuthFailureStreakStartAt time.Time `json:"-"`

	// dialFailureStreak / dialFailureStreakStartAt / dialBreakerUntil back the
	// fork-only dead-proxy dial-failure breaker (farm_dial_breaker.go). Like the
	// terminalAuthFailureStreak fields above they are intentionally NOT persisted
	// (json:"-"): a dial breaker is a SHORT, self-recovering network-layer skip, so
	// a process restart simply starts fresh, which is a strict safety bias (never
	// parks an account longer than a live process would). Being plain value fields
	// they are carried by Auth.Clone's shallow struct copy automatically, so the
	// breaker window propagates into the scheduler snapshots the selector reads,
	// without touching the persistence / stale-writeback machinery. dialBreakerUntil
	// is the wall-clock instant until which the selector skips this farm account;
	// the streak/start pair is the in-memory consecutive-dial-failure bookkeeping
	// evaluateDialFailureBreakerLocked maintains under m.mu.
	dialFailureStreak        int       `json:"-"`
	dialFailureStreakStartAt time.Time `json:"-"`
	dialBreakerUntil         time.Time `json:"-"`

	// quarantineStateAt is an in-memory-only (never persisted) freshness clock
	// for the AutoQuarantined lock: markAutoQuarantine/clearAutoQuarantine
	// always stamp it to the real wall-clock time they run at, whether or not
	// the lock's value actually changed. Unlike QuarantinedAt (which is
	// exported/persisted and intentionally zeroed on every clear, so it can
	// only ever mean "currently active since"), this field only ever moves
	// forward and survives Clone unchanged -- exactly like LastRefreshedAt
	// does for token freshness (see tokenOwnedFreshness). Manager.Update's
	// stale write-back guard (preserveQuarantineFieldsOnStaleWriteback in
	// conductor.go) compares it against the live entry's own value to tell
	// "this record's quarantine fields are at least as current as the live
	// entry's" apart from "this is a clone that predates a concurrent
	// mark/clear" -- both a stale unaware clone and a legitimate clear reach
	// byte-identical zero-value AutoQuarantined/QuarantineReason/QuarantinedAt,
	// so a real timestamp comparison is the only reliable way to tell them
	// apart.
	quarantineStateAt time.Time `json:"-"`

	// fileSnapshotPath and fileSnapshotDigest bind an unversioned file-synthesized
	// Auth snapshot to the source file path and SHA-256 byte digest it observed.
	// Cleared when committed to a Manager so runtime clones are not treated as
	// unversioned file snapshots.
	fileSnapshotPath   string `json:"-"`
	fileSnapshotDigest string `json:"-"`

	// reauthLockStateAt is an in-memory-only (never persisted) freshness clock
	// for the terminal reauth-required lock, exactly parallel to
	// quarantineStateAt above but for the lock that lives purely in Metadata
	// (reauth_required / refresh_disabled / refresh_status == "reauth_required",
	// written by markRefreshReauthRequiredWithReason and cleared by a completed
	// re-auth via clearStaleReauthLockOnSave or an operator refresh re-enable via
	// clearAuthReauthRequiredLock). markRefreshReauthRequiredWithReason (set),
	// ClearCredentialUnauthorized (probe-clear) and StampReauthLockState (the
	// exported stamp the management recovery paths call after deleting the lock
	// keys directly) always stamp it to the real wall-clock time they run at,
	// whether or not the lock's value actually changed; it only ever moves
	// forward and Auth.Clone preserves it unchanged -- exactly like
	// quarantineStateAt / LastRefreshedAt. Because the reauth lock lives only in
	// Metadata, a stale clone (still carrying the old lock keys) and a completed
	// re-auth (lock keys stripped) reach byte-identical metadata once the clone's
	// keys would be removed, so a real timestamp comparison is the only reliable
	// way for preserveReauthLockFieldsOnStaleWriteback to tell "this record's
	// reauth decision is at least as current as the live entry's" apart from
	// "this is a clone that predates a concurrent set/clear" -- which is what
	// stops a background quota-snapshot poll whose List() clone predates a
	// completed re-auth from silently rolling the recovered account back to
	// reauth_required (and, symmetrically, from rolling a freshly-set lock back to
	// cleared).
	reauthLockStateAt time.Time `json:"-"`
}

// ClearAutoQuarantine releases the automatic quarantine lock set by
// markAutoQuarantine after repeated terminal authentication failures. It is
// exported so operator-facing recovery actions outside this package (a
// completed OAuth re-auth save, or an explicit re-enable via the management
// API) can lift the lock the instant they represent a legitimate "give this
// credential another chance" signal, without waiting for a live proxied
// request to succeed through MarkResult (which would never happen on its own
// since a quarantined credential is skipped by the selector).
func (a *Auth) ClearAutoQuarantine() {
	if a == nil {
		return
	}
	clearAutoQuarantine(a, time.Now())
}

var readAuthSnapshotFileFunc = os.ReadFile

func canonicalAuthFileDigest(data []byte) string {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var parsed any
	if errDecode := decoder.Decode(&parsed); errDecode == nil {
		var trailing any
		if errTrailing := decoder.Decode(&trailing); errTrailing == io.EOF {
			if canonical, errMarshal := json.Marshal(parsed); errMarshal == nil {
				sum := sha256.Sum256(canonical)
				return hex.EncodeToString(sum[:])
			}
		}
	}
	sum := sha256.Sum256(trimmed)
	return hex.EncodeToString(sum[:])
}

// BindFileSnapshot binds an unversioned file-synthesized Auth snapshot to the
// source file path and canonical SHA-256 digest of the bytes from which it was parsed.
func (a *Auth) BindFileSnapshot(path string, data []byte) {
	if a == nil || len(data) == 0 {
		return
	}
	digest := canonicalAuthFileDigest(data)
	if digest == "" {
		return
	}
	a.fileSnapshotPath = strings.TrimSpace(path)
	a.fileSnapshotDigest = digest
}

const invalidatedFileSnapshotDigest = "invalidated"

// ClearFileSnapshot removes any unversioned file-observation binding once the
// Auth is committed to runtime state or normalized for comparison.
func (a *Auth) ClearFileSnapshot() {
	if a == nil {
		return
	}
	a.fileSnapshotPath = ""
	a.fileSnapshotDigest = ""
}

// InvalidateFileSnapshot marks an unversioned file snapshot as discarded so a
// subsequent re-read of identical or reformatted file content is not suppressed.
func (a *Auth) InvalidateFileSnapshot() {
	if !a.HasFileSnapshot() {
		return
	}
	a.fileSnapshotDigest = invalidatedFileSnapshotDigest
}

// HasFileSnapshot reports whether this Auth is an unversioned file-synthesized
// snapshot bound to a specific file observation digest.
func (a *Auth) HasFileSnapshot() bool {
	return a != nil && a.Generation == 0 && a.RegistrationEpoch == 0 && a.fileSnapshotDigest != ""
}

// FileSnapshotPath returns the backing file path bound to this file snapshot.
func (a *Auth) FileSnapshotPath() string {
	if a == nil {
		return ""
	}
	path := strings.TrimSpace(a.fileSnapshotPath)
	if path == "" && a.Attributes != nil {
		path = strings.TrimSpace(a.Attributes[AttributePath])
		if path == "" {
			path = strings.TrimSpace(a.Attributes[AttributeSource])
		}
	}
	return path
}

// SameFileSnapshot reports whether two unversioned file snapshots observed the
// same canonical file content.
func (a *Auth) SameFileSnapshot(other *Auth) bool {
	if !a.HasFileSnapshot() || !other.HasFileSnapshot() {
		return false
	}
	if a.fileSnapshotDigest == invalidatedFileSnapshotDigest || other.fileSnapshotDigest == invalidatedFileSnapshotDigest {
		return false
	}
	return a.fileSnapshotDigest == other.fileSnapshotDigest && a.fileSnapshotPath == other.fileSnapshotPath
}

// FileSnapshotMatchesDisk reports whether the backing file on disk still
// exists, is readable, and matches the canonical digest observed when this
// snapshot was synthesized.
func (a *Auth) FileSnapshotMatchesDisk() bool {
	if !a.HasFileSnapshot() {
		return true
	}
	path := a.FileSnapshotPath()
	if path == "" {
		return false
	}
	data, errRead := readAuthSnapshotFileFunc(path)
	if errRead != nil || len(data) == 0 {
		return false
	}
	return canonicalAuthFileDigest(data) == a.fileSnapshotDigest
}

const (
	AttributeAuthIndexSeed   = "auth_index_seed"
	AttributePluginVirtual   = "plugin_virtual"
	AttributeVirtualSource   = "virtual_source"
	pluginVirtualAttrEnabled = "true"
)

// MarkPluginVirtualAuth marks an auth that was expanded from a plugin-owned source file.
func MarkPluginVirtualAuth(auth *Auth, sourcePath string, ordinal int) {
	if auth == nil {
		return
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes[AttributePluginVirtual] = pluginVirtualAttrEnabled
	sourcePath = strings.TrimSpace(sourcePath)
	if sourcePath != "" {
		auth.Attributes[AttributeVirtualSource] = sourcePath
	}
	seedID := strings.TrimSpace(auth.ID)
	if seedID == "" {
		seedID = strings.TrimSpace(auth.FileName)
	}
	if seedID == "" {
		seedID = strconv.Itoa(ordinal)
	}
	auth.Attributes[AttributeAuthIndexSeed] = strings.Join([]string{
		strings.ToLower(strings.TrimSpace(auth.Provider)),
		sourcePath,
		seedID,
		strconv.Itoa(ordinal),
	}, "|")
}

// IsPluginVirtualAuth reports whether an auth was expanded from a plugin-owned source file.
func IsPluginVirtualAuth(auth *Auth) bool {
	if auth == nil || len(auth.Attributes) == 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes[AttributePluginVirtual]), pluginVirtualAttrEnabled)
}

const (
	recentRequestBucketSeconds int64 = 10 * 60
	recentRequestBucketCount         = 20
)

type recentRequestBucket struct {
	bucketID int64
	success  int64
	failed   int64
}

type recentRequestRing struct {
	buckets [recentRequestBucketCount]recentRequestBucket
}

type RecentRequestBucket struct {
	Time    string `json:"time"`
	Success int64  `json:"success"`
	Failed  int64  `json:"failed"`
}

// QuotaState contains limiter tracking data for a credential.
type QuotaState struct {
	// Exceeded indicates the credential recently hit a quota error.
	Exceeded bool `json:"exceeded"`
	// Reason provides an optional provider specific human readable description.
	Reason string `json:"reason,omitempty"`
	// NextRecoverAt is when the credential may become available again.
	NextRecoverAt time.Time `json:"next_recover_at"`
	// BackoffLevel stores the progressive cooldown exponent used for rate limits.
	BackoffLevel int `json:"backoff_level,omitempty"`
	// ObservedAt is the time the current Signals snapshot was observed.
	ObservedAt time.Time `json:"observed_at,omitempty"`
	// Signals stores bounded, provider-specific quota watermark values observed
	// from upstream response headers or websocket quota events. It is a snapshot
	// of one upstream response, not an accumulation across responses, so an
	// expired watermark cannot linger after the response that produced it.
	// Cooldown transitions must use applyCooldownFields so they cannot replace
	// this snapshot.
	Signals map[string]string `json:"signals,omitempty"`
	// cooldownSignals retains rejected quota headers captured when the active
	// cooldown was recorded so out-of-order completions cannot overwrite them.
	cooldownSignals   map[string]string
	cooldownEvaluated bool
}

// Clone returns an independent copy of the quota state.
func (q QuotaState) Clone() QuotaState {
	copyQuota := q
	if len(q.Signals) > 0 {
		copyQuota.Signals = make(map[string]string, len(q.Signals))
		for key, value := range q.Signals {
			copyQuota.Signals[key] = value
		}
	}
	if len(q.cooldownSignals) > 0 {
		copyQuota.cooldownSignals = make(map[string]string, len(q.cooldownSignals))
		for key, value := range q.cooldownSignals {
			copyQuota.cooldownSignals[key] = value
		}
	}
	return copyQuota
}

// ModelState captures the execution state for a specific model under an auth entry.
type ModelState struct {
	// Status reflects the lifecycle status for this model.
	Status Status `json:"status"`
	// StatusMessage provides an optional short description of the status.
	StatusMessage string `json:"status_message,omitempty"`
	// Unavailable mirrors whether the model is temporarily blocked for retries.
	Unavailable bool `json:"unavailable"`
	// NextRetryAfter defines the per-model retry time.
	NextRetryAfter time.Time `json:"next_retry_after"`
	// LastError records the latest error observed for this model.
	LastError *Error `json:"last_error,omitempty"`
	// Quota retains quota information if this model hit rate limits.
	Quota QuotaState `json:"quota"`
	// UpdatedAt tracks the last update timestamp for this model state.
	UpdatedAt time.Time `json:"updated_at"`
	// cooldownRecordedSeq is the execution sequence watermark captured when
	// the current model cooldown was recorded. Successes from executions
	// stamped at or below it were dispatched before the cooldown existed and
	// must not clear it. Runtime only: zero after restart so restored
	// cooldowns can still be cleared by any success.
	cooldownRecordedSeq     uint64    `json:"-"`
	forceCooldownUntil      time.Time `json:"-"`
	quotaForceCooldownUntil time.Time `json:"-"`
	nonQuotaCooldownUntil   time.Time `json:"-"`
	forceCooldownSeeded     bool      `json:"-"`
	// credentialQuotaShadow holds this model's independent (own-failure)
	// cooldown layer while the outer fields present the auth-level
	// credential quota propagated over it, so quota restoration can drop
	// only the propagated layer and reinstate precisely what the model's
	// own failures justify (issue #6690). It is nil when no independent
	// live block exists beneath an outer credential_quota label. Persisted
	// via CooldownStateRecord.IndependentState (unexported fields are
	// invisible to JSON, so the record owns the serialized form).
	credentialQuotaShadow *ModelState `toml:"credential_quota_shadow,omitempty"`
	// credentialQuotaPropagated marks that credential-quota propagation has
	// already wrapped this state, distinguishing "no independent block"
	// from "not yet propagated" so repeated propagation never mistakes its
	// own earlier layer for an independent block. Persisted via
	// CooldownStateRecord.CredentialQuotaPropagated across restarts,
	// including for shadow-less reporting models.
	credentialQuotaPropagated bool `toml:"credential_quota_propagated,omitempty"`
}

func recentRequestBucketID(now time.Time) int64 {
	if now.IsZero() {
		return 0
	}
	return now.Unix() / recentRequestBucketSeconds
}

func recentRequestBucketIndex(bucketID int64) int {
	mod := bucketID % int64(recentRequestBucketCount)
	if mod < 0 {
		mod += int64(recentRequestBucketCount)
	}
	return int(mod)
}

func formatRecentRequestBucketLabel(bucketID int64) string {
	start := time.Unix(bucketID*recentRequestBucketSeconds, 0).In(time.Local)
	end := start.Add(time.Duration(recentRequestBucketSeconds) * time.Second)
	return start.Format("15:04") + "-" + end.Format("15:04")
}

func (a *Auth) recordRecentRequest(now time.Time, success bool) {
	if a == nil {
		return
	}
	bucketID := recentRequestBucketID(now)
	idx := recentRequestBucketIndex(bucketID)
	bucket := &a.recentRequests.buckets[idx]
	if bucket.bucketID != bucketID {
		bucket.bucketID = bucketID
		bucket.success = 0
		bucket.failed = 0
	}
	if success {
		bucket.success++
		return
	}
	bucket.failed++
}

func (a *Auth) RecentRequestsSnapshot(now time.Time) []RecentRequestBucket {
	out := make([]RecentRequestBucket, 0, recentRequestBucketCount)
	if a == nil {
		return out
	}

	currentBucketID := recentRequestBucketID(now)
	for i := recentRequestBucketCount - 1; i >= 0; i-- {
		bucketID := currentBucketID - int64(i)
		idx := recentRequestBucketIndex(bucketID)
		bucket := a.recentRequests.buckets[idx]
		entry := RecentRequestBucket{
			Time: formatRecentRequestBucketLabel(bucketID),
		}
		if bucket.bucketID == bucketID {
			entry.Success = bucket.success
			entry.Failed = bucket.failed
		}
		out = append(out, entry)
	}

	return out
}

// ActiveCopilotCatalog selects the account snapshot or the pre-discovery catalog.
// A known empty, expired or revoked account directory never reopens preset routes.
func (a *Auth) ActiveCopilotCatalog(now time.Time) *copilot.Catalog {
	if a == nil || a.Disabled || a.Status == StatusDisabled {
		return nil
	}
	if a.CopilotCatalog != nil {
		return a.CopilotCatalog.Active(now)
	}
	base, _ := a.Metadata["base_url"].(string)
	if !copilot.TrustedAPI(base) || !a.HasValidAccessToken(now) || a.RejectedAccessToken != "" && a.RejectedAccessToken == authAccessToken(a) {
		return nil
	}
	return copilot.PresetCatalog
}

// Clone shallow copies the Auth structure, duplicating maps to avoid accidental mutation.
func (a *Auth) Clone() *Auth {
	if a == nil {
		return nil
	}
	copyAuth := *a
	copyAuth.Quota = a.Quota.Clone()
	if a.LastError != nil {
		copyAuth.LastError = a.LastError.Clone()
	}
	if a.RefreshError != nil {
		copyAuth.RefreshError = a.RefreshError.Clone()
	}
	if a.nonAuthCredentialLastError != nil {
		copyAuth.nonAuthCredentialLastError = a.nonAuthCredentialLastError.Clone()
	}
	if a.Attributes != nil {
		copyAuth.Attributes = make(map[string]string, len(a.Attributes))
		for key, value := range a.Attributes {
			copyAuth.Attributes[key] = value
		}
	}
	// MERGE-DECISION: 采上游 ProxyConnectionPool 克隆；Metadata 深拷贝交给下方共享 cloneMetadataMap（cloneMetadataValue 递归深拷贝已覆盖 fork account_scheduling 隔离需求），弃 fork 手动块避免重复克隆
	if a.ProxyConnectionPool != nil {
		copyAuth.ProxyConnectionPool = a.ProxyConnectionPool.Clone()
	}
	if a.Metadata != nil {
		copyAuth.Metadata = cloneMetadataMap(a.Metadata)
	}
	if a.ModelStates != nil {
		copyAuth.ModelStates = make(map[string]*ModelState, len(a.ModelStates))
		for key, state := range a.ModelStates {
			copyAuth.ModelStates[key] = state.Clone()
		}
	}
	copyAuth.Runtime = a.Runtime
	// quarantineStateAt and reauthLockStateAt are plain value copies (like
	// LastRefreshedAt): they must survive Clone unchanged so an internal re-clone
	// within the same request (e.g. syncAuthManagedHeaderState) does not lose the
	// freshness signals preserveQuarantineFieldsOnStaleWriteback /
	// preserveReauthLockFieldsOnStaleWriteback rely on, and so the background
	// quota poll's manager.List() clone carries the live entry's freshness clock
	// at List() time. Both are carried by the `copyAuth := *a` struct copy above;
	// see their field comments.
	return &copyAuth
}

// MERGE-DECISION: keep-both — 保 fork deepCopyMetadataValue（account_scheduling_preview.go 仍用）+ 上游 ProxyConnectionPoolOverride/cloneMetadataValue/cloneMetadataMap
// deepCopyMetadataValue recursively duplicates the mutable containers
// (map[string]any, map[string]string, []any) reachable from v so the returned
// value shares no map/slice backing store with the original. Scalar values
// (strings, numbers, bools, time.Time, ...) are returned unchanged since they
// are safe to share by value. Auth.Clone uses it to give each clone its own copy
// of the in-place-mutated account_scheduling object (see the concurrency note in
// Clone); it is deliberately generic/recursive so a future nested sub-object
// inside account_scheduling is isolated too, and so both the map[string]any shape
// (persisted-then-reloaded from JSON, and the shape setAccountSchedulingValue
// writes) and any rebuilt map[string]string shape are handled.
func deepCopyMetadataValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, val := range typed {
			out[k] = deepCopyMetadataValue(val)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(typed))
		for k, val := range typed {
			out[k] = val
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, val := range typed {
			out[i] = deepCopyMetadataValue(val)
		}
		return out
	default:
		return v
	}
}

// ProxyConnectionPoolOverride holds the per-api-key connection-pool settings.
// Omitted fields fall back to the pool defaults (300s idle, 2 idle per host).
type ProxyConnectionPoolOverride struct {
	Enabled             *bool  `json:"enabled,omitempty"`
	IdleConnTimeout     string `json:"idle-conn-timeout,omitempty"`
	MaxIdleConnsPerHost *int   `json:"max-idle-conns-per-host,omitempty"`
}

// Clone deep copies the override so auth snapshots never share mutable state.
func (o *ProxyConnectionPoolOverride) seedKey() string {
	if o == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("pool:")
	if o.Enabled != nil {
		b.WriteString(strconv.FormatBool(*o.Enabled))
	}
	b.WriteByte(0)
	b.WriteString(strings.TrimSpace(o.IdleConnTimeout))
	b.WriteByte(0)
	if o.MaxIdleConnsPerHost != nil {
		b.WriteString(strconv.Itoa(*o.MaxIdleConnsPerHost))
	}
	return b.String()
}

func (o *ProxyConnectionPoolOverride) Clone() *ProxyConnectionPoolOverride {
	if o == nil {
		return nil
	}
	out := &ProxyConnectionPoolOverride{IdleConnTimeout: o.IdleConnTimeout}
	if o.Enabled != nil {
		enabled := *o.Enabled
		out.Enabled = &enabled
	}
	if o.MaxIdleConnsPerHost != nil {
		maxIdle := *o.MaxIdleConnsPerHost
		out.MaxIdleConnsPerHost = &maxIdle
	}
	return out
}

func cloneMetadataValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneMetadataMap(typed)
	case []string:
		s := make([]string, len(typed))
		copy(s, typed)
		return s
	case []any:
		s := make([]any, len(typed))
		for i, item := range typed {
			s[i] = cloneMetadataValue(item)
		}
		return s
	default:
		return value
	}
}

func cloneMetadataMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for key, value := range src {
		dst[key] = cloneMetadataValue(value)
	}
	return dst
}

func stableAuthIndex(seed string) string {
	seed = strings.TrimSpace(seed)
	if seed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:8])
}

// OAuthGrantFingerprint computes a SHA-256 fingerprint of an OAuth grant's tokens and account identity.
func OAuthGrantFingerprint(accessToken, refreshToken, email, accountID string) string {
	accessToken = strings.TrimSpace(accessToken)
	refreshToken = strings.TrimSpace(refreshToken)
	email = strings.ToLower(strings.TrimSpace(email))
	accountID = strings.ToLower(strings.TrimSpace(accountID))
	if accessToken == "" && refreshToken == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(accessToken + "\x00" + refreshToken + "\x00" + email + "\x00" + accountID))
	return hex.EncodeToString(sum[:])
}

// AuthGrantFingerprint computes a SHA-256 fingerprint of the credential's token grant and account identity.
func AuthGrantFingerprint(a *Auth) string {
	if a == nil {
		return ""
	}
	accessToken := authOuterAccessToken(a)
	if accessToken == "" {
		accessToken = authAccessToken(a)
	}
	if accessToken == "" {
		accessToken = authMetadataString(a, "api_key")
	}
	if accessToken == "" && a.Attributes != nil {
		accessToken = strings.TrimSpace(a.Attributes["api_key"])
	}
	if accessToken == "" {
		accessToken = authMetadataString(a, "session_token")
	}
	if accessToken == "" && a.Attributes != nil {
		accessToken = strings.TrimSpace(a.Attributes["session_token"])
	}
	refreshToken := authRefreshToken(a)
	email := authMetadataString(a, "email")
	if email == "" && a.Attributes != nil {
		email = strings.TrimSpace(a.Attributes["email"])
	}
	accountID := authMetadataString(a, "account_id")
	if accountID == "" && a.Attributes != nil {
		accountID = strings.TrimSpace(a.Attributes["account_id"])
	}
	return OAuthGrantFingerprint(accessToken, refreshToken, email, accountID)
}

func (a *Auth) indexSeed() string {
	if a == nil {
		return ""
	}

	if a.Attributes != nil {
		if seed := strings.TrimSpace(a.Attributes[AttributeAuthIndexSeed]); seed != "" {
			return AttributeAuthIndexSeed + ":" + seed
		}
	}

	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	compatName := ""
	baseURL := ""
	apiKey := ""
	filePath := ""
	if a.Attributes != nil {
		compatName = strings.TrimSpace(a.Attributes["compat_name"])
		baseURL = strings.TrimSpace(a.Attributes["base_url"])
		apiKey = strings.TrimSpace(a.Attributes["api_key"])
		filePath = strings.TrimSpace(a.Attributes["path"])
		if filePath == "" {
			filePath = strings.TrimSpace(a.Attributes["source"])
		}
	}

	if filePath == "" {
		filePath = strings.TrimSpace(a.FileName)
	}
	if filePath == "" {
		filePath = strings.TrimSpace(a.ID)
	}

	if filePath != "" && strings.HasSuffix(strings.ToLower(filePath), ".json") {
		abs, errAbs := filepath.Abs(filePath)
		if errAbs == nil && strings.TrimSpace(abs) != "" {
			filePath = abs
		}
		filePath = filepath.Clean(filePath)

		authType := ""
		if a.Metadata != nil {
			if rawType, ok := a.Metadata["type"].(string); ok {
				authType = strings.TrimSpace(rawType)
			}
		}
		if authType == "" {
			authType = strings.TrimSpace(provider)
		}
		authType = strings.ToLower(strings.TrimSpace(authType))
		if authType != "" {
			return authType + ":" + filePath
		}
	}

	apiPrefix := ""
	if apiKey != "" {
		switch {
		case compatName != "" || strings.EqualFold(provider, "openai-compatibility"):
			apiPrefix = "openai-compatibility"
		case strings.EqualFold(provider, "gemini"):
			apiPrefix = "gemini-api-key"
		case strings.EqualFold(provider, "gemini-interactions"):
			apiPrefix = "interactions-api-key"
		case strings.EqualFold(provider, "codex"):
			apiPrefix = "codex-api-key"
		case strings.EqualFold(provider, "xai"):
			apiPrefix = "xai-api-key"
		case strings.EqualFold(provider, "claude"):
			apiPrefix = "claude-api-key"
		case strings.EqualFold(provider, "meta"):
			apiPrefix = "meta-api-key"
		}
	}
	if apiPrefix != "" {
		seed := apiPrefix + ":" + strings.TrimSpace(baseURL) + "+" + strings.TrimSpace(apiKey)
		if poolSeed := a.ProxyConnectionPool.seedKey(); poolSeed != "" {
			seed += "\x00" + poolSeed
		}
		return seed
	}

	if id := strings.TrimSpace(a.ID); id != "" {
		return "id:" + id
	}

	return ""
}

// EnsureIndex returns a stable index derived from the auth file name or credential identity.
func (a *Auth) EnsureIndex() string {
	if a == nil {
		return ""
	}
	if existingIndex := strings.TrimSpace(a.Index); existingIndex != "" {
		a.Index = existingIndex
		a.indexAssigned = true
		return existingIndex
	}

	seed := a.indexSeed()
	if seed == "" {
		return ""
	}

	idx := stableAuthIndex(seed)
	a.Index = idx
	a.indexAssigned = true
	return idx
}

// Clone duplicates a model state including nested error details.
func (m *ModelState) Clone() *ModelState {
	if m == nil {
		return nil
	}
	copyState := *m
	copyState.Quota = m.Quota.Clone()
	if m.LastError != nil {
		copyState.LastError = m.LastError.Clone()
	}
	if m.credentialQuotaShadow != nil {
		copyState.credentialQuotaShadow = m.credentialQuotaShadow.cloneShallow()
	}
	return &copyState
}

// cloneShallow copies a shadow state one level deep; shadows never nest.
func (m *ModelState) cloneShallow() *ModelState {
	if m == nil {
		return nil
	}
	copyState := *m
	copyState.Quota = m.Quota.Clone()
	copyState.credentialQuotaShadow = nil
	if m.LastError != nil {
		copyState.LastError = m.LastError.Clone()
	}
	return &copyState
}

func (a *Auth) ProxyInfo() string {
	if a == nil {
		return ""
	}
	proxyStr := strings.TrimSpace(a.ProxyURL)
	if proxyStr == "" {
		return ""
	}
	if idx := strings.Index(proxyStr, "://"); idx > 0 {
		return "via " + proxyStr[:idx] + " proxy"
	}
	return "via proxy"
}

// DisableCoolingOverride returns the auth-scoped disable_cooling override when present.
// The value is read from metadata key "disable_cooling" (or legacy "disable-cooling").
// The second return value distinguishes explicit false from an absent override.
func (a *Auth) DisableCoolingOverride() (bool, bool) {
	if a == nil || a.Metadata == nil {
		return false, false
	}
	if val, ok := a.Metadata["disable_cooling"]; ok {
		if parsed, okParse := parseBoolAny(val); okParse {
			return parsed, true
		}
	}
	if val, ok := a.Metadata["disable-cooling"]; ok {
		if parsed, okParse := parseBoolAny(val); okParse {
			return parsed, true
		}
	}
	return false, false
}

// RefreshDisabled reports whether credential refresh is explicitly disabled for this auth.
// It is intended for access-token-only test/migration records where using a refresh token
// would conflict with another runtime holding the same account.
func (a *Auth) RefreshDisabled() bool {
	if a == nil {
		return false
	}
	if refreshDisabledFromMetadata(a.Metadata) {
		return true
	}
	if len(a.Attributes) > 0 {
		for _, key := range []string{"refresh_disabled", "disable_refresh", "auto_refresh_disabled"} {
			if parsed, ok := parseBoolAny(a.Attributes[key]); ok && parsed {
				return true
			}
		}
		for _, key := range []string{"refresh_enabled", "auto_refresh", "auto_refresh_enabled"} {
			if parsed, ok := parseBoolAny(a.Attributes[key]); ok && !parsed {
				return true
			}
		}
	}
	return false
}

// SubscriptionPlanType returns the best-known subscription plan recorded on an
// auth entry. It accepts both canonical metadata (plan_type) and nested provider
// profile/quota shapes so every model capability gate reads the same signal.
func (a *Auth) SubscriptionPlanType() string {
	if a == nil {
		return ""
	}
	if plan := subscriptionPlanTypeFromMetadata(a.Metadata); plan != "" {
		return plan
	}
	if len(a.Attributes) > 0 {
		for _, key := range []string{"plan_type", "planType", "subscription_tier", "subscriptionTier", "chatgpt_plan_type", "chatgptPlanType"} {
			if plan := normalizeSubscriptionPlanSignal(a.Attributes[key]); plan != "" {
				return plan
			}
		}
	}
	return ""
}

func subscriptionPlanTypeFromMetadata(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	for _, key := range []string{"plan_type", "planType", "subscription_tier", "subscriptionTier", "chatgpt_plan_type", "chatgptPlanType"} {
		if plan := normalizeSubscriptionPlanSignal(meta[key]); plan != "" {
			return plan
		}
	}
	if hasTruthyMetadataKeyDeep(meta, "has_claude_max", "hasClaudeMax", "has_max", "hasMax", "is_max", "isMax", "max") {
		return "max"
	}
	if hasTruthyMetadataKeyDeep(meta, "has_claude_pro", "hasClaudePro", "has_pro", "hasPro", "is_pro", "isPro", "pro") {
		return "pro"
	}
	for key, value := range meta {
		if metadataKeyMayContainPlanType(key) {
			if plan := normalizeSubscriptionPlanSignal(value); plan != "" {
				return plan
			}
		}
		if nested, ok := metadataObject(value); ok {
			if plan := subscriptionPlanTypeFromMetadata(nested); plan != "" {
				return plan
			}
		}
		if list, ok := value.([]any); ok {
			for _, item := range list {
				if nested, ok := metadataObject(item); ok {
					if plan := subscriptionPlanTypeFromMetadata(nested); plan != "" {
						return plan
					}
				}
			}
		}
	}
	return ""
}

func metadataKeyMayContainPlanType(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	for _, marker := range []string{"plan", "tier", "subscription", "account_type", "entitlement"} {
		if strings.Contains(normalized, marker) {
			return true
		}
	}
	return false
}

func normalizeSubscriptionPlanSignal(raw any) string {
	switch value := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return ""
		}
		normalized := strings.ToLower(strings.NewReplacer("_", "-", " ", "-").Replace(trimmed))
		for _, marker := range []string{"max", "pro", "plus", "team", "business", "enterprise", "free", "go"} {
			if strings.Contains(normalized, marker) {
				return trimmed
			}
		}
		return ""
	case json.Number:
		return ""
	default:
		return ""
	}
}

func hasTruthyMetadataKeyDeep(meta map[string]any, keys ...string) bool {
	if hasTruthyMetadataKey(meta, keys...) {
		return true
	}
	for _, value := range meta {
		if nested, ok := metadataObject(value); ok {
			if hasTruthyMetadataKeyDeep(nested, keys...) {
				return true
			}
			continue
		}
		if list, ok := value.([]any); ok {
			for _, item := range list {
				if nested, ok := metadataObject(item); ok && hasTruthyMetadataKeyDeep(nested, keys...) {
					return true
				}
			}
		}
	}
	return false
}

func hasTruthyMetadataKey(meta map[string]any, keys ...string) bool {
	if len(meta) == 0 {
		return false
	}
	wanted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		wanted[compactMetadataKey(key)] = struct{}{}
	}
	for key, value := range meta {
		if _, ok := wanted[compactMetadataKey(key)]; ok {
			if parsed, okParse := parseBoolAny(value); okParse && parsed {
				return true
			}
		}
	}
	return false
}

func compactMetadataKey(key string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(strings.TrimSpace(key)))
}

func refreshDisabledFromMetadata(meta map[string]any) bool {
	if len(meta) == 0 {
		return false
	}
	if isReauthRequiredMetadata(meta) {
		return true
	}
	for _, key := range []string{"refresh_disabled", "disable_refresh", "auto_refresh_disabled"} {
		if parsed, ok := parseBoolAny(meta[key]); ok && parsed {
			return true
		}
	}
	for _, key := range []string{"refresh_enabled", "auto_refresh", "auto_refresh_enabled"} {
		if parsed, ok := parseBoolAny(meta[key]); ok && !parsed {
			return true
		}
	}
	if settings, ok := metadataObject(meta["account_settings"]); ok {
		for _, key := range []string{"refresh_disabled", "disable_refresh", "auto_refresh_disabled"} {
			if parsed, okParse := parseBoolAny(settings[key]); okParse && parsed {
				return true
			}
		}
		for _, key := range []string{"refresh_enabled", "auto_refresh", "auto_refresh_enabled"} {
			if parsed, okParse := parseBoolAny(settings[key]); okParse && !parsed {
				return true
			}
		}
	}
	return false
}

const refreshReauthRequiredMessage = "refresh token was already used; sign in again to reconnect this account"

// refreshReauthRequiredGenericMessage is the sanitized message persisted when a
// refresh token is rejected as invalid/expired/revoked (e.g. provider returns
// OAuth invalid_grant) rather than specifically reused. It never echoes the raw
// provider body so tokens cannot leak into auth files or the management UI.
const refreshReauthRequiredGenericMessage = "refresh token is no longer valid; sign in again to reconnect this account"

// CredentialUnauthorizedReauthCode is the sanitized terminal reauth error code
// persisted when a NON-serving probe (the background quota/profile refresh in
// internal/api/handlers/management/quota_snapshots.go, or the serving-independent
// farm liveness probe) confirms a credential is unauthorized (HTTP 401/403
// credential unauthorized). It is distinct from the refresh-loop codes
// (refresh_token_reused / invalid_grant) so diagnostics can tell "a background
// probe found this credential revoked" apart from "a refresh call was rejected",
// while sharing the exact same authoritative reauth-required lock so the
// management UI treats it identically (red, refresh disabled, needs reauth).
const CredentialUnauthorizedReauthCode = "credential_unauthorized"

// credentialUnauthorizedReauthMessage is the sanitized, user-facing message
// persisted for a probe-confirmed credential-unauthorized lock. It never echoes
// the raw provider body.
const credentialUnauthorizedReauthMessage = "credential rejected as unauthorized by a background liveness probe; sign in again to reconnect this account"

func isReauthRequiredMetadata(meta map[string]any) bool {
	if len(meta) == 0 {
		return false
	}
	if parsed, ok := parseBoolAny(meta["reauth_required"]); ok && parsed {
		return true
	}
	for _, key := range []string{"refresh_status", "refresh_error_code", "refresh_disabled_reason"} {
		if value, ok := meta[key].(string); ok && strings.EqualFold(strings.TrimSpace(value), "reauth_required") {
			return true
		}
	}
	return false
}

// IsReauthRequiredMetadata reports whether the supplied metadata carries the
// terminal reauth-required lock written by markRefreshReauthRequiredWithReason
// (reauth_required / refresh_status / refresh_error_code / refresh_disabled_reason
// == "reauth_required"). It is exported so callers outside this package (e.g.
// the management API's re-auth save path) can distinguish an automatic
// refresh-failure lock from an operator's explicit account_settings.refresh_enabled
// = false, which does not set any of these keys.
func IsReauthRequiredMetadata(meta map[string]any) bool {
	return isReauthRequiredMetadata(meta)
}

func isRefreshTokenReuseError(err error) bool {
	if err == nil {
		return false
	}
	raw := strings.ToLower(err.Error())
	if raw == "" {
		return false
	}
	normalized := strings.NewReplacer("-", "_", " ", "_").Replace(raw)
	if strings.Contains(normalized, "refresh_token_reused") || strings.Contains(normalized, "refresh_token_reuse") || strings.Contains(normalized, "refresh_token_already_used") {
		return true
	}
	return strings.Contains(normalized, "refresh") && strings.Contains(normalized, "already") && (strings.Contains(normalized, "used") || strings.Contains(normalized, "reuse"))
}

// IsRefreshTokenReuseError reports whether a provider refresh error means the
// refresh token has already been rotated and this credential needs reauth.
func IsRefreshTokenReuseError(err error) bool {
	return isRefreshTokenReuseError(err)
}

// terminalRefreshAuthError reports whether a provider refresh error is terminal,
// meaning the refresh token can no longer be exchanged and the credential needs
// the operator to authenticate again. It returns a fixed, sanitized error code
// for diagnostics (never the raw provider body, which may embed token material).
//
// Rationale (no Anthropic/Claude public docs exist for refresh-token rotation):
//   - RFC 6749 §5.2 defines OAuth invalid_grant for a refresh request as the
//     refresh token being invalid / expired / revoked / reused. None of these
//     are recoverable by retrying the same token.
//   - RFC 9700 §4.14 recommends refresh-token rotation with replay detection,
//     where re-submitting a rotated-out token can revoke the whole token family.
//     So retrying a terminal token is not just useless, it can make recovery
//     strictly harder.
//
// This is only ever called on a refresh-call error, so a bare invalid_grant is
// itself terminal. The reuse signatures handled by isRefreshTokenReuseError are
// a subset and keep their dedicated code for backward compatibility.
func terminalRefreshAuthError(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	if isRefreshTokenReuseError(err) {
		return "refresh_token_reused", true
	}
	raw := strings.ToLower(err.Error())
	if raw == "" {
		return "", false
	}
	normalized := strings.NewReplacer("-", "_", " ", "_").Replace(raw)
	if strings.Contains(normalized, "invalid_grant") {
		return "invalid_grant", true
	}
	return "", false
}

// IsTerminalRefreshAuthError reports whether a provider refresh error is
// terminal and the credential must be re-authenticated rather than retried.
func IsTerminalRefreshAuthError(err error) bool {
	_, terminal := terminalRefreshAuthError(err)
	return terminal
}

// Terminal refresh failure classification labels used for structured
// diagnostics (see #164). These are derived purely from the already-computed
// terminalRefreshAuthError code, never from a fresh signal, so they stay
// consistent with the persisted refresh_error_code metadata.
const (
	// classConcurrentReuseRace marks a refresh_token_reused terminal failure:
	// per RFC 9700 §4.14 this is the rotation-replay/race signal for
	// single-use refresh tokens (e.g. two processes refreshing the same
	// credential concurrently, or a retried request after rotation).
	classConcurrentReuseRace = "concurrent_reuse_race"
	// classExpiredOrRevokedGeneric marks a bare invalid_grant terminal
	// failure not recognized as a reuse signature. RFC 6749 §5.2 defines
	// invalid_grant ambiguously (expired/revoked/invalid); no Anthropic
	// public doc distinguishes them, so this label intentionally does not
	// claim more precision than the upstream response provides.
	classExpiredOrRevokedGeneric = "expired_or_revoked_generic"
	// classUnknownTerminal is a defensive fallback for any future terminal
	// code that isn't one of the two recognized above.
	classUnknownTerminal = "unknown_terminal"
)

// classifyTerminalRefreshFailure derives a coarse, human-legible diagnostic
// label from the sanitized terminal refresh error code already computed by
// terminalRefreshAuthError. It never inspects the raw error string itself so
// it cannot introduce a new, undocumented distinction.
func classifyTerminalRefreshFailure(code string) string {
	switch code {
	case "refresh_token_reused":
		return classConcurrentReuseRace
	case "invalid_grant":
		return classExpiredOrRevokedGeneric
	case CredentialUnauthorizedReauthCode:
		// A background probe (quota/profile or liveness) confirmed the credential
		// itself is unauthorized. Reuse the same "revoked/expired" bucket as a bare
		// invalid_grant: both mean the credential can no longer authenticate and
		// needs operator reauth, with no finer distinction claimed.
		return classExpiredOrRevokedGeneric
	default:
		return classUnknownTerminal
	}
}

// credentialFingerprint returns a short, irreversible fingerprint for a
// credential secret (e.g. a refresh token) so diagnostic logs and alerts can
// correlate the same physical credential across restarts/instances without
// ever exposing the plaintext value. Returns "" for an empty secret.
//
// The returned digest is intentionally truncated (first 16 hex chars of a
// SHA-256 sum, i.e. 64 bits) — enough to correlate occurrences of the same
// token without materially aiding an offline guess of the original secret.
func credentialFingerprint(secret string) string {
	if secret == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])[:16]
}

// refreshTokenFingerprintFromMetadata extracts a credentialFingerprint for
// the refresh token stored in auth metadata, if any. It only ever reads the
// value to hash it; the plaintext token is never returned or logged.
func refreshTokenFingerprintFromMetadata(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	if token, ok := meta["refresh_token"].(string); ok {
		return credentialFingerprint(token)
	}
	return ""
}

var (
	processInstanceIDOnce sync.Once
	processInstanceIDVal  string
)

// processInstanceID returns a cheap, stable-for-the-process-lifetime
// identifier (hostname:pid) used to distinguish which running instance
// observed a diagnostic event when multiple processes share the same auth
// store. It intentionally avoids introducing new persisted state.
func processInstanceID() string {
	processInstanceIDOnce.Do(func() {
		host, err := os.Hostname()
		if err != nil || host == "" {
			host = "unknown-host"
		}
		processInstanceIDVal = host + ":" + strconv.Itoa(os.Getpid())
	})
	return processInstanceIDVal
}

// anthropicReauthEndpointPath is the existing management API route that
// generates a fresh Anthropic OAuth authorization URL scoped to a single
// existing Claude auth record (see internal/api/handlers/management ->
// RequestAnthropicToken, registered at GET /v0/management/anthropic-auth-url).
// It is kept as a relative path (no host/scheme) because this package has no
// knowledge of the operator-facing external host/port the management API is
// actually served on (only the management package computes that, via
// managementCallbackURL); the operator (or the caller of this log line) is
// expected to prefix it with the reachable management base URL.
const anthropicReauthEndpointPath = "/v0/management/anthropic-auth-url"

// reauthAlertURL builds the copy-pasteable relative path (path+query only,
// see anthropicReauthEndpointPath) for the existing "generate a fresh
// Anthropic OAuth authorization URL for this exact auth record" management
// endpoint. It is only meaningful for the "claude" provider today (the only
// provider with a name-scoped anthropic-auth-url route); callers should not
// emit it for other providers. The id is URL-escaped since auth IDs may
// contain characters (spaces, punctuation from an operator label) that are
// not valid in a raw query string.
func reauthAlertURL(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	return anthropicReauthEndpointPath + "?auth_name=" + url.QueryEscape(id)
}

// ReauthAlertURL is the exported form of reauthAlertURL so callers outside
// this package (e.g. the management API's auth-file listing) can surface the
// same relative reauth-URL-generation endpoint path without duplicating the
// query-escaping/endpoint-path logic. See reauthAlertURL for details.
func ReauthAlertURL(id string) string {
	return reauthAlertURL(id)
}

// reauthMessageForCode returns the sanitized, user-facing message persisted for
// a given terminal refresh error code.
func reauthMessageForCode(code string) string {
	switch code {
	case "refresh_token_reused":
		return refreshReauthRequiredMessage
	case CredentialUnauthorizedReauthCode:
		return credentialUnauthorizedReauthMessage
	default:
		return refreshReauthRequiredGenericMessage
	}
}

func (a *Auth) markRefreshReauthRequired(now time.Time) {
	a.markRefreshReauthRequiredWithReason(now, "refresh_token_reused")
}

// markRefreshReauthRequiredWithReason records the terminal reauth-required state
// using the supplied sanitized error code (e.g. "refresh_token_reused" or
// "invalid_grant"). The persisted message is derived from the code and never
// contains the raw provider body.
func (a *Auth) markRefreshReauthRequiredWithReason(now time.Time, code string) {
	if a == nil {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	if strings.TrimSpace(code) == "" {
		code = "refresh_token_reused"
	}
	message := reauthMessageForCode(code)
	if a.Metadata == nil {
		a.Metadata = make(map[string]any)
	}
	a.Metadata["refresh_disabled"] = true
	a.Metadata["refresh_status"] = "reauth_required"
	a.Metadata["refresh_error_code"] = code
	a.Metadata["refresh_disabled_reason"] = "reauth_required"
	a.Metadata["reauth_required"] = true
	a.Metadata["refresh_disabled_at"] = now.UTC().Format(time.RFC3339)
	a.Metadata["last_refresh_error"] = message
	a.NextRefreshAfter = time.Time{}
	a.Status = StatusError
	a.StatusMessage = "reauth_required"
	a.LastError = &Error{
		Code:       "reauth_required",
		Message:    message,
		Retryable:  false,
		HTTPStatus: http.StatusUnauthorized,
	}
	a.UpdatedAt = now
	// Stamp the reauth-lock freshness clock so a stale write-back that predates
	// this lock can be detected and rejected by
	// preserveReauthLockFieldsOnStaleWriteback (parallel to markAutoQuarantine
	// stamping quarantineStateAt).
	a.reauthLockStateAt = now
}

// MarkRefreshReauthRequired persists the terminal state for a credential whose
// refresh token was already used by another refresh flow.
func (a *Auth) MarkRefreshReauthRequired(now time.Time) {
	a.markRefreshReauthRequired(now)
}

// MarkCredentialUnauthorized persists the authoritative terminal reauth-required
// lock for a credential a NON-serving probe confirmed is unauthorized (HTTP
// 401/403 credential unauthorized). It exists so the background quota/profile
// refresh (quota_snapshots.go) and the serving-independent farm liveness probe
// can escalate a confirmed revocation from a non-authoritative sub-field (e.g.
// quota_refresh_status) into the SAME authoritative reauth-required state that a
// terminal refresh-call failure writes — so the management UI reads the account
// as red/needs-reauth instead of silently green.
//
// It deliberately reuses markRefreshReauthRequiredWithReason verbatim (only the
// sanitized error code differs, CredentialUnauthorizedReauthCode): the persisted
// message is derived from the code and never contains the raw provider body, the
// refresh loop is short-circuited so a revoked token is never re-hammered
// (matching the "别重试死 token" invariant), and the lock is restored on load by
// ApplyReauthRequiredStateFromMetadata. Recovery is symmetric to a
// refresh-call lock: a completed reauth clears it (clearStaleReauthLockOnSave),
// and a subsequent successful probe may clear it too (the probe owns that call).
func (a *Auth) MarkCredentialUnauthorized(now time.Time) {
	a.markRefreshReauthRequiredWithReason(now, CredentialUnauthorizedReauthCode)
}

// IsCredentialUnauthorizedLock reports whether metadata carries the AUTOMATIC
// reauth-required lock specifically written by MarkCredentialUnauthorized (a
// background probe-confirmed credential-unauthorized), as opposed to a
// refresh-token-reuse / invalid_grant refresh lock or an operator's explicit
// refresh-disable. It is the discriminator the recovery path and the poller's
// re-probe-for-recovery gate use so a probe-set lock can be cleared/re-checked
// without ever touching the refresh-loop locks (which concern the refresh token,
// not the access-token credential a probe revalidates).
func IsCredentialUnauthorizedLock(meta map[string]any) bool {
	if !isReauthRequiredMetadata(meta) {
		return false
	}
	code, _ := meta["refresh_error_code"].(string)
	return code == CredentialUnauthorizedReauthCode
}

// ClearCredentialUnauthorized releases the lock MarkCredentialUnauthorized wrote,
// and ONLY that lock. It is the symmetric recovery counterpart: a single
// successful background probe (quota/profile refresh or the liveness probe)
// proves the credential is valid again and MUST reliably clear the authoritative
// red state so a recovered account is never pinned forever (review F1: the prior
// design's recovery was broken). It is a no-op unless the record currently
// carries the probe-set lock (IsCredentialUnauthorizedLock); it deliberately
// NEVER clears a refresh-token-reuse / invalid_grant lock (those concern the
// refresh token, which an access-token probe success does not revalidate) nor an
// operator's explicit refresh-disable. Returns whether it cleared anything.
func (a *Auth) ClearCredentialUnauthorized(now time.Time) bool {
	if a == nil || !IsCredentialUnauthorizedLock(a.Metadata) {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	for _, key := range []string{
		"refresh_disabled",
		"refresh_status",
		"refresh_error_code",
		"refresh_disabled_reason",
		"reauth_required",
		"refresh_disabled_at",
		"last_refresh_error",
	} {
		delete(a.Metadata, key)
	}
	if a.StatusMessage == "reauth_required" {
		a.StatusMessage = ""
	}
	if a.Status == StatusError {
		a.Status = StatusActive
	}
	a.Unavailable = false
	if a.LastError != nil && a.LastError.Code == "reauth_required" {
		a.LastError = nil
	}
	a.NextRefreshAfter = time.Time{}
	a.UpdatedAt = now
	// Stamp the reauth-lock freshness clock: this probe-success clear is the
	// account's authoritative, current reauth-lock intent, so a stale write-back
	// that predates it must not roll the clear back (see
	// preserveReauthLockFieldsOnStaleWriteback).
	a.reauthLockStateAt = now
	return true
}

// StampReauthLockState advances the in-memory reauth-lock freshness clock
// (reauthLockStateAt) to now. It exists so management-side recovery paths that
// clear the terminal reauth-required lock by deleting its Metadata keys directly
// -- clearAuthReauthRequiredLock / clearStaleReauthLockOnSave, which live in a
// package that cannot reach the unexported reauthLockStateAt field -- still move
// the freshness clock forward the same way markRefreshReauthRequiredWithReason
// (set) and ClearCredentialUnauthorized (probe-clear) do when they mutate the
// lock in this package. Without the stamp a completed re-auth's cleared record
// would keep an older clock than a concurrent stale quota-poll clone, and
// preserveReauthLockFieldsOnStaleWriteback would wrongly treat the recovery as
// the stale side. Mirrors Auth.ClearAutoQuarantine stamping quarantineStateAt via
// clearAutoQuarantine. Stamping on an authoritative clear even when the lock
// value did not actually change is deliberate and safe (the guard's own
// metadata-diff check means an idempotent stamp rolls nothing back); it keeps the
// freshness clock monotonic so a later stale write cannot win by comparison.
func (a *Auth) StampReauthLockState(now time.Time) {
	if a == nil {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	a.reauthLockStateAt = now
}

// ApplyReauthRequiredStateFromMetadata restores the terminal reauth-required
// lock written by markRefreshReauthRequiredWithReason from persisted metadata
// into the runtime Status/StatusMessage/Unavailable/LastError fields the
// selector and the management UI actually gate on. It is the read-back analogue
// of applyQuarantineStateFromMetadata (the auto-quarantine restore in
// internal/store/postgresstore.go and sdk/auth/filestore.go): without it a dead
// refresh token (reauth_required) is silently rebuilt as a fresh StatusActive
// credential every time the file watcher resynthesizes or the process restarts,
// producing a false-green account that keeps getting routed and 401-ing.
//
// Priority ordering (disabled > auto_quarantined > reauth_required > active):
// an operator Disabled flag and the automatic AutoQuarantined lock each own a
// stronger terminal Status and already force the record unavailable, so this is
// a deliberate no-op when either is set. It only ever promotes an otherwise
// active record to the error/unavailable state, so the three terminal locks
// never clobber one another's display Status.
//
// It is self-clearing by construction: it keys off the current metadata, so the
// instant a completed re-auth / successful refresh removes the lock keys (see
// clearAuthReauthRequiredLock in the management API), isReauthRequiredMetadata
// returns false, the guard returns, and the record loads back as active. There
// is no reverse dead-lock.
func ApplyReauthRequiredStateFromMetadata(auth *Auth) {
	if auth == nil {
		return
	}
	if auth.Disabled || auth.Status == StatusDisabled || auth.AutoQuarantined {
		return
	}
	if !isReauthRequiredMetadata(auth.Metadata) {
		return
	}
	auth.Status = StatusError
	auth.StatusMessage = "reauth_required"
	// Unavailable mirrors the persisted terminal state so a restored record is
	// consistent with an abnormal (non-green) credential in the management UI.
	// The selector does not rely on this flag for reauth (a zero NextRetryAfter
	// would otherwise leave Unavailable un-gated); the selector blocks reauth
	// records directly on the metadata lock instead. See isAuthBlockedForModel.
	auth.Unavailable = true
	if auth.LastError == nil {
		code := ""
		if raw, ok := auth.Metadata["refresh_error_code"].(string); ok {
			code = strings.TrimSpace(raw)
		}
		auth.LastError = &Error{
			Code:       "reauth_required",
			Message:    reauthMessageForCode(code),
			Retryable:  false,
			HTTPStatus: http.StatusUnauthorized,
		}
	}
}

// tokenOwnedMetadataKeys are metadata fields owned by the OAuth/token lifecycle.
// They must only move forward (a successful refresh or re-auth), never be rolled
// back by a stale clone that carried older token state while writing unrelated
// runtime metadata (e.g. quota status, managed headers).
var tokenOwnedMetadataKeys = map[string]struct{}{
	"access_token":      {},
	"refresh_token":     {},
	"id_token":          {},
	"token":             {},
	"expired":           {},
	"expires_at":        {},
	"oauth_expires_at":  {},
	"expires_in":        {},
	"last_refresh":      {},
	"last_refreshed_at": {},
	"timestamp":         {},
}

// activeAccessTokenRejected reports whether the credential's active access token
// (the outer token, or the nested SIWC token for Codex use_siwc records) is in
// the rejected set. For such tokens ExpirationTime returns a time.Unix(0,0)
// sentinel: it marks the token as stale/revoked, not freshly issued. That
// sentinel must never be read as freshness (see tokenOwnedFreshness), otherwise
// a rejected token would out-rank — and silently roll back — an admin's real
// replacement token whose own expiry is unknown (zero value).
func (a *Auth) activeAccessTokenRejected() bool {
	if a == nil {
		return false
	}
	if IsCodexUseSIWC(a) {
		return a.isSIWCAccessTokenRejected(authSIWCTokenField(a, "access_token"))
	}
	tokenStr := authOuterAccessToken(a)
	return tokenStr != "" && a.RejectedAccessToken != "" && a.RejectedAccessToken == tokenStr
}

// rejectedGrantFakeFutureExpiry reports whether this credential is a terminal
// rejected grant that still requires sign-in yet no longer carries an outer
// access token. In that state OuterExpirationTime has no live token to read and
// falls back to the "expired" metadata placeholder written when the credential
// was first registered — a fake future timestamp describing a token that has
// since been dropped. Like the time.Unix(0,0) sentinel handled by
// activeAccessTokenRejected (which covers the present-but-rejected token), that
// placeholder marks a dead grant, not freshness. tokenOwnedFreshness must not
// let it out-rank — and silently roll back — an admin's real replacement grant
// whose own expiry is already in the past, which would otherwise leave the
// replacement unscheduled for refresh. Codex SIWC credentials keep their own
// nested expiry structure and are left untouched.
func (a *Auth) rejectedGrantFakeFutureExpiry() bool {
	if a == nil {
		return false
	}
	if a.RejectedRefreshToken == "" || !a.RequiresSignIn {
		return false
	}
	return !IsCodexUseSIWC(a) && authOuterAccessToken(a) == ""
}

// tokenOwnedFreshness returns the most recent timestamp that describes when this
// credential's token-owned state was last issued/updated. A successful refresh
// or re-auth advances it (newer expiry / last_refresh); a stale clone keeps an
// older value. It is used to detect and reject token rollbacks.
func tokenOwnedFreshness(a *Auth) time.Time {
	if a == nil {
		return time.Time{}
	}
	latest := a.LastRefreshedAt
	// A rejected access token exposes a time.Unix(0,0) sentinel through
	// ExpirationTime. That sentinel marks staleness, not freshness, so it must
	// not win a token-freshness comparison against a real replacement token
	// (which would roll the admin's replacement back to the rejected token). The
	// same is true when a rejected grant has dropped its outer access token
	// entirely: ExpirationTime then falls back to the registration-era "expired"
	// placeholder (a fake future time) that describes a token which no longer
	// exists (see rejectedGrantFakeFutureExpiry). Only genuine timestamps count
	// for a rejected credential; its expiry is skipped in both cases.
	if exp, ok := a.ExpirationTime(); ok && !a.activeAccessTokenRejected() && !a.rejectedGrantFakeFutureExpiry() && exp.After(latest) {
		latest = exp
	}
	if a.Metadata != nil {
		for _, key := range []string{"last_refresh", "last_refreshed_at", "timestamp"} {
			if t, ok := parseTimeValue(a.Metadata[key]); ok && t.After(latest) {
				latest = t
			}
		}
	}
	return latest
}

// hasTokenMaterial reports whether the record actually carries OAuth token
// material (access/refresh/id token). It gates the rollback guard so that
// resets, disables, or delete -> re-add flows that intentionally drop tokens are
// never treated as stale write-backs.
func hasTokenMaterial(a *Auth) bool {
	if a == nil || a.Metadata == nil {
		return false
	}
	for _, key := range []string{"refresh_token", "access_token", "id_token", "token"} {
		if v, ok := a.Metadata[key].(string); ok && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// tokenMaterialSnapshot returns a comparable snapshot of the OAuth token
// material (refresh/access/id token). It is only compared, never logged.
func tokenMaterialSnapshot(a *Auth) [4]string {
	return [4]string{
		authMetadataString(a, "refresh_token"),
		authMetadataString(a, "access_token"),
		authMetadataString(a, "id_token"),
		authMetadataString(a, "token"),
	}
}

// preserveNewerTokenOwnedFields guards against a stale write-back rolling token
// state backwards. It only acts when BOTH the existing in-memory record and the
// incoming update carry token material and the existing one is strictly newer
// (e.g. a refresh landed between the caller cloning the auth and calling Update
// with unrelated metadata changes). In that case the incoming record's
// token-owned fields are replaced with the existing ones, while non-token
// metadata (quota / header / status) is left untouched and still applies.
//
// When the incoming record is same-or-newer (a real refresh or re-auth), or when
// either side has no token material (reset / disable / re-add), this is a no-op
// and the update proceeds unchanged.
func preserveNewerTokenOwnedFields(incoming, existing *Auth) bool {
	if incoming == nil || existing == nil {
		return false
	}
	if !hasTokenMaterial(existing) || !hasTokenMaterial(incoming) {
		return false
	}
	// Narrow exception: an explicit upload that switches a Codex credential from
	// its nested SIWC section back to a plain outer-token grant must be allowed to
	// win. For a use_siwc record tokenOwnedFreshness reads ExpirationTime() from the
	// nested SIWC access token (far in the future, e.g. 2035), so the SIWC-bound
	// existing record out-ranks the admin's plain upload and this guard would
	// otherwise preserve the stale outer token, silently rolling the upload back in
	// memory. This matches only a deliberate SIWC->plain mode switch carrying a
	// complete outer access+refresh token of its own; it does NOT relax the #155
	// stale-writeback guard, which only ever sees same-mode records (a stale clone
	// of a use_siwc record stays use_siwc, and a non-SIWC refresh writeback keeps the
	// existing record non-SIWC), so this branch never triggers for an automatic
	// refresh/writeback rollback.
	if isSIWCToPlainUploadSwitch(incoming, existing) {
		return false
	}
	if !tokenOwnedFreshness(existing).After(tokenOwnedFreshness(incoming)) {
		return false
	}
	if incoming.Metadata == nil {
		incoming.Metadata = make(map[string]any, len(tokenOwnedMetadataKeys))
	}
	for key := range tokenOwnedMetadataKeys {
		if value, ok := existing.Metadata[key]; ok {
			incoming.Metadata[key] = value
		} else {
			delete(incoming.Metadata, key)
		}
	}
	if existing.LastRefreshedAt.After(incoming.LastRefreshedAt) {
		incoming.LastRefreshedAt = existing.LastRefreshedAt
	}
	return true
}

// isSIWCToPlainUploadSwitch reports whether incoming is an explicit replacement
// that switches existing from a nested-SIWC Codex credential back to a plain
// outer-token grant: existing has use_siwc enabled, incoming does not, and
// incoming carries a complete outer access+refresh token of its own. It is the
// single narrow case where preserveNewerTokenOwnedFields must let a legacy/plain
// upload win over the SIWC record's far-future nested expiry, without otherwise
// relaxing the stale-writeback rollback guard (#155).
func isSIWCToPlainUploadSwitch(incoming, existing *Auth) bool {
	if incoming == nil || existing == nil {
		return false
	}
	if !IsCodexUseSIWC(existing) || IsCodexUseSIWC(incoming) {
		return false
	}
	return authOuterAccessToken(incoming) != "" && authRefreshToken(incoming) != ""
}

func metadataObject(raw any) (map[string]any, bool) {
	if raw == nil {
		return nil, false
	}
	switch value := raw.(type) {
	case map[string]any:
		return value, len(value) > 0
	case map[string]string:
		out := make(map[string]any, len(value))
		for key, val := range value {
			out[key] = val
		}
		return out, len(out) > 0
	default:
		data, err := json.Marshal(raw)
		if err != nil {
			return nil, false
		}
		var out map[string]any
		if err = json.Unmarshal(data, &out); err != nil {
			return nil, false
		}
		return out, len(out) > 0
	}
}

// ToolPrefixDisabled returns whether the proxy_ tool name prefix should be
// skipped for this auth. When true, tool names are sent to Anthropic unchanged.
// The value is read from metadata key "tool_prefix_disabled" (or "tool-prefix-disabled").
func (a *Auth) ToolPrefixDisabled() bool {
	if a == nil || a.Metadata == nil {
		return false
	}
	for _, key := range []string{"tool_prefix_disabled", "tool-prefix-disabled"} {
		if val, ok := a.Metadata[key]; ok {
			if parsed, okParse := parseBoolAny(val); okParse {
				return parsed
			}
		}
	}
	return false
}

// RequestRetryOverride returns the auth-scoped request_retry override when present.
// The value is read from metadata key "request_retry" (or legacy "request-retry").
// A negative value is treated as unset and falls back to the global request-retry.
func (a *Auth) RequestRetryOverride() (int, bool) {
	if a == nil || a.Metadata == nil {
		return 0, false
	}
	if val, ok := a.Metadata["request_retry"]; ok {
		if parsed, okParse := parseIntAny(val); okParse {
			if parsed < 0 {
				return 0, false
			}
			return parsed, true
		}
	}
	if val, ok := a.Metadata["request-retry"]; ok {
		if parsed, okParse := parseIntAny(val); okParse {
			if parsed < 0 {
				return 0, false
			}
			return parsed, true
		}
	}
	return 0, false
}

// ClaudeUsageCreditsEnabled reads the same persisted entitlement for catalog
// registration and request routing. It never enables billing upstream.
func (a *Auth) ClaudeUsageCreditsEnabled() bool {
	if a == nil {
		return false
	}
	truthy := func(value any) bool {
		switch v := value.(type) {
		case bool:
			return v
		case string:
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "1", "true", "yes", "y", "enabled", "on":
				return true
			}
		}
		return false
	}
	for _, key := range []string{"usage_credits_enabled", "extra_usage_enabled", "has_extra_usage_enabled"} {
		if truthy(a.Attributes[key]) || truthy(a.Metadata[key]) {
			return true
		}
	}
	snapshot, _ := a.Metadata["quota_snapshot"].(map[string]any)
	usage, _ := snapshot["usage"].(map[string]any)
	extra, _ := usage["extra_usage"].(map[string]any)
	if extra == nil {
		extra, _ = usage["extraUsage"].(map[string]any)
	}
	return truthy(extra["is_enabled"]) || truthy(extra["isEnabled"]) || truthy(extra["enabled"])
}

func parseBoolAny(val any) (bool, bool) {
	switch typed := val.(type) {
	case bool:
		return typed, true
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return false, false
		}
		parsed, err := strconv.ParseBool(trimmed)
		if err != nil {
			return false, false
		}
		return parsed, true
	case float64:
		return typed != 0, true
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return false, false
		}
		return parsed != 0, true
	default:
		return false, false
	}
}

func parseIntAny(val any) (int, bool) {
	switch typed := val.(type) {
	case int:
		return typed, true
	case int32:
		return int(typed), true
	case int64:
		return int(typed), true
	case float64:
		return int(typed), true
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return 0, false
		}
		parsed, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

func (a *Auth) AccountInfo() (string, string) {
	if a == nil {
		return "", ""
	}
	switch a.AuthKind() {
	case AuthKindOAuth:
		if a.Metadata != nil {
			if v, ok := a.Metadata["email"].(string); ok {
				email := strings.TrimSpace(v)
				if email != "" {
					return "oauth", email
				}
			}
			if sa, ok := a.Metadata["service_account"].(map[string]any); ok {
				if v, okEmail := sa["client_email"].(string); okEmail {
					email := strings.TrimSpace(v)
					if email != "" {
						return "oauth", email
					}
				}
			}
		}
		// For GitHub provider (including github-copilot), return username
		if strings.HasPrefix(strings.ToLower(a.Provider), "github") {
			if a.Metadata != nil {
				if username, ok := a.Metadata["username"].(string); ok {
					username = strings.TrimSpace(username)
					if username != "" {
						return "oauth", username
					}
				}
			}
		}
		// Check metadata auth_method (OAuth-style / PAT identity)
		if a.Metadata != nil {
			if method, ok := a.Metadata["auth_method"].(string); ok {
				switch strings.ToLower(strings.TrimSpace(method)) {
				case "oauth":
					for _, key := range []string{"email", "username", "name"} {
						if value, okValue := a.Metadata[key].(string); okValue {
							if trimmed := strings.TrimSpace(value); trimmed != "" {
								return "oauth", trimmed
							}
						}
					}
				case "pat", "personal_access_token":
					for _, key := range []string{"username", "email", "name", "token_preview"} {
						if value, okValue := a.Metadata[key].(string); okValue {
							if trimmed := strings.TrimSpace(value); trimmed != "" {
								return "personal_access_token", trimmed
							}
						}
					}
					return "personal_access_token", ""
				}
			}
			if v, ok := a.Metadata["email"].(string); ok {
				email := strings.TrimSpace(v)
				if email != "" {
					return "oauth", email
				}
			}
		}
		return "oauth", ""
	case AuthKindAPIKey:
		if apiKey := authAttribute(a, AttributeAPIKey); apiKey != "" {
			return "api_key", apiKey
		}
		return "api_key", ""
	default:
		return "", ""
	}
}

// IsCodexUseSIWC reports whether a Codex auth record is configured to use its nested "siwc" section.
func IsCodexUseSIWC(a *Auth) bool {
	if a == nil {
		return false
	}
	enabled := false
	if len(a.Attributes) > 0 {
		if raw := strings.TrimSpace(a.Attributes["use_siwc"]); raw != "" {
			if parsed, ok := parseBoolAny(raw); ok {
				enabled = parsed
			}
		}
	}
	if !enabled && a.Metadata != nil {
		if parsed, ok := parseBoolAny(a.Metadata["use_siwc"]); ok {
			enabled = parsed
		}
	}
	return enabled
}

// IsCodexClientUserAgent reports whether userAgent identifies a Codex client.
func IsCodexClientUserAgent(userAgent string) bool {
	ua := strings.ToLower(strings.TrimSpace(userAgent))
	if ua == "" {
		return false
	}
	return strings.Contains(ua, "codex-desktop") ||
		strings.Contains(ua, "codex desktop") ||
		strings.Contains(ua, "codex-rs") ||
		strings.Contains(ua, "codex_cli_rs") ||
		strings.Contains(ua, "codex-tui") ||
		strings.Contains(ua, "codex_exec")
}

func headerValueFromHTTPHeader(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	if value := strings.TrimSpace(headers.Get(name)); value != "" {
		return value
	}
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" {
				return value
			}
		}
	}
	return ""
}

type codexClientRequestContextKey struct{}

// WithCodexClientRequest stores the resolved Codex client detection flag in ctx
// so asynchronous post-request paths do not read a reused gin.Context.
func WithCodexClientRequest(ctx context.Context, isCodexClient bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, codexClientRequestContextKey{}, isCodexClient)
}

// IsCodexClientRequest reports whether the request originates from a Codex client.
func IsCodexClientRequest(ctx context.Context, clientHeaders ...http.Header) bool {
	for _, headers := range clientHeaders {
		if IsCodexClientUserAgent(headerValueFromHTTPHeader(headers, "User-Agent")) {
			return true
		}
	}
	if ctx != nil {
		if isCodex, ok := ctx.Value(codexClientRequestContextKey{}).(bool); ok {
			return isCodex
		}
		if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
			if IsCodexClientUserAgent(headerValueFromHTTPHeader(ginCtx.Request.Header, "User-Agent")) {
				return true
			}
		}
	}
	return false
}

// IsCodexUseSIWCForRequest reports whether a request should use the nested SIWC credential section.
// Requests from Codex clients ignore use_siwc and always use non-SIWC credentials.
func IsCodexUseSIWCForRequest(ctx context.Context, a *Auth, clientHeaders ...http.Header) bool {
	if !IsCodexUseSIWC(a) {
		return false
	}
	if IsCodexClientRequest(ctx, clientHeaders...) {
		return false
	}
	return true
}

// OuterExpirationTime extracts the outer credential expiration timestamp, ignoring the nested "siwc" section.
func (a *Auth) OuterExpirationTime() (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	tokenStr := authOuterAccessToken(a)
	if tokenStr != "" && a.RejectedAccessToken != "" && a.RejectedAccessToken == tokenStr {
		return time.Unix(0, 0), true
	}
	if tokenStr != "" {
		if jwtExp, ok := parseJWTExp(tokenStr); ok {
			return jwtExp, true
		}
	}
	if ts, ok := expirationFromMap(a.Metadata); ok {
		return ts, true
	}
	return time.Time{}, false
}

// ExpirationTime attempts to extract the active credential expiration timestamp from metadata.
// When use_siwc is enabled on a Codex credential, the active SIWC section expiration is returned.
func (a *Auth) ExpirationTime() (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	if IsCodexUseSIWC(a) {
		siwcToken := authSIWCTokenField(a, "access_token")
		if a.isSIWCAccessTokenRejected(siwcToken) {
			return time.Unix(0, 0), true
		}
		return a.SIWCExpirationTime()
	}
	return a.OuterExpirationTime()
}

// CodexOuterRefreshLead is the conservative proactive refresh lead time before
// the nominal 10-day Codex OAuth JWT expiration, refreshing tokens well ahead
// of early upstream access-token invalidation.
const CodexOuterRefreshLead = 96 * time.Hour

// CodexSIWCRefreshLead is the minimum remaining validity required before refreshing
// a Sign in with ChatGPT (SIWC) token, matching pi's DEFAULT_OAUTH_MINIMUM_VALIDITY_MS (5 minutes).
const CodexSIWCRefreshLead = 5 * time.Minute

// SIWCEarliestRefreshTime returns the server's lower bound for SIWC token renewal.
func (a *Auth) SIWCEarliestRefreshTime() (time.Time, bool) {
	if a == nil || a.Metadata == nil {
		return time.Time{}, false
	}
	siwc, _ := a.Metadata["siwc"].(map[string]any)
	return lookupMetadataTime(siwc, "earliest_refresh_at")
}

// SIWCStatus represents the read-only validity state of a Codex SIWC credential.
type SIWCStatus string

const (
	SIWCStatusOff     SIWCStatus = "off"
	SIWCStatusValid   SIWCStatus = "valid"
	SIWCStatusInvalid SIWCStatus = "invalid"
)

// SIWCRealExpirationTime extracts the real (unbuffered) expiration timestamp for the nested
// "siwc" access token. It reads "expires_at" (saved from OAuth expires_in) or the JWT "exp"
// claim of "access_token", without using the margin-deducted "expired" field.
func (a *Auth) SIWCRealExpirationTime() (time.Time, bool) {
	if a == nil || a.Metadata == nil {
		return time.Time{}, false
	}
	siwcMap, ok := a.Metadata["siwc"].(map[string]any)
	if !ok || len(siwcMap) == 0 {
		return time.Time{}, false
	}
	if ts, okExp := lookupMetadataTime(siwcMap, "expires_at", "expiresAt"); okExp && !ts.IsZero() {
		return ts, true
	}
	if expiresIn, okExpiresIn := parseRelativeExpirySeconds(siwcMap); okExpiresIn {
		if ts, okTs := lookupMetadataTime(siwcMap, "last_refresh", "lastRefresh", "timestamp", "issued_at", "issuedAt"); okTs && !ts.IsZero() {
			return ts.Add(time.Duration(expiresIn) * time.Second), true
		}
	}
	if rawToken, okTok := siwcMap["access_token"].(string); okTok && strings.TrimSpace(rawToken) != "" {
		if jwtExp, okJWT := parseJWTExp(rawToken); okJWT && !jwtExp.IsZero() {
			return jwtExp, true
		}
	}
	return time.Time{}, false
}

func (a *Auth) isSIWCAccessTokenRejected(siwcToken string) bool {
	if a == nil {
		return false
	}
	siwcToken = strings.TrimSpace(siwcToken)
	if siwcToken == "" {
		return false
	}
	return (a.RejectedSIWCAccessToken != "" && a.RejectedSIWCAccessToken == siwcToken) ||
		(a.RejectedAccessToken != "" && a.RejectedAccessToken == siwcToken)
}

// CodexSIWCStatus evaluates the local SIWC credential status ("off", "valid", or "invalid")
// at the given time without triggering any refresh or upstream request.
func (a *Auth) CodexSIWCStatus(now time.Time) SIWCStatus {
	if a == nil || !IsCodexUseSIWC(a) {
		return SIWCStatusOff
	}
	siwcToken := authSIWCTokenField(a, "access_token")
	if siwcToken == "" {
		return SIWCStatusInvalid
	}
	if now.IsZero() {
		now = time.Now()
	}
	realExp, okExp := a.SIWCRealExpirationTime()
	if !okExp || realExp.IsZero() || !realExp.After(now) {
		return SIWCStatusInvalid
	}
	if a.isSIWCAccessTokenRejected(siwcToken) {
		return SIWCStatusInvalid
	}
	return SIWCStatusValid
}

// SIWCExpirationTime extracts the expiration timestamp from the nested "siwc" metadata section.
func (a *Auth) SIWCExpirationTime() (time.Time, bool) {
	if a == nil || a.Metadata == nil {
		return time.Time{}, false
	}
	siwcMap, ok := a.Metadata["siwc"].(map[string]any)
	if !ok || len(siwcMap) == 0 {
		return time.Time{}, false
	}
	if ts, okExp := expirationFromMap(siwcMap); okExp && !ts.IsZero() {
		return ts, true
	}
	if rawToken, okTok := siwcMap["access_token"].(string); okTok && strings.TrimSpace(rawToken) != "" {
		if jwtExp, okJWT := parseJWTExp(rawToken); okJWT && !jwtExp.IsZero() {
			return jwtExp, true
		}
	}
	return time.Time{}, false
}

// CodexOuterNeedsRefresh evaluates the outer credential refresh due time and whether it needs refresh at now.
func CodexOuterNeedsRefresh(a *Auth, now time.Time) (dueAt time.Time, hasRefresh bool, needsRefresh bool) {
	if a == nil {
		return time.Time{}, false, false
	}
	if authRefreshToken(a) == "" {
		return time.Time{}, false, false
	}
	hasRefresh = true

	if a.RejectedRefreshToken != "" && authRefreshToken(a) == a.RejectedRefreshToken {
		if expiry, hasExpiry := a.OuterExpirationTime(); hasExpiry && !expiry.IsZero() {
			if expiry.After(now) {
				return expiry, true, false
			}
			if IsCodexUseSIWC(a) {
				return time.Time{}, false, false
			}
			return now, true, true
		}
		return time.Time{}, false, false
	}

	outerToken := authOuterAccessToken(a)
	if outerToken == "" || (a.RejectedAccessToken != "" && a.RejectedAccessToken == outerToken) {
		return now, true, true
	}

	var lastRefresh time.Time
	if ts, ok := authLastRefreshTimestamp(a); ok && !ts.IsZero() {
		lastRefresh = ts
	} else {
		lastRefresh = a.LastRefreshedAt
	}
	expiry, hasExpiry := a.OuterExpirationTime()

	if pref := authPreferredInterval(a); pref > 0 {
		candidates := make([]time.Time, 0, 2)
		if hasExpiry && !expiry.IsZero() {
			candidates = append(candidates, expiry.Add(-pref))
		}
		if lastRefresh.IsZero() {
			return now, true, true
		}
		candidates = append(candidates, lastRefresh.Add(pref))
		next := candidates[0]
		for _, candidate := range candidates[1:] {
			if candidate.Before(next) {
				next = candidate
			}
		}
		if !next.After(now) {
			return now, true, true
		}
		return next, true, false
	}

	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	if provider == "" {
		provider = strings.ToLower(authMetadataString(a, "type"))
	}
	lead := ProviderRefreshLead(provider, a.Runtime)
	if lead == nil && provider == "codex" {
		d := CodexOuterRefreshLead
		lead = &d
	}
	if lead == nil {
		return time.Time{}, false, false
	}
	if *lead <= 0 {
		if hasExpiry && !expiry.IsZero() {
			if !expiry.After(now) {
				return now, true, true
			}
			return expiry, true, false
		}
		return time.Time{}, false, false
	}
	if hasExpiry && !expiry.IsZero() {
		due := expiry.Add(-*lead)
		if !due.After(now) {
			return now, true, true
		}
		return due, true, false
	}
	if !lastRefresh.IsZero() {
		due := lastRefresh.Add(*lead)
		if !due.After(now) {
			return now, true, true
		}
		return due, true, false
	}
	return now, true, true
}

// CodexSIWCNeedsRefresh evaluates the nested "siwc" credential section refresh due time and whether it needs refresh at now.
func CodexSIWCNeedsRefresh(a *Auth, now time.Time) (dueAt time.Time, hasRefresh bool, needsRefresh bool) {
	if a == nil || a.Metadata == nil {
		return time.Time{}, false, false
	}
	siwcMap, ok := a.Metadata["siwc"].(map[string]any)
	if !ok || len(siwcMap) == 0 {
		return time.Time{}, false, false
	}
	refreshToken, _ := siwcMap["refresh_token"].(string)
	clientID, _ := siwcMap["client_id"].(string)
	if strings.TrimSpace(refreshToken) == "" || strings.TrimSpace(clientID) == "" {
		return time.Time{}, false, false
	}
	hasRefresh = true

	if a.RejectedSIWCRefreshToken != "" && strings.TrimSpace(refreshToken) == a.RejectedSIWCRefreshToken {
		if expiry, hasExpiry := a.SIWCExpirationTime(); hasExpiry && !expiry.IsZero() {
			if expiry.After(now) {
				return expiry, true, false
			}
			if !IsCodexUseSIWC(a) {
				return time.Time{}, false, false
			}
			return now, true, true
		}
		return time.Time{}, false, false
	}

	siwcToken, _ := siwcMap["access_token"].(string)
	siwcToken = strings.TrimSpace(siwcToken)
	due := now
	if siwcToken != "" && !a.isSIWCAccessTokenRejected(siwcToken) {
		// The legacy expired field already includes a margin; prefer the real expiry.
		expiry, hasExpiry := a.SIWCRealExpirationTime()
		if !hasExpiry {
			expiry, hasExpiry = a.SIWCExpirationTime()
		}
		if hasExpiry && !expiry.IsZero() {
			due = expiry.Add(-CodexSIWCRefreshLead)
		} else if lastRefresh, okLast := lookupMetadataTime(siwcMap, "last_refresh", "lastRefresh"); okLast && !lastRefresh.IsZero() {
			due = lastRefresh.Add(CodexSIWCRefreshLead)
		}
	}
	if earliest, okEarliest := a.SIWCEarliestRefreshTime(); okEarliest && earliest.After(due) {
		due = earliest
	}
	if !due.After(now) {
		return now, true, true
	}
	return due, true, false
}

// OuterAccessTokenExpirationTime returns the expiration time of the outer access_token,
// ignoring the nested "siwc" section.
func (a *Auth) OuterAccessTokenExpirationTime() (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	tokenStr := authOuterAccessToken(a)
	if tokenStr == "" {
		return time.Time{}, false
	}
	if a.RejectedAccessToken != "" && a.RejectedAccessToken == tokenStr {
		return time.Unix(0, 0), true
	}
	if jwtExp, ok := parseJWTExp(tokenStr); ok {
		return jwtExp, true
	}
	return a.OuterExpirationTime()
}

// AccessTokenExpirationTimeForRequest returns the expiration time of the access_token
// selected for the request context and client headers.
func (a *Auth) AccessTokenExpirationTimeForRequest(ctx context.Context, clientHeaders ...http.Header) (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	if IsCodexUseSIWC(a) && !IsCodexUseSIWCForRequest(ctx, a, clientHeaders...) {
		return a.OuterAccessTokenExpirationTime()
	}
	return a.AccessTokenExpirationTime()
}

// AccessTokenExpirationTime returns the expiration time of the specific access_token.
// If the access_token is a JWT, its exp claim takes strict precedence.
func (a *Auth) AccessTokenExpirationTime() (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	tokenStr := authAccessToken(a)
	if tokenStr == "" {
		return time.Time{}, false
	}
	if (a.RejectedAccessToken != "" && a.RejectedAccessToken == tokenStr) || (IsCodexUseSIWC(a) && a.isSIWCAccessTokenRejected(tokenStr)) {
		return time.Unix(0, 0), true
	}
	if jwtExp, ok := parseJWTExp(tokenStr); ok {
		return jwtExp, true
	}
	if IsCodexUseSIWC(a) {
		if realExp, ok := a.SIWCRealExpirationTime(); ok && !realExp.IsZero() {
			return realExp, true
		}
	}
	return a.ExpirationTime()
}

// HasValidAccessToken returns whether the auth has a non-empty access token that is unexpired at the given time.
func (a *Auth) HasValidAccessToken(now time.Time) bool {
	if a == nil {
		return false
	}
	tokenStr := authAccessToken(a)
	if tokenStr == "" {
		return false
	}
	if exp, ok := a.AccessTokenExpirationTime(); ok {
		return exp.After(now)
	}
	return true
}

const (
	RenewalStateSignInRequired        = "sign_in_required"
	RenewalStateExpiredSignInRequired = "expired_sign_in_required"
	RenewalStateRetryScheduled        = "retry_scheduled"
	RenewalStateRenewalVerified       = "renewal_verified"
	RenewalStateAwaitingFirstRenewal  = "awaiting_first_renewal"

	RecoveryStageSignInRequired    = "sign_in_required"
	RecoveryStageCredentialSaved   = "credential_saved"
	RecoveryStageQuotaBlocked      = "quota_blocked"
	RecoveryStageRenewalVerified   = "renewal_verified"
	RecoveryStageInferenceVerified = "inference_verified"
	RecoveryStageLoaded            = "loaded"
)

// RenewalStateAt returns the structured renewal lifecycle state at the given time.
func (a *Auth) RenewalStateAt(now time.Time) string {
	if a == nil {
		return ""
	}
	if now.IsZero() {
		now = time.Now()
	}
	if a.RequiresSignIn {
		if !a.HasValidAccessToken(now) || hasUnauthorizedAuthFailure(a) {
			return RenewalStateExpiredSignInRequired
		}
		return RenewalStateSignInRequired
	}
	if a.RefreshError != nil {
		return RenewalStateRetryScheduled
	}
	if a.RenewalVerified {
		return RenewalStateRenewalVerified
	}
	return RenewalStateAwaitingFirstRenewal
}

// RecoveryStageAt returns the structured post-login / runtime adoption and verification stage at the given time.
func (a *Auth) RecoveryStageAt(now time.Time) string {
	if a == nil {
		return ""
	}
	if now.IsZero() {
		now = time.Now()
	}
	if a.RequiresSignIn {
		return RecoveryStageSignInRequired
	}
	if a.hasActiveQuotaBlock(now) {
		return RecoveryStageQuotaBlocked
	}
	if a.RenewalVerified {
		return RecoveryStageRenewalVerified
	}
	if a.InferenceVerified {
		return RecoveryStageInferenceVerified
	}
	return RecoveryStageLoaded
}

func (a *Auth) hasActiveQuotaBlock(now time.Time) bool {
	if a == nil {
		return false
	}
	if a.Quota.Exceeded && !a.Quota.NextRecoverAt.IsZero() && a.Quota.NextRecoverAt.After(now) {
		return true
	}
	if a.Unavailable && !a.NextRetryAfter.IsZero() && a.NextRetryAfter.After(now) &&
		a.LastError != nil && a.LastError.HTTPStatus == http.StatusTooManyRequests {
		return true
	}
	for _, ms := range a.ModelStates {
		if ms == nil {
			continue
		}
		if ms.Quota.Exceeded && !ms.Quota.NextRecoverAt.IsZero() && ms.Quota.NextRecoverAt.After(now) {
			return true
		}
		if ms.Unavailable && !ms.NextRetryAfter.IsZero() && ms.NextRetryAfter.After(now) &&
			ms.LastError != nil && ms.LastError.HTTPStatus == http.StatusTooManyRequests {
			return true
		}
	}
	return false
}

var (
	refreshLeadMu        sync.RWMutex
	refreshLeadFactories = make(map[string]func() *time.Duration)
)

func RegisterRefreshLeadProvider(provider string, factory func() *time.Duration) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" || factory == nil {
		return
	}
	refreshLeadMu.Lock()
	refreshLeadFactories[provider] = factory
	refreshLeadMu.Unlock()
}

var expireKeys = [...]string{"expired", "expire", "expires_at", "expiresAt", "expiry", "expires"}

func expirationFromMap(meta map[string]any) (time.Time, bool) {
	if meta == nil {
		return time.Time{}, false
	}
	for _, key := range expireKeys {
		if v, ok := meta[key]; ok {
			if ts, ok1 := parseTimeValue(v); ok1 {
				return ts, true
			}
		}
	}
	if expiresIn, okExpiresIn := parseRelativeExpirySeconds(meta); okExpiresIn {
		if timestamp, okTimestamp := parseRelativeExpiryTimestamp(meta); okTimestamp {
			return timestamp.Add(time.Duration(expiresIn) * time.Second), true
		}
	}
	for _, nestedKey := range []string{"token", "Token"} {
		if nested, ok := meta[nestedKey]; ok {
			switch val := nested.(type) {
			case map[string]any:
				if ts, ok1 := expirationFromMap(val); ok1 {
					return ts, true
				}
			case map[string]string:
				temp := make(map[string]any, len(val))
				for k, v := range val {
					temp[k] = v
				}
				if ts, ok1 := expirationFromMap(temp); ok1 {
					return ts, true
				}
			}
		}
	}
	return time.Time{}, false
}

// parseJWTExp extracts the "exp" claim timestamp from a JWT token string without signature verification.
func parseJWTExp(token string) (time.Time, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return time.Time{}, false
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payloadSegment := parts[1]
	var (
		payloadBytes []byte
		errDecode    error
	)
	switch len(payloadSegment) % 4 {
	case 2:
		payloadBytes, errDecode = base64.URLEncoding.DecodeString(payloadSegment + "==")
	case 3:
		payloadBytes, errDecode = base64.URLEncoding.DecodeString(payloadSegment + "=")
	default:
		payloadBytes, errDecode = base64.URLEncoding.DecodeString(payloadSegment)
	}
	if errDecode != nil {
		payloadBytes, errDecode = base64.RawURLEncoding.DecodeString(payloadSegment)
		if errDecode != nil {
			return time.Time{}, false
		}
	}
	var claims struct {
		Exp any `json:"exp"`
	}
	if errJSON := json.Unmarshal(payloadBytes, &claims); errJSON != nil {
		return time.Time{}, false
	}
	if claims.Exp == nil {
		return time.Time{}, false
	}
	switch expVal := claims.Exp.(type) {
	case float64:
		if expVal > 0 {
			return normaliseUnix(int64(expVal)), true
		}
	case int64:
		if expVal > 0 {
			return normaliseUnix(expVal), true
		}
	case int:
		if expVal > 0 {
			return normaliseUnix(int64(expVal)), true
		}
	case string:
		if sec, errParse := strconv.ParseInt(strings.TrimSpace(expVal), 10, 64); errParse == nil && sec > 0 {
			return normaliseUnix(sec), true
		}
	}
	return time.Time{}, false
}

func parseRelativeExpirySeconds(meta map[string]any) (int, bool) {
	for _, key := range []string{"expires_in", "expiresIn"} {
		if value, ok := meta[key]; ok {
			if seconds, okSeconds := parseIntAny(value); okSeconds && seconds > 0 {
				return seconds, true
			}
		}
	}
	return 0, false
}

func parseRelativeExpiryTimestamp(meta map[string]any) (time.Time, bool) {
	for _, key := range []string{"timestamp", "issued_at", "issuedAt"} {
		if value, ok := meta[key]; ok {
			if timestamp, okTimestamp := parseTimeValue(value); okTimestamp && !timestamp.IsZero() {
				return timestamp, true
			}
		}
	}
	return time.Time{}, false
}

func ProviderRefreshLead(provider string, runtime any) *time.Duration {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if runtime != nil {
		if eval, ok := runtime.(interface{ RefreshLead() *time.Duration }); ok {
			if lead := eval.RefreshLead(); lead != nil && *lead > 0 {
				return lead
			}
		}
	}
	refreshLeadMu.RLock()
	factory := refreshLeadFactories[provider]
	refreshLeadMu.RUnlock()
	if factory != nil {
		if lead := factory(); lead != nil && *lead > 0 {
			return lead
		}
		return nil
	}
	if provider == "codex" {
		d := CodexOuterRefreshLead
		return &d
	}
	return nil
}

func parseTimeValue(v any) (time.Time, bool) {
	switch value := v.(type) {
	case string:
		s := strings.TrimSpace(value)
		if s == "" {
			return time.Time{}, false
		}
		layouts := []string{
			time.RFC3339,
			time.RFC3339Nano,
			"2006-01-02 15:04:05",
			"2006-01-02 15:04",
			"2006-01-02T15:04:05Z07:00",
		}
		for _, layout := range layouts {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts, true
			}
		}
		if unix, err := strconv.ParseInt(s, 10, 64); err == nil {
			return normaliseUnix(unix), true
		}
	case float64:
		return normaliseUnix(int64(value)), true
	case int:
		return normaliseUnix(int64(value)), true
	case int32:
		return normaliseUnix(int64(value)), true
	case int64:
		return normaliseUnix(value), true
	case json.Number:
		if i, err := value.Int64(); err == nil {
			return normaliseUnix(i), true
		}
		if f, err := value.Float64(); err == nil {
			return normaliseUnix(int64(f)), true
		}
	}
	return time.Time{}, false
}

func normaliseUnix(raw int64) time.Time {
	if raw <= 0 {
		return time.Time{}
	}
	// Heuristic: treat values with millisecond precision (>1e12) accordingly.
	if raw > 1_000_000_000_000 {
		return time.UnixMilli(raw)
	}
	return time.Unix(raw, 0)
}
