package helps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	// MERGE-DECISION: 丢上游 home-KV 后端后，fmt 与 MoeForge/moego/json 不再被使用，移除以保编译。
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	// MERGE-DECISION: 版本三元组整组取上游 claude-cli/2.1.321 + @anthropic-ai/claude-code 0.128.0 + Node v26.12.1
	// （绝不跨组混搭）。defaultClaudeFingerprint* 仍是零观测账号的 device high-water floor，必须保持单组内部自洽，
	// 升级时三者一起 bump，并保持 internal/auth/claude.claudeOAuthUserAgent 与之 lockstep
	// （由 TestClaudeOAuthUserAgentMatchesDeviceProfileFloor 守护）。import 取 v8 组（body 使用 homekv/json/regexp）。
	defaultClaudeFingerprintUserAgent      = "claude-cli/2.1.321 (external, cli)"
	defaultClaudeFingerprintPackageVersion = "0.128.0"
	defaultClaudeFingerprintRuntimeVersion = "v26.12.1"
	defaultClaudeFingerprintOS             = "MacOS"
	defaultClaudeFingerprintArch           = "arm64"

	// fork(anticorr) device-version parity: claudeNoCandidateFallback* is the
	// device high-water FALLBACK floor — the triple an account egresses when no
	// stronger real observation (own, global or persisted) exists. It is the
	// production c6c3d3ab1 floor triple, kept separate from
	// defaultClaudeFingerprint* above, which upstream b4e7dbd2c raised to 2.1.321 for
	// native-client detection, the stabilize-off legacy identity and the OAuth
	// token/refresh User-Agent lockstep. Using 2.1.321 as the fallback floor
	// swallowed every real fleet observation below it (a 2.1.319 global high-water
	// never exceeded it), so accounts production egresses at 2.1.319 egressed
	// 2.1.321 instead. Readers: claudeFallbackBaseline, candidate extraction, the
	// stabilize-off legacy identity (ApplyClaudeLegacyDeviceHeaders) and
	// DefaultClaudeFingerprintUserAgent (its cc_entrypoint pair) — production used
	// one 2.1.211 constant for all four. Operator claude-header-defaults still win.
	claudeNoCandidateFallbackUserAgent      = "claude-cli/2.1.211 (external, cli)"
	claudeNoCandidateFallbackPackageVersion = "0.94.0"
	claudeNoCandidateFallbackRuntimeVersion = "v26.3.0"

	// defaultClaudeFarmFingerprintOS / defaultClaudeFarmFingerprintArch are the
	// platform (X-Stainless-Os / X-Stainless-Arch) applied to a FARM-BOUND Claude
	// account (one bound to a real container device_id) when the operator has not
	// overridden claude-header-defaults.farm-os / farm-arch. See TR3: a farm
	// container runs claude-cli whose hardcoded telemetry egresses direct to
	// Anthropic under the SAME device_id this proxy serves, reporting the
	// container's real Linux platform. Serving that account with a MacOS header
	// would make the two channels disagree on OS under one device_id — a proxy
	// tell. Aligning the farm-bound serving header to the container's Linux removes
	// that contradiction; non-farm accounts have no such side-channel and stay on
	// the MacOS/arm64 baseline (hiding Linux is still a net win there).
	//
	// Arch is INTENTIONALLY not hardcoded past this default: the farm arch must
	// match the container's REAL architecture, which is not yet on-wire confirmed
	// (TR6). x64 is the conservative default because the production 201 host looks
	// x86_64; a stray arm64 capture is suspected to be a Mac Docker Desktop
	// collection artifact, not the real container. Operators MUST set
	// claude-header-defaults.farm-arch once TR6 confirms the real container arch.
	//
	// Honest boundary: there is no public evidence that Anthropic actively
	// cross-checks the serving-header OS against the direct-telemetry OS per
	// device_id. This alignment is applied under risk-minimization (remove a
	// self-consistent-looking contradiction we can observe ourselves), not a
	// confirmed detection vector.
	defaultClaudeFarmFingerprintOS   = "Linux"
	defaultClaudeFarmFingerprintArch = "x64"

	claudeDeviceProfileTTL           = 7 * 24 * time.Hour
	claudeDeviceProfileCleanupPeriod = time.Hour

	// claudeSanityCeilingMajor / Minor / Patch is the hardcoded, offline,
	// deterministic upper bound on any claude-cli version we are willing to treat
	// as a real first-party observation. It defends against the one threat the
	// high-water model otherwise leaves open: a holder of a valid downstream
	// account key sending a *fabricated* high version User-Agent (e.g.
	// "claude-cli/999.0.0"). Without a ceiling such a forged UA would pass the
	// existing >= static-floor gate, be recorded as a "real observation", and then
	// become the per-account and global high-water that gets applied to other
	// zero-observation accounts (cross-account pollution).
	//
	// The bound is intentionally generous relative to the current real version
	// family (2.1.x as of 2026-06) so it never false-rejects a near-future genuine
	// release — it tolerates a full major bump and a wide minor/patch range — while
	// still rejecting absurd values. Anything strictly greater than this version is
	// refused. When npm "latest" has already been fetched (online-update on or a
	// warm cache) the effective ceiling is raised to that real npm latest (see
	// claudeObservationSanityCeiling); npm is used here ONLY to validate an upper
	// bound, never to push the outbound version up (push stays capped to real
	// observation in claudeFallbackBaseline).
	//
	// When to bump: if claude-cli legitimately reaches a major version at or beyond
	// this constant, raise it (and keep it one major ahead of the live family) so
	// real clients are never rejected. This is a conservative offline backstop, not
	// a precise version pin.
	claudeSanityCeilingMajor = 4
	claudeSanityCeilingMinor = 0
	claudeSanityCeilingPatch = 0
)

var (
	claudeCLIVersionPattern     = regexp.MustCompile(`^claude-cli/(\d+)\.(\d+)\.(\d+)`)
	claudePackageVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	claudeRuntimeVersionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

	claudeDeviceProfileCache        = make(map[string]claudeDeviceProfileCacheEntry)
	claudeDeviceProfileObservations = make(map[string][]claudeDeviceProfileObservationEntry)
	// 反关联 A1：记录哪些观测 cacheKey 属于农场号（绑定容器 device_id）。农场号出站版本
	// 跟随容器实际版本、不进跨账号全局高水位池，globalClaudeObservedHighWater* 遍历时据此
	// 跳过农场键，避免农场（可能是冻结旧版）容器的版本经全局回退污染普通号 floor。
	claudeFarmObservationCacheKeys      = make(map[string]bool)
	claudeDeviceProfileCacheMu          sync.RWMutex
	claudeDeviceProfileCacheCleanupOnce sync.Once

	ClaudeDeviceProfileBeforeCandidateStore func(ClaudeDeviceProfile)
)

type claudeCLIVersion struct {
	major int
	minor int
	patch int
}

func (v claudeCLIVersion) Compare(other claudeCLIVersion) int {
	switch {
	case v.major != other.major:
		if v.major > other.major {
			return 1
		}
		return -1
	case v.minor != other.minor:
		if v.minor > other.minor {
			return 1
		}
		return -1
	case v.patch != other.patch:
		if v.patch > other.patch {
			return 1
		}
		return -1
	default:
		return 0
	}
}

type ClaudeDeviceProfile struct {
	UserAgent      string
	PackageVersion string
	RuntimeVersion string
	OS             string
	Arch           string
	Source         ManagedHeaderProfileSource
	version        claudeCLIVersion
	hasVersion     bool
}

type ClaudeDeviceProfileObservation struct {
	UserAgent      string                     `json:"user_agent,omitempty"`
	Version        string                     `json:"version,omitempty"`
	PackageVersion string                     `json:"package_version,omitempty"`
	RuntimeVersion string                     `json:"runtime_version,omitempty"`
	OS             string                     `json:"os,omitempty"`
	Arch           string                     `json:"arch,omitempty"`
	Source         ManagedHeaderProfileSource `json:"source,omitempty"`
	FirstSeenAt    string                     `json:"first_seen_at,omitempty"`
	LastSeenAt     string                     `json:"last_seen_at,omitempty"`
	RequestCount   int                        `json:"request_count,omitempty"`
}

type claudeDeviceProfileCacheEntry struct {
	profile ClaudeDeviceProfile
	expire  time.Time
}

type claudeDeviceProfileObservationEntry struct {
	profile   ClaudeDeviceProfile
	firstSeen time.Time
	lastSeen  time.Time
	count     int
}

func ClaudeDeviceProfileStabilizationEnabled(cfg *config.Config) bool {
	if cfg == nil || cfg.ClaudeHeaderDefaults.StabilizeDeviceProfile == nil {
		return false
	}
	return *cfg.ClaudeHeaderDefaults.StabilizeDeviceProfile
}

// ClaudeWireHeaderOrderReplayEnabled reports whether the claude serving/quota
// outbound transport should replay the real claude-cli HTTP/1.1 request-header
// wire order + original casing (route A, JA4H "_hd" fix). Defaults to false
// (nil == false): opt-in, and gate-off preserves the exact current Go net/http
// header ordering/casing behavior.
func ClaudeWireHeaderOrderReplayEnabled(cfg *config.Config) bool {
	if cfg == nil || cfg.ClaudeHeaderDefaults.ReplayWireHeaderOrder == nil {
		return false
	}
	return *cfg.ClaudeHeaderDefaults.ReplayWireHeaderOrder
}

// ClaudeDeviceProfileStaleGuardActive reports whether the runtime is in the
// only remaining stale-prone state under the high-water model (requirement ⑥,
// plan A): stabilize is enabled, no operator baseline User-Agent is configured,
// AND no real first-party claude-cli version has been observed yet on ANY account
// (so the global observed high-water fallback is also empty). In that narrow
// window the only floor left is the hardcoded defaultClaudeFingerprintUserAgent
// constant, which can drift stale relative to live clients until the first real
// client request is seen. The guard self-heals: once any real first-party client
// is observed, the fallback ceiling becomes that real observed version.
//
// online-update is intentionally NOT part of this predicate. Under plan A npm is
// no longer a ceiling (it can fabricate a version no real client here has sent),
// so enabling it does not resolve the stale window and is not recommended as a
// remedy. An operator-configured baseline UA remains an explicit, authoritative
// floor and suppresses the guard.
func ClaudeDeviceProfileStaleGuardActive(cfg *config.Config) bool {
	if !ClaudeDeviceProfileStabilizationEnabled(cfg) {
		return false
	}
	// An operator-configured baseline UA is an explicit, authoritative floor;
	// it is not the stale hardcoded constant, so the guard does not apply.
	if cfg != nil && strings.TrimSpace(cfg.ClaudeHeaderDefaults.UserAgent) != "" {
		return false
	}
	// Any real first-party observation anywhere provides a non-stale fallback
	// ceiling, so the guard only applies before the first real client is seen.
	if _, hasGlobal := globalClaudeObservedHighWaterVersion(); hasGlobal {
		return false
	}
	return true
}

func ResetClaudeDeviceProfileCache() {
	claudeDeviceProfileCacheMu.Lock()
	claudeDeviceProfileCache = make(map[string]claudeDeviceProfileCacheEntry)
	claudeDeviceProfileObservations = make(map[string][]claudeDeviceProfileObservationEntry)
	claudeFarmObservationCacheKeys = make(map[string]bool)
	claudeDeviceProfileCacheMu.Unlock()
}

func MapStainlessOS() string {
	return mapStainlessOS()
}

func MapStainlessArch() string {
	return mapStainlessArch()
}

func defaultClaudeDeviceProfile(cfg *config.Config) ClaudeDeviceProfile {
	return claudeDeviceProfileWithDefaults(cfg, defaultClaudeFingerprintUserAgent, defaultClaudeFingerprintPackageVersion, defaultClaudeFingerprintRuntimeVersion)
}

// claudeNoCandidateFallbackProfile returns the device high-water fallback floor:
// operator claude-header-defaults when set, otherwise the production c6c3d3ab1
// triple (see claudeNoCandidateFallback*).
func claudeNoCandidateFallbackProfile(cfg *config.Config) ClaudeDeviceProfile {
	return claudeDeviceProfileWithDefaults(cfg, claudeNoCandidateFallbackUserAgent, claudeNoCandidateFallbackPackageVersion, claudeNoCandidateFallbackRuntimeVersion)
}

func claudeDeviceProfileWithDefaults(cfg *config.Config, defaultUserAgent, defaultPackageVersion, defaultRuntimeVersion string) ClaudeDeviceProfile {
	hdrDefault := func(cfgVal, fallback string) string {
		if strings.TrimSpace(cfgVal) != "" {
			return strings.TrimSpace(cfgVal)
		}
		return fallback
	}

	var hd config.ClaudeHeaderDefaults
	if cfg != nil {
		hd = cfg.ClaudeHeaderDefaults
	}

	profile := ClaudeDeviceProfile{
		UserAgent:      hdrDefault(hd.UserAgent, defaultUserAgent),
		PackageVersion: hdrDefault(hd.PackageVersion, defaultPackageVersion),
		RuntimeVersion: hdrDefault(hd.RuntimeVersion, defaultRuntimeVersion),
		OS:             hdrDefault(hd.OS, defaultClaudeFingerprintOS),
		Arch:           hdrDefault(hd.Arch, defaultClaudeFingerprintArch),
		Source:         defaultManagedHeaderProfileSource(),
	}
	if version, ok := parseClaudeCLIVersion(profile.UserAgent); ok {
		profile.version = version
		profile.hasVersion = true
	}
	// High-water model: the outbound version ceiling is the account's real
	// observed first-party claude-cli high-water mark, and we must never claim a
	// version higher than a real client actually presented. The online registry
	// (npm "latest") is therefore NOT a ceiling and is intentionally not injected
	// into the baseline floor here. npm latest can be ahead of every client this
	// deployment has ever seen; using it as a floor/ceiling would fabricate an
	// "old body + newer-than-real UA" mismatch on zero-/low-observation accounts.
	// The baseline returned here is only the absolute lower bound: the operator
	// configured claude-header-defaults.user-agent when set, otherwise the
	// hardcoded floor constant. 反关联修复 B（R5）后，npm online-update 不再用于单独
	// 抬升 outbound version——因为它只产出版本号、没有配套真实 pkg/runtime，抬 UA 会
	// 造出不存在的三元组；floor 只在有同一次真实观测的完整三元组时才整体抬升。
	return profile
}

// globalClaudeObservedHighWaterVersion returns the highest real first-party
// claude-cli version observed across ALL accounts. It is the zero-observation
// fallback ceiling: a version that some real client genuinely presented to this
// proxy (just not on this account), which is always safer than npm latest
// because it is guaranteed to be a version that actually exists in the wild.
func globalClaudeObservedHighWaterVersion() (claudeCLIVersion, bool) {
	claudeDeviceProfileCacheMu.RLock()
	defer claudeDeviceProfileCacheMu.RUnlock()
	var best claudeCLIVersion
	found := false
	for key, entries := range claudeDeviceProfileObservations {
		// 反关联 A1：农场号观测不进跨账号全局高水位池。
		if claudeFarmObservationCacheKeys[key] {
			continue
		}
		for _, entry := range entries {
			if !entry.profile.hasVersion {
				continue
			}
			if !found || entry.profile.version.Compare(best) > 0 {
				best = entry.profile.version
				found = true
			}
		}
	}
	return best, found
}

// 反关联修复 B（R5）：版本三元组（UA/version、X-Stainless-Package-Version、
// X-Stainless-Runtime-Version）必须始终取自同一真实来源。此前 high-water 只回传
// 一个 version 数字，withClaudeFloorVersion 据此合成 UA 却保留 baseline 的旧常量
// pkg/runtime（0.74.0 / v24.3.0），抬高 floor 时会发出"新 UA + 旧 pkg/runtime"这种
// 真实世界不存在的三元组。
//
// claudeObservedHighWaterProfile 返回最高版本那一次观测的**完整 profile**——即
// 同一次带完整 pkg/runtime 头的真实观测——使三元组可以作为原子单元一起抬升。
// 当多条观测同为最高版本时取最近 lastSeen（entries 已按 lastSeen 倒序排过），
// 保证取到一份内部自洽的真实三元组。
func claudeObservedHighWaterProfile(cacheKeys []string) (ClaudeDeviceProfile, bool) {
	claudeDeviceProfileCacheMu.RLock()
	defer claudeDeviceProfileCacheMu.RUnlock()
	var best ClaudeDeviceProfile
	found := false
	for _, cacheKey := range cacheKeys {
		for _, entry := range claudeDeviceProfileObservations[cacheKey] {
			if !entry.profile.hasVersion {
				continue
			}
			if !found || entry.profile.version.Compare(best.version) > 0 {
				best = entry.profile
				found = true
			}
		}
	}
	return best, found
}

// globalClaudeObservedHighWaterProfile 是 claudeObservedHighWaterProfile 的全局版本：
// 当某账号自身零观测时，回退到任一真实客户端在本代理上呈现过的最高版本**完整三元组**，
// 同样保证 UA/pkg/runtime 来自同一次真实观测，而不是把抬高的 UA 与旧常量拼接。
func globalClaudeObservedHighWaterProfile() (ClaudeDeviceProfile, bool) {
	claudeDeviceProfileCacheMu.RLock()
	defer claudeDeviceProfileCacheMu.RUnlock()
	var best ClaudeDeviceProfile
	found := false
	for key, entries := range claudeDeviceProfileObservations {
		// 反关联 A1：农场号观测不进跨账号全局高水位池。
		if claudeFarmObservationCacheKeys[key] {
			continue
		}
		for _, entry := range entries {
			if !entry.profile.hasVersion {
				continue
			}
			if !found || entry.profile.version.Compare(best.version) > 0 {
				best = entry.profile
				found = true
			}
		}
	}
	return best, found
}

// claudePersistedHighWaterProfile reconstructs a ClaudeDeviceProfile from the
// high-water triple persisted into auth.Metadata by
// Manager.RaiseClaudeDeviceHighWater. It is the read-seed half of claude version
// high-water persistence: after a restart the in-memory observation maps are
// empty, so claudeFallbackBaseline consults this persisted triple (and takes the
// max with any live observation) instead of falling back to the static floor.
//
// The returned profile carries the COMPLETE triple (UA/version + pkg + runtime)
// from the same real observation that was persisted, so it can be adopted as an
// atomic floor unit just like a live observation. A persisted entry whose
// UserAgent does not parse to a version is rejected (returns false).
func claudePersistedHighWaterProfile(auth *cliproxyauth.Auth) (ClaudeDeviceProfile, bool) {
	if auth == nil {
		return ClaudeDeviceProfile{}, false
	}
	hw, ok := cliproxyauth.ClaudeDeviceHighWaterFromMetadata(auth.Metadata)
	if !ok {
		return ClaudeDeviceProfile{}, false
	}
	version, ok := parseClaudeCLIVersion(hw.UserAgent)
	if !ok {
		return ClaudeDeviceProfile{}, false
	}
	profile := ClaudeDeviceProfile{
		UserAgent:      strings.TrimSpace(hw.UserAgent),
		PackageVersion: strings.TrimSpace(hw.PackageVersion),
		RuntimeVersion: strings.TrimSpace(hw.RuntimeVersion),
		OS:             strings.TrimSpace(hw.OS),
		Arch:           strings.TrimSpace(hw.Arch),
		Source:         observedManagedHeaderProfileSource(),
		version:        version,
		hasVersion:     true,
	}
	return profile, true
}

// SeedClaudeObservedHighWaterFromAuth re-seeds the in-memory observation map from
// an auth's persisted claude_device_high_water triple. It is the startup/auth-load
// half of high-water persistence on the *observation* side.
//
// Background: two code paths consume the persisted high-water but read different
// sources. The outbound floor path (claudeFallbackBaseline) already reads the
// persisted triple from auth.Metadata directly, so the outbound version is correct
// from the very first request after a restart. The operator-facing stale-guard
// warning predicate (ClaudeDeviceProfileStaleGuardActive ->
// globalClaudeObservedHighWaterVersion) instead consults ONLY the in-memory
// observation map, which is empty right after a restart. That mismatch makes the
// guard emit a "no real claude-cli observed, falling back to frozen floor 2.1.211"
// warning on the first request even though the real outbound UA is the (correct)
// persisted version — a misleading false positive that self-heals only after the
// first live observation lands.
//
// Seeding the persisted triple back into the in-memory observation map makes the
// warning predicate's view consistent with the disk/outbound view, eliminating the
// false-positive log without changing outbound timing. The persisted triple was
// already sanity-ceiling-validated when it was first observed (the write side runs
// the gate before RaiseClaudeDeviceHighWater), so re-seeding cannot fabricate a
// forged high version. recordClaudeDeviceProfileObservation is additive/dedup and
// globalClaudeObservedHighWaterVersion always takes the max, so this stays strictly
// only-up: re-seeding a value that is lower than a live observation does not lower
// the high-water. The triple is recorded under the shared "global" observation key
// so it acts as the zero-observation global fallback ceiling, exactly as a live
// cross-account observation would. Returns false when the auth carries no usable
// persisted triple.
// claudeGlobalObservationCacheKey returns the hashed cache key of the shared
// "global" observation bucket. SeedClaudeObservedHighWaterFromAuth writes
// cross-account persisted high-waters under this key so they act as the
// zero-observation fleet fallback. claudeFallbackBaseline excludes this key when
// computing an account's OWN high-water (Item3b respects the account's own
// below-floor version, but the cross-account global stays floor-bounded).
func claudeGlobalObservationCacheKey() string {
	sum := sha256.Sum256([]byte("global"))
	return hex.EncodeToString(sum[:])
}

func SeedClaudeObservedHighWaterFromAuth(auth *cliproxyauth.Auth) bool {
	// 反关联 A1：农场号出站版本跟随容器实际版本、不进跨账号全局高水位池；因此绝不把
	// 农场号（历史遗留的）持久化高水位三元组 seed 进全局观测，否则会经全局回退把农场
	// 容器版本带进普通号 floor。
	if _, farmBound := cliproxyauth.ClaudeDeviceIDSource(auth); farmBound {
		return false
	}
	profile, ok := claudePersistedHighWaterProfile(auth)
	if !ok {
		return false
	}
	globalKey := claudeGlobalObservationCacheKey()
	claudeDeviceProfileCacheMu.Lock()
	recordClaudeDeviceProfileObservation(globalKey, profile, time.Now())
	claudeDeviceProfileCacheMu.Unlock()
	return true
}

// ClaudeObservedHighWaterForAuth returns the account's current in-memory observed
// high-water mark as a serializable triple, suitable for passing to
// Manager.RaiseClaudeDeviceHighWater. It returns the per-account observed
// high-water when present, otherwise the global observed high-water.
//
// Because only candidates that already passed the sanity-ceiling gate are ever
// recorded into the observation maps (ResolveClaudeDeviceProfile drops forged
// high versions before recording), the returned triple is guaranteed to be a
// real, sanity-validated observation — a forged "claude-cli/999.0.0" can never
// surface here. Returns false when no observation exists yet.
func ClaudeObservedHighWaterForAuth(auth *cliproxyauth.Auth, apiKey string) (cliproxyauth.ClaudeDeviceHighWater, bool) {
	observationKeys := claudeDeviceProfileObservationCacheKeys(auth, apiKey)
	profile, ok := claudeObservedHighWaterProfile(observationKeys)
	if !ok {
		profile, ok = globalClaudeObservedHighWaterProfile()
	}
	if !ok || profile.UserAgent == "" || !profile.hasVersion {
		return cliproxyauth.ClaudeDeviceHighWater{}, false
	}
	return cliproxyauth.ClaudeDeviceHighWater{
		UserAgent:      profile.UserAgent,
		Version:        profile.VersionString(),
		PackageVersion: profile.PackageVersion,
		RuntimeVersion: profile.RuntimeVersion,
		OS:             profile.OS,
		Arch:           profile.Arch,
		Source:         profile.Source.Source,
		LastSeenAt:     time.Now().UTC().Format(time.RFC3339),
	}, true
}

// claudeStaticSanityCeiling returns the hardcoded, offline upper bound on any
// claude-cli version we will treat as a real first-party observation.
func claudeStaticSanityCeiling() claudeCLIVersion {
	return claudeCLIVersion{
		major: claudeSanityCeilingMajor,
		minor: claudeSanityCeilingMinor,
		patch: claudeSanityCeilingPatch,
	}
}

// claudeObservationSanityCeiling returns the effective upper bound used to reject
// fabricated high-version inbound User-Agents before they can pollute the
// per-account or global observed high-water mark.
//
// The ceiling is max(hardcoded static sanity ceiling, npm latest when already
// available). The static constant guarantees a deterministic offline bound even
// when online-update is disabled (the default). npm "latest" — only when it has
// already been fetched/cached — is consulted purely to RAISE the validation
// ceiling toward the real newest release, so a genuine bleeding-edge client is
// never false-rejected. npm is never used here to push the outbound version up;
// that remains capped to real observation elsewhere.
func claudeObservationSanityCeiling(cfg *config.Config) claudeCLIVersion {
	ceiling := claudeStaticSanityCeiling()
	if online, ok := resolveManagedHeaderOnlineVersion("claude", cfg); ok {
		candidateUA := "claude-cli/" + online.Version + " (external, cli)"
		if npmVersion, npmOK := parseClaudeCLIVersion(candidateUA); npmOK && npmVersion.Compare(ceiling) > 0 {
			ceiling = npmVersion
		}
	}
	return ceiling
}

// claudeObservationWithinSanityCeiling reports whether a candidate observation's
// version is at or below the effective sanity ceiling. A candidate that exceeds
// the ceiling is treated as fabricated and must not be adopted (neither recorded
// into the per-account/global high-water nor emitted as the outbound version).
func claudeObservationWithinSanityCeiling(candidate ClaudeDeviceProfile, cfg *config.Config) bool {
	if !candidate.hasVersion {
		return true
	}
	return candidate.version.Compare(claudeObservationSanityCeiling(cfg)) <= 0
}

// mapStainlessOS maps runtime.GOOS to Stainless SDK OS names.
func mapStainlessOS() string {
	switch runtime.GOOS {
	case "darwin":
		return "MacOS"
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	case "freebsd":
		return "FreeBSD"
	default:
		return "Other::" + runtime.GOOS
	}
}

// mapStainlessArch maps runtime.GOARCH to Stainless SDK architecture names.
func mapStainlessArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	case "386":
		return "x86"
	default:
		return "other::" + runtime.GOARCH
	}
}

func parseClaudeCLIVersion(userAgent string) (claudeCLIVersion, bool) {
	matches := claudeCLIVersionPattern.FindStringSubmatch(strings.TrimSpace(userAgent))
	if len(matches) != 4 {
		return claudeCLIVersion{}, false
	}
	major, err := strconv.Atoi(matches[1])
	if err != nil {
		return claudeCLIVersion{}, false
	}
	minor, err := strconv.Atoi(matches[2])
	if err != nil {
		return claudeCLIVersion{}, false
	}
	patch, err := strconv.Atoi(matches[3])
	if err != nil {
		return claudeCLIVersion{}, false
	}
	return claudeCLIVersion{major: major, minor: minor, patch: patch}, true
}

func formatClaudeCLIVersion(version claudeCLIVersion) string {
	return strconv.Itoa(version.major) + "." + strconv.Itoa(version.minor) + "." + strconv.Itoa(version.patch)
}

func ClaudeVersionFromUserAgent(userAgent string) (string, bool) {
	version, ok := parseClaudeCLIVersion(userAgent)
	if !ok {
		return "", false
	}
	return formatClaudeCLIVersion(version), true
}

func (profile ClaudeDeviceProfile) VersionString() string {
	if !profile.hasVersion {
		return ""
	}
	return formatClaudeCLIVersion(profile.version)
}

func shouldUpgradeClaudeDeviceProfile(candidate, current ClaudeDeviceProfile) bool {
	if candidate.UserAgent == "" || !candidate.hasVersion {
		return false
	}
	if current.UserAgent == "" || !current.hasVersion {
		return true
	}
	if cmp := candidate.version.Compare(current.version); cmp != 0 {
		return cmp > 0
	}
	// fork(anticorr) agent-sdk high-water: at an EQUAL claude-cli version, ratchet the
	// agent-sdk dimension too, so an equal-version candidate that CARRIES agent-sdk
	// (e.g. a confirmed claude-vscode / Agent SDK caller) is not discarded back to a
	// baseline/cache that lacks it. Without this, ResolveClaudeDeviceProfile's
	// unify-to-high-water gate drops the equal-version candidate, the resolved profile
	// never carries agent-sdk, ApplyClaudeDeviceProfileHeaders has no agent-sdk stable
	// field to merge, and the (narrow) AlignClaudeDeviceProfileUserAgentSuffix egresses
	// "(external, ENTRYPOINT)" without the account's controlled agent-sdk value. The
	// agent-sdk high-water is only-up exactly like claude-cli: a present agent-sdk
	// outranks absent, higher semver wins. claude-cli version remains the PRIMARY,
	// monotonic key — a lower claude-cli version never upgrades regardless of agent-sdk.
	return compareClaudeAgentSDKHighWater(candidate, current) > 0
}

// claudeAgentSDKVersionFromProfile extracts and parses the agent-sdk/<version> value
// carried in a device profile's stabilized User-Agent (a device-identity "stable"
// field preserved by parseClaudeCodeUserAgent in profileUserAgent). Returns false
// when the UA is unparseable or carries no agent-sdk field.
func claudeAgentSDKVersionFromProfile(profile ClaudeDeviceProfile) (claudeCLIVersion, bool) {
	if profile.UserAgent == "" {
		return claudeCLIVersion{}, false
	}
	parsed, ok := parseClaudeCodeUserAgent(profile.UserAgent)
	if !ok || parsed.agentSDKVersion == "" {
		return claudeCLIVersion{}, false
	}
	return parseClaudeSemver(parsed.agentSDKVersion)
}

// compareClaudeAgentSDKHighWater orders the agent-sdk high-water dimension of two
// profiles: a present agent-sdk version outranks an absent one, two present versions
// compare by semver, two absent are equal. It is the equal-claude-cli-version
// tiebreaker in shouldUpgradeClaudeDeviceProfile; it never overrides the primary
// claude-cli version ordering.
func compareClaudeAgentSDKHighWater(candidate, current ClaudeDeviceProfile) int {
	candVer, candHas := claudeAgentSDKVersionFromProfile(candidate)
	curVer, curHas := claudeAgentSDKVersionFromProfile(current)
	switch {
	case candHas && curHas:
		return candVer.Compare(curVer)
	case candHas:
		return 1
	case curHas:
		return -1
	default:
		return 0
	}
}

// plausibleClaudeCLIVersion treats the baseline as a floor for patch releases.
// Claude Code auto-updates in the background; allow newer patch versions in the
// same major/minor line to preserve native passthrough and prompt caching.
func plausibleClaudeCLIVersion(candidate, baseline claudeCLIVersion) bool {
	return candidate.major == baseline.major &&
		candidate.minor == baseline.minor &&
		candidate.patch >= baseline.patch
}

func parseClaudeSemver(raw string) (claudeCLIVersion, bool) {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) != 3 {
		return claudeCLIVersion{}, false
	}
	major, errMajor := strconv.Atoi(parts[0])
	if errMajor != nil {
		return claudeCLIVersion{}, false
	}
	minor, errMinor := strconv.Atoi(parts[1])
	if errMinor != nil {
		return claudeCLIVersion{}, false
	}
	patch, errPatch := strconv.Atoi(parts[2])
	if errPatch != nil {
		return claudeCLIVersion{}, false
	}
	return claudeCLIVersion{major: major, minor: minor, patch: patch}, true
}

func plausibleClaudePackageVersion(candidate, baseline string) bool {
	candidate = strings.TrimSpace(candidate)
	if !claudePackageVersionPattern.MatchString(candidate) {
		return false
	}
	candVer, okCand := parseClaudeSemver(candidate)
	baseVer, okBase := parseClaudeSemver(baseline)
	if !okCand || !okBase {
		return candidate == strings.TrimSpace(baseline)
	}
	return candVer.Compare(baseVer) >= 0
}

func plausibleClaudeRuntimeVersion(candidate, baseline string) bool {
	candidate = strings.TrimSpace(candidate)
	if !claudeRuntimeVersionPattern.MatchString(candidate) {
		return false
	}
	candVer, okCand := parseClaudeSemver(strings.TrimPrefix(candidate, "v"))
	baseVer, okBase := parseClaudeSemver(strings.TrimPrefix(strings.TrimSpace(baseline), "v"))
	if !okCand || !okBase {
		return candidate == strings.TrimSpace(baseline)
	}
	return candVer.Compare(baseVer) >= 0
}

func meetsClaudeDeviceProfileBaseline(candidate, baseline ClaudeDeviceProfile) bool {
	if candidate.UserAgent == "" || !candidate.hasVersion {
		return false
	}
	if baseline.UserAgent == "" || !baseline.hasVersion {
		return false
	}
	return candidate.version.Compare(baseline.version) == 0 &&
		candidate.PackageVersion == baseline.PackageVersion &&
		candidate.RuntimeVersion == baseline.RuntimeVersion
}

func pinClaudeDeviceProfilePlatform(profile, baseline ClaudeDeviceProfile) ClaudeDeviceProfile {
	profile.OS = baseline.OS
	profile.Arch = baseline.Arch
	return profile
}

// normalizeClaudeDeviceProfile keeps stabilized profiles pinned to the current
// baseline platform and enforces the baseline software fingerprint as a FLOOR, not
// an exact match. A cached/observed profile at or above the baseline is kept
// verbatim (per-account monotonic high-water, only-up); only a profile strictly
// BELOW the floor — or one with no parseable version — is lifted up to the
// baseline. MERGE-DECISION: restore fork (a8ac0c20) keep-if-above. The upstream
// meetsClaudeDeviceProfileBaseline exact-equality gate floored a ratcheted-up
// high-water back DOWN to the floor (e.g. a farm cold-start whose cached 2.1.240
// collapsed to the 2.1.211 floor), destroying the only-up invariant. The gate used
// here (shouldUpgradeClaudeDeviceProfile(baseline, profile) == "baseline is higher
// than profile") only rewrites when the profile is below the floor.
// meetsClaudeDeviceProfileBaseline stays defined — it is still used by the upstream
// resolveClaudeDeviceProfileHome path in claude_client_detection.go.
func normalizeClaudeDeviceProfile(profile, baseline ClaudeDeviceProfile) ClaudeDeviceProfile {
	profile = pinClaudeDeviceProfilePlatform(profile, baseline)
	if profile.UserAgent == "" || !profile.hasVersion || shouldUpgradeClaudeDeviceProfile(baseline, profile) {
		profile.UserAgent = baseline.UserAgent
		profile.PackageVersion = baseline.PackageVersion
		profile.RuntimeVersion = baseline.RuntimeVersion
		profile.Source = baseline.Source
		profile.version = baseline.version
		profile.hasVersion = baseline.hasVersion
	}
	profile.Source = withManagedHeaderProfileSource(profile.Source, baseline.Source)
	return profile
}

func extractClaudeDeviceProfile(headers http.Header, cfg *config.Config) (ClaudeDeviceProfile, bool) {
	if headers == nil {
		return ClaudeDeviceProfile{}, false
	}

	userAgent, ok := parseClaudeCodeUserAgent(headers.Get("User-Agent"))
	if !ok {
		return ClaudeDeviceProfile{}, false
	}

	// fork(anticorr) device-version parity: a candidate missing/invalid
	// package/runtime headers inherits the production fallback triple, as the
	// production c6c3d3ab1 extraction did from its 0.94.0 / v26.3.0 floor.
	baseline := claudeNoCandidateFallbackProfile(cfg)
	packageVersion := firstNonEmptyHeader(headers, "X-Stainless-Package-Version", baseline.PackageVersion)
	if !claudePackageVersionPattern.MatchString(packageVersion) {
		packageVersion = baseline.PackageVersion
	}
	runtimeVersion := firstNonEmptyHeader(headers, "X-Stainless-Runtime-Version", baseline.RuntimeVersion)
	if !claudeRuntimeVersionPattern.MatchString(runtimeVersion) {
		runtimeVersion = baseline.RuntimeVersion
	}
	profile := ClaudeDeviceProfile{
		UserAgent:      userAgent.profileUserAgent,
		PackageVersion: packageVersion,
		RuntimeVersion: runtimeVersion,
		OS:             firstNonEmptyHeader(headers, "X-Stainless-Os", baseline.OS),
		Arch:           firstNonEmptyHeader(headers, "X-Stainless-Arch", baseline.Arch),
		// keep-both: 保 fork 的 Source 追踪；version 取上游 userAgent.version（本函数无局部 version）
		Source:     observedManagedHeaderProfileSource(),
		version:    userAgent.version,
		hasVersion: true,
	}
	return profile, true
}

func firstNonEmptyHeader(headers http.Header, name, fallback string) string {
	if headers == nil {
		return fallback
	}
	if value := strings.TrimSpace(headers.Get(name)); value != "" {
		return value
	}
	return fallback
}

// ClaudeAccountScopeKey exposes the per-account scope key used by the device
// profile cache so that other identity-rewriting paths (e.g. the cloak path that
// derives a synthetic device_id) can scope state to the same upstream account.
//
// The scope precedence is FileName > ID > Label > (auth present -> global) > apiKey
// > global. It is deterministic for a given auth/apiKey and intentionally avoids
// volatile material (such as OAuth tokens), so derived values stay stable across
// requests and refreshes while differing between distinct upstream accounts.
func ClaudeAccountScopeKey(auth *cliproxyauth.Auth, apiKey string) string {
	return claudeDeviceProfileScopeKey(auth, apiKey)
}

func claudeDeviceProfileScopeKey(auth *cliproxyauth.Auth, apiKey string) string {
	switch {
	case auth != nil && strings.TrimSpace(auth.FileName) != "":
		return "file:" + strings.TrimSpace(auth.FileName)
	case auth != nil && strings.TrimSpace(auth.ID) != "":
		return "auth:" + strings.TrimSpace(auth.ID)
	case auth != nil && strings.TrimSpace(auth.Label) != "":
		return "label:" + strings.TrimSpace(auth.Label)
	case auth != nil:
		return "global"
	case strings.TrimSpace(apiKey) != "":
		return "api_key:" + strings.TrimSpace(apiKey)
	default:
		return "global"
	}
}

// claudeDeviceProfileSubclientScope keeps first-party clients with distinct
// wire identities from replacing one another in a credential's stabilized
// profile. The CLI retains the legacy base scope for cache compatibility.
func claudeDeviceProfileSubclientScope(profile ClaudeDeviceProfile, configs ...*config.Config) string {
	var cfg *config.Config
	if len(configs) > 0 {
		cfg = configs[0]
	}
	entrypoint, _ := parseClaudeCodeUserAgentDetails(profile.UserAgent)
	if entrypoint == "" || entrypoint == "cli" {
		return ""
	}
	if isNativeClaudeEntrypoint(entrypoint, cfg) {
		return entrypoint
	}
	return "other"
}

func claudeDeviceProfileScopedKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile, configs ...*config.Config) string {
	key := claudeDeviceProfileScopeKey(auth, apiKey)
	if subclient := claudeDeviceProfileSubclientScope(profile, configs...); subclient != "" {
		key += "|subclient:" + subclient
	}
	return key
}

func claudeDeviceProfileCacheKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile, configs ...*config.Config) string {
	sum := sha256.Sum256([]byte(claudeDeviceProfileScopedKey(auth, apiKey, profile, configs...)))
	return hex.EncodeToString(sum[:])
}

// keep-both: fork 的 observation cache keys（多 scope 回退）+ 上游的 KV key 函数（homekv），两边各加不同函数
func claudeDeviceProfileObservationCacheKeys(auth *cliproxyauth.Auth, apiKey string) []string {
	rawKeys := []string{claudeDeviceProfileScopeKey(auth, apiKey)}
	if auth != nil {
		if fileName := strings.TrimSpace(auth.FileName); fileName != "" {
			rawKeys = append(rawKeys, "file:"+fileName, "auth:"+fileName)
		}
		if id := strings.TrimSpace(auth.ID); id != "" {
			rawKeys = append(rawKeys, "auth:"+id, "file:"+id)
		}
		if label := strings.TrimSpace(auth.Label); label != "" {
			rawKeys = append(rawKeys, "label:"+label, "auth:"+label)
		}
	}
	if key := strings.TrimSpace(apiKey); key != "" {
		rawKeys = append(rawKeys, "api_key:"+key)
	}
	rawKeys = append(rawKeys, "global")
	seen := make(map[string]bool, len(rawKeys))
	out := make([]string, 0, len(rawKeys))
	for _, rawKey := range rawKeys {
		rawKey = strings.TrimSpace(rawKey)
		if rawKey == "" || seen[rawKey] {
			continue
		}
		seen[rawKey] = true
		sum := sha256.Sum256([]byte(rawKey))
		out = append(out, hex.EncodeToString(sum[:]))
	}
	return out
}

// claudeDiagnosticSubclientScopes returns the non-base subclient scope labels an
// observation can be recorded under (claudeDeviceProfileSubclientScope): every native
// claude entrypoint EXCEPT "cli" (which resolves to the base scope, empty suffix), plus
// "other" for non-native first-party-looking entrypoints. Derived from
// nativeClaudeEntrypoints so it stays in lockstep with the recording side. Operator
// header-defaults.native-entrypoints additions are not enumerated here (no cfg at the
// diagnostic retrieval boundary); their diagnostic history surfaces once observed under
// a known scope, which is an accepted residual for the management view only.
func claudeDiagnosticSubclientScopes() []string {
	scopes := make([]string, 0, len(nativeClaudeEntrypoints)+1)
	scopes = append(scopes, "other")
	for entrypoint, ok := range nativeClaudeEntrypoints {
		if ok && entrypoint != "cli" {
			scopes = append(scopes, entrypoint)
		}
	}
	return scopes
}

// claudeDeviceProfileObservationCacheKeysForDiagnostics returns the base-scope
// observation cache keys PLUS the subclient-scoped variants of the primary scope key.
// The diagnostic/management retrieval (ClaudeDeviceProfileObservations) must surface
// observations recorded under a non-base subclient scope — e.g. a request whose
// User-Agent entrypoint is "sdk-cli" is recorded under
// sha256("<primary-scope>|subclient:sdk-cli") (claudeDeviceProfileCacheKey via
// claudeDeviceProfileScopedKey), which the base-scope-only key set never queries, so
// the direct-client version observation would be invisible in the account's diagnostic
// history (TestClaudeExecutorPrepareRequest_RecordsDirectClientVersionObservation).
//
// This is RETRIEVAL-ONLY. own-high-water (claudeFallbackBaseline / the
// ClaudeObservedHighWaterForAuth seed) deliberately keeps using the base-scope-only
// claudeDeviceProfileObservationCacheKeys, so a sdk-cli subclient observation never
// floors the base/cli scope's own version — the subclient-scope separation that
// TestApplyClaudeHeaders_AlignsUserAgentSuffixWithInboundEntrypoint pins. Wiring this
// wider enumeration into own-high-water would feed cross-subclient versions into the
// base scope and reintroduce that tell.
func claudeDeviceProfileObservationCacheKeysForDiagnostics(auth *cliproxyauth.Auth, apiKey string) []string {
	keys := claudeDeviceProfileObservationCacheKeys(auth, apiKey)
	primary := strings.TrimSpace(claudeDeviceProfileScopeKey(auth, apiKey))
	if primary == "" {
		return keys
	}
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		seen[key] = true
	}
	for _, subclient := range claudeDiagnosticSubclientScopes() {
		sum := sha256.Sum256([]byte(primary + "|subclient:" + subclient))
		hashed := hex.EncodeToString(sum[:])
		if seen[hashed] {
			continue
		}
		seen[hashed] = true
		keys = append(keys, hashed)
	}
	return keys
}

func claudeDeviceProfileKVKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile, configs ...*config.Config) string {
	return "cpa:claude:device-profile:" + homekv.HashKeyPart(claudeDeviceProfileScopedKey(auth, apiKey, profile, configs...))
}

func claudeDeviceProfileLockKVKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile, configs ...*config.Config) string {
	return "cpa:claude:device-profile-lock:" + homekv.HashKeyPart(claudeDeviceProfileScopedKey(auth, apiKey, profile, configs...))
}

func startClaudeDeviceProfileCacheCleanup() {
	go func() {
		ticker := time.NewTicker(claudeDeviceProfileCleanupPeriod)
		defer ticker.Stop()
		for range ticker.C {
			purgeExpiredClaudeDeviceProfiles()
		}
	}()
}

func purgeExpiredClaudeDeviceProfiles() {
	now := time.Now()
	claudeDeviceProfileCacheMu.Lock()
	for key, entry := range claudeDeviceProfileCache {
		if !entry.expire.After(now) {
			delete(claudeDeviceProfileCache, key)
			delete(claudeDeviceProfileObservations, key)
			delete(claudeFarmObservationCacheKeys, key)
		}
	}
	claudeDeviceProfileCacheMu.Unlock()
}

func recordClaudeDeviceProfileObservation(cacheKey string, profile ClaudeDeviceProfile, now time.Time) {
	if cacheKey == "" || profile.UserAgent == "" || !profile.hasVersion {
		return
	}
	entries := claudeDeviceProfileObservations[cacheKey]
	version := profile.VersionString()
	for i := range entries {
		if entries[i].profile.UserAgent == profile.UserAgent && entries[i].profile.VersionString() == version {
			entries[i].lastSeen = now
			entries[i].count++
			entries[i].profile = profile
			claudeDeviceProfileObservations[cacheKey] = sortClaudeDeviceProfileObservationEntries(entries)
			return
		}
	}
	entries = append(entries, claudeDeviceProfileObservationEntry{
		profile:   profile,
		firstSeen: now,
		lastSeen:  now,
		count:     1,
	})
	claudeDeviceProfileObservations[cacheKey] = sortClaudeDeviceProfileObservationEntries(entries)
}

func sortClaudeDeviceProfileObservationEntries(entries []claudeDeviceProfileObservationEntry) []claudeDeviceProfileObservationEntry {
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].lastSeen.After(entries[j].lastSeen)
	})
	if len(entries) > 8 {
		entries = entries[:8]
	}
	return entries
}

func ClaudeDeviceProfileObservations(auth *cliproxyauth.Auth, apiKey string) []ClaudeDeviceProfileObservation {
	cacheKeys := claudeDeviceProfileObservationCacheKeysForDiagnostics(auth, apiKey)
	claudeDeviceProfileCacheMu.RLock()
	var entries []claudeDeviceProfileObservationEntry
	for _, cacheKey := range cacheKeys {
		entries = append(entries, claudeDeviceProfileObservations[cacheKey]...)
	}
	claudeDeviceProfileCacheMu.RUnlock()
	if len(entries) == 0 {
		return nil
	}
	merged := make(map[string]claudeDeviceProfileObservationEntry, len(entries))
	for _, entry := range entries {
		version := entry.profile.VersionString()
		if entry.profile.UserAgent == "" || version == "" {
			continue
		}
		key := entry.profile.UserAgent + "\x00" + version
		existing, ok := merged[key]
		if !ok {
			merged[key] = entry
			continue
		}
		if entry.firstSeen.Before(existing.firstSeen) {
			existing.firstSeen = entry.firstSeen
		}
		if entry.lastSeen.After(existing.lastSeen) {
			existing.lastSeen = entry.lastSeen
			existing.profile = entry.profile
		}
		existing.count += entry.count
		merged[key] = existing
	}
	entries = entries[:0]
	for _, entry := range merged {
		entries = append(entries, entry)
	}
	entries = sortClaudeDeviceProfileObservationEntries(entries)
	out := make([]ClaudeDeviceProfileObservation, 0, len(entries))
	for _, entry := range entries {
		version := entry.profile.VersionString()
		if version == "" {
			continue
		}
		out = append(out, ClaudeDeviceProfileObservation{
			UserAgent:      entry.profile.UserAgent,
			Version:        version,
			PackageVersion: entry.profile.PackageVersion,
			RuntimeVersion: entry.profile.RuntimeVersion,
			OS:             entry.profile.OS,
			Arch:           entry.profile.Arch,
			Source:         entry.profile.Source,
			FirstSeenAt:    entry.firstSeen.UTC().Format(time.RFC3339),
			LastSeenAt:     entry.lastSeen.UTC().Format(time.RFC3339),
			RequestCount:   entry.count,
		})
	}
	return out
}

// claudeFallbackBaseline computes the effective floor profile used when an
// account has no per-request candidate and no valid cached high-water entry.
//
// High-water model (requirement ⑥, plan A):
//   - The absolute lower bound is the static/operator-configured baseline
//     (defaultClaudeDeviceProfile). The hardcoded floor constant guarantees a
//     parseable claude-cli version.
//   - The ceiling is the account's real observed first-party high-water mark,
//     surfaced as a COMPLETE triple (UA/version + pkg + runtime) from the single
//     real observation that carried it. When the account itself has no observation
//     yet, we fall back to the global real observed high-water triple — never npm
//     latest, which could fabricate a version no real client here has ever sent.
//   - 反关联修复 B（R5）：三元组作为原子单元抬升。npm online-update 只产出版本号、
//     没有配套真实 pkg/runtime，因此不再用它单独抬 UA（会造出不存在的三元组）；
//     没有完整真实三元组时，三元组整体停在 baseline。
//
// The result is monotonic-up only: the returned version is the maximum of the
// static floor and any real-observed ceiling, and the emitted triple is always
// internally consistent (all three fields from the same real source).
// farmClaudeDevicePlatform returns the outbound X-Stainless-Os / X-Stainless-Arch
// a farm-bound Claude account egresses. It is the operator-configurable
// claude-header-defaults.farm-os / farm-arch, defaulting to
// defaultClaudeFarmFingerprintOS / defaultClaudeFarmFingerprintArch (Linux / x64)
// when unset. Arch is deliberately config-driven, never hardcoded, because the
// real farm-container arch is still pending TR6 on-wire confirmation.
func farmClaudeDevicePlatform(cfg *config.Config) (os, arch string) {
	os = defaultClaudeFarmFingerprintOS
	arch = defaultClaudeFarmFingerprintArch
	if cfg == nil {
		return os, arch
	}
	if v := strings.TrimSpace(cfg.ClaudeHeaderDefaults.FarmOS); v != "" {
		os = v
	}
	if v := strings.TrimSpace(cfg.ClaudeHeaderDefaults.FarmArch); v != "" {
		arch = v
	}
	return os, arch
}

// applyFarmDevicePlatformBaseline pins the baseline platform (OS/Arch) to the
// farm-container platform for farm-bound Claude accounts, leaving the software
// fingerprint (UA/version + pkg + runtime) untouched. It is the TR3 per-account
// platform split: only accounts the farm supply-atomicity gate treats as bound to
// a real container (auth.ClaudeDeviceIDSource -> farmBound, the exact predicate the
// gate uses) egress the container's real Linux; every other account (non-farm
// Claude, and any non-Claude provider — farmBound is false there) keeps the MacOS
// baseline.
//
// It mutates only the platform fields, so it must run BEFORE the version high-water
// raise (withClaudeFloorProfile), which replaces UA/pkg/runtime but preserves
// OS/Arch — keeping the farm platform stable regardless of version raising. This
// override reaches the wire only through ApplyClaudeDeviceProfileHeaders, which the
// executor calls solely when stabilize-device-profile is enabled; with stabilize
// off the legacy emitter (ApplyClaudeLegacyDeviceHeaders, which has no auth and is
// farm-agnostic) is used instead, so stabilize-off behavior is unchanged.
//
// Latent coupling (out of TR3 scope, body plane): the body-plane env-block OS
// rewrite in normalize_account_env.go derives its Platform / OS Version from the
// GLOBAL defaultClaudeDeviceProfile(cfg).OS (MacOS), not this per-account farm OS.
// That path is DORMANT in production (NormalizeAccountEnv is neutralized to nil at
// config load), so today the inbound body (real Linux from the farm container)
// passes through and agrees with this Linux header. If that path is ever un-
// dormanted while stabilize is on, the body would report MacOS against this Linux
// header — a follow-up must make the body OS farm-aware (including the Mac-style
// canonicalHomeRoot) before enabling it for farm accounts.
func applyFarmDevicePlatformBaseline(auth *cliproxyauth.Auth, baseline ClaudeDeviceProfile, cfg *config.Config) ClaudeDeviceProfile {
	if _, farmBound := cliproxyauth.ClaudeDeviceIDSource(auth); !farmBound {
		return baseline
	}
	baseline.OS, baseline.Arch = farmClaudeDevicePlatform(cfg)
	return baseline
}

func claudeFallbackBaseline(auth *cliproxyauth.Auth, apiKey string, cfg *config.Config) ClaudeDeviceProfile {
	// fork(anticorr) device-version parity: the no-candidate fallback floor is the
	// production c6c3d3ab1 triple (claudeNoCandidateFallbackProfile), not the
	// 2.1.321 detection floor; see claudeNoCandidateFallback*.
	baseline := claudeNoCandidateFallbackProfile(cfg)

	// TR3 每账号出站平台分流：农场号（绑定真实容器 device_id）出站平台钉到容器真实
	// Linux，与其旁路遥测通道在同一 device_id 下的 OS 保持一致；普通号无此侧信道，保持
	// MacOS/arm64 baseline。放在版本高水位抬升之前，因为 withClaudeFloorProfile 只换
	// UA/pkg/runtime、保留 OS/Arch，此处钉住的平台位不会被后续版本抬升覆盖。
	baseline = applyFarmDevicePlatformBaseline(auth, baseline, cfg)

	// 反关联 A1：农场号出站版本自动对齐容器实际版本。农场号在 ResolveClaudeDeviceProfile
	// 里直出容器入站真实版本（candidate），baseline 仅作「无 candidate」时的保守兜底
	// （floor / 平台已钉 Linux）。这里绝不把版本高水位（尤其跨账号全局与持久化高水位）
	// 折进农场号 baseline——否则冷启动会声称高于容器实际的版本，重造 serving>遥测 的跨
	// 通道不一致（同一 device_id 两个版本），也会把别号版本带进本农场号。普通号保持原有
	// 高水位 floor-up 逻辑不变。
	if _, farmBound := cliproxyauth.ClaudeDeviceIDSource(auth); farmBound {
		return baseline
	}

	// 反关联修复 B（R5）：抬高 floor 时把版本三元组当原子单元处理。
	// 优先取本账号观测到的最高版本**完整三元组**；本账号零观测时回退全局最高版本
	// **完整三元组**。三元组（UA/version + pkg + runtime）全部来自同一次真实观测，
	// 绝不把抬高的 UA 与 baseline 旧常量 pkg/runtime 拼接。
	//
	// fork(anticorr) device-version parity：本组合规则逐字回到生产 c6c3d3ab1。
	// 上游合并期 Item3b（c3cb0181d）把「本账号自身高水位」与 persisted 合并后整体采用、
	// 即便低于 floor，且排除 "global" 种子桶；但 persisted 高水位只升不降、可能早已陈旧
	// （APUS-01 persisted 2.1.260 而全局真实 2.1.319），结果反而让这些号出站一个陈旧的
	// 低版本，与生产（全局 2.1.319）分叉。Item3b 想避免的「被 2.1.321 floor 顶高」在
	// floor 回到生产 2.1.211 后不再成立，因此这里不再区分 own/global：
	// ceiling = max(本账号观测(含 global 种子桶)或全局高水位, persisted)，仅当高于
	// baseline 才整体抬升。
	observationKeys := claudeDeviceProfileObservationCacheKeys(auth, apiKey)
	ceilingProfile, hasCeiling := claudeObservedHighWaterProfile(observationKeys)
	if !hasCeiling {
		ceilingProfile, hasCeiling = globalClaudeObservedHighWaterProfile()
	}

	// claude 版本高水位持久化：重启/部署后内存观测被清空，会回落到 floor 2.1.211。
	// 这里把上一次 persist 进 auth.Metadata 的高水位三元组作为额外的 ceiling 候选，
	// 与内存观测取 max。persisted 三元组本身来自上一进程里已过 sanity-ceiling gate 的
	// 真实观测（写回点在 RaiseClaudeDeviceHighWater 之前已做 sanity 校验），因此不会
	// 固化伪造超高版本。第一笔请求即可从 persisted 值起步，而非回 floor。
	if persisted, hasPersisted := claudePersistedHighWaterProfile(auth); hasPersisted {
		if !hasCeiling || persisted.version.Compare(ceilingProfile.version) > 0 {
			ceilingProfile = persisted
			hasCeiling = true
		}
	}

	// 只有当存在同一次真实观测的完整三元组、且其版本高于 baseline 时才整体抬升；
	// 否则三元组整体停在 baseline（baseline 自身是内部自洽的真实发布三元组：
	// 2.1.211 / 0.94.0 / v26.3.0，或 operator 配置）。
	if hasCeiling && (!baseline.hasVersion || ceilingProfile.version.Compare(baseline.version) > 0) {
		baseline = withClaudeFloorProfile(baseline, ceilingProfile, observedManagedHeaderProfileSource())
	}

	// online-update（npm latest）只产出一个 version 数字，没有与之配套的真实
	// pkg/runtime 观测。若据此单独抬 UA，必然造出"新 UA + 旧 pkg/runtime"的不存在
	// 三元组——这正是 R5 要消除的反关联信号。因此在没有完整真实三元组可依据时，
	// 不再用 npm 抬 UA；三元组整体停在 baseline。这与 online-update 默认关、不引入
	// 对外网版本映射拉取的设计一致。
	return baseline
}

// withClaudeFloorProfile 返回 profile 的一份拷贝，将其版本三元组
// （User-Agent/version、PackageVersion、RuntimeVersion）整体替换为 source 这一份
// 真实观测三元组，平台位（OS/Arch）保持 baseline 不变（由 pin 流程另行统一）。
// 反关联修复 B（R5）：三元组作为原子单元一起抬升，杜绝"新 UA + 旧常量 pkg/runtime"。
func withClaudeFloorProfile(profile, source ClaudeDeviceProfile, profileSource ManagedHeaderProfileSource) ClaudeDeviceProfile {
	profile.UserAgent = source.UserAgent
	profile.version = source.version
	profile.hasVersion = source.hasVersion
	if strings.TrimSpace(source.PackageVersion) != "" {
		profile.PackageVersion = source.PackageVersion
	}
	if strings.TrimSpace(source.RuntimeVersion) != "" {
		profile.RuntimeVersion = source.RuntimeVersion
	}
	profile.Source = profileSource
	return profile
}

func ResolveClaudeDeviceProfile(auth *cliproxyauth.Auth, apiKey string, headers http.Header, cfg *config.Config) ClaudeDeviceProfile {
	claudeDeviceProfileCacheCleanupOnce.Do(startClaudeDeviceProfileCacheCleanup)

	now := time.Now()
	baseline := claudeFallbackBaseline(auth, apiKey, cfg)
	// 反关联 A1：农场号（绑定容器 device_id）出站版本直出容器入站真实版本、不 floor-up
	// 到高水位；此 farmBound 谓词是本函数内农场专属分支的唯一 gate，普通号 !farmBound
	// 全程走原有逻辑。
	_, farmBound := cliproxyauth.ClaudeDeviceIDSource(auth)
	candidate, hasCandidate := extractClaudeDeviceProfile(headers, cfg)
	if hasCandidate {
		candidate = pinClaudeDeviceProfilePlatform(candidate, baseline)
	}
	// MERGE-DECISION: 保 fork 全套反关联 ResolveClaudeDeviceProfile（sanity-ceiling gate + 观测记录 +
	// farm 处理 + unify-to-high-water floor-up），丢上游 meetsClaudeDeviceProfileBaseline 一行判定
	// （该函数仍被上游 resolveClaudeDeviceProfileHome 使用，不会变 unused）。
	// Sanity-ceiling gate (source-level rejection): a candidate whose claimed
	// claude-cli version exceeds the effective sanity ceiling is treated as a
	// fabricated inbound User-Agent. Drop it here, before any observation is
	// recorded, so a forged high version (e.g. claude-cli/999.0.0 from a holder of
	// a valid downstream key) can never enter the per-account or global observed
	// high-water and can never become the outbound version applied to other
	// accounts. This check runs for both upgrade and non-upgrade candidates,
	// because a forged version is precisely the case that would otherwise look
	// like an "upgrade" over the real baseline.
	if hasCandidate && !claudeObservationWithinSanityCeiling(candidate, cfg) {
		hasCandidate = false
	}
	// MERGE-REVIEW: cacheProfile/cacheKey 声明从下方(上游位置)上移到此处——fork 的观测记录(decoupled，
	// 须在 floor-up gate 前)需要 cacheKey；cacheProfile 仅用于算 cacheKey，floor-up 后不再引用，上移无副作用。
	cacheProfile := ClaudeDeviceProfile{}
	if hasCandidate {
		cacheProfile = candidate
	}
	cacheKey := claudeDeviceProfileCacheKey(auth, apiKey, cacheProfile, cfg)
	// Diagnostics/high-water recording is DECOUPLED from emission: record every
	// candidate that cleared the sanity-ceiling gate above, BEFORE the floor-up gate
	// below can discard it. A real client running below the account high-water is
	// still a genuine observation worth logging into the per-account diagnostic
	// history (ClaudeDeviceProfileObservations) and worth feeding the only-up observed
	// high-water; gating recording on the floor-up decision silently drops those
	// below-high-water real versions (the diagnostic regression this reverses).
	// Emission stays floored UP via the gate below, so recording never lowers the
	// emitted/cached profile. Recording carries NO lower bound beyond the sanity
	// ceiling, and this is the only record site per resolve (the request path
	// memoizes one resolve per request), so each request adds exactly one observation.
	if hasCandidate {
		claudeDeviceProfileCacheMu.Lock()
		recordClaudeDeviceProfileObservation(cacheKey, candidate, now)
		// 反关联 A1：农场号观测仍记录（供反关联管理端点的诊断历史），但把该 cacheKey 标记
		// 为农场，globalClaudeObservedHighWater* 遍历时跳过，杜绝农场版本污染普通号全局池。
		if farmBound {
			claudeFarmObservationCacheKeys[cacheKey] = true
		}
		claudeDeviceProfileCacheMu.Unlock()
	}
	// High-water floor-up gate: a shared upstream account must egress as ONE machine
	// at ONE unified version — the account's high-water (baseline = max(hardcoded
	// floor, real observed/persisted high-water)). A candidate is kept ONLY when it
	// is a STRICT upgrade over the baseline, which ratchets the high-water up
	// (only-up). Any candidate that is not a strict upgrade — including a genuine
	// real client running BELOW the account high-water — is discarded here, so the
	// function falls back to the baseline and the outbound identity is floored UP to
	// the high-water. Egressing a below-high-water client at its own lower version
	// would make one shared account look like "one person, many machine versions" —
	// the exact anti-correlation tell this unify-to-high-water design prevents, so a
	// lower version is never passed through.
	// 反关联 A1：农场号跳过 floor-up-到-高水位。农场号绑定单个真实容器、其容器版本冻结，
	// 出站版本必须逐字等于该容器入站真实版本（candidate），才能与该 device_id 在旁路遥测
	// 通道声称的版本跨通道自洽；把它 floor-up 到（可能更高的）账号高水位反而制造「同一
	// device_id 两个版本」的反关联信号。candidate 已在上面过 sanity-ceiling gate，故农场
	// 直出仍受伪造超高 UA 保护。普通号（共享上游账号）保持 unify-to-high-water 不变。
	if hasCandidate && !farmBound && !shouldUpgradeClaudeDeviceProfile(candidate, baseline) {
		hasCandidate = false
	}

	claudeDeviceProfileCacheMu.RLock()
	entry, hasCached := claudeDeviceProfileCache[cacheKey]
	cachedValid := hasCached && entry.expire.After(now) && entry.profile.UserAgent != ""
	claudeDeviceProfileCacheMu.RUnlock()

	if hasCandidate {
		if ClaudeDeviceProfileBeforeCandidateStore != nil {
			ClaudeDeviceProfileBeforeCandidateStore(candidate)
		}

		claudeDeviceProfileCacheMu.Lock()
		entry, hasCached = claudeDeviceProfileCache[cacheKey]
		cachedValid = hasCached && entry.expire.After(now) && entry.profile.UserAgent != ""
		if cachedValid {
			entry.profile = normalizeClaudeDeviceProfile(entry.profile, baseline)
		}
		// 反关联 A1：农场号跳过 floor-up-到-缓存。若农场容器被重建为更低版本，当前 candidate
		// 会低于上次缓存的 profile；普通号会保留较高缓存值（unify-to-high-water），但农场号
		// 必须逐字跟随当前容器版本，故直接落缓存并返回当前 candidate。
		if cachedValid && !farmBound && !shouldUpgradeClaudeDeviceProfile(candidate, entry.profile) {
			entry.expire = now.Add(claudeDeviceProfileTTL)
			claudeDeviceProfileCache[cacheKey] = entry
			claudeDeviceProfileCacheMu.Unlock()
			return entry.profile
		}

		claudeDeviceProfileCache[cacheKey] = claudeDeviceProfileCacheEntry{
			profile: candidate,
			expire:  now.Add(claudeDeviceProfileTTL),
		}
		claudeDeviceProfileCacheMu.Unlock()
		return candidate
	}

	if cachedValid {
		claudeDeviceProfileCacheMu.Lock()
		entry = claudeDeviceProfileCache[cacheKey]
		if entry.expire.After(now) && entry.profile.UserAgent != "" {
			entry.profile = normalizeClaudeDeviceProfile(entry.profile, baseline)
			entry.expire = now.Add(claudeDeviceProfileTTL)
			claudeDeviceProfileCache[cacheKey] = entry
			claudeDeviceProfileCacheMu.Unlock()
			return entry.profile
		}
		claudeDeviceProfileCacheMu.Unlock()
	}

	return baseline
}

// MERGE-DECISION: 保 fork wrapper ResolveClaudeDeviceProfileRequired，丢上游 home-KV 后端
// （resolveClaudeDeviceProfileHome / read*/write* / claudeDeviceProfileKVValueFromProfile / ToProfile）。
// fork 明确不采纳 home-KV（会绕过 sanity-ceiling + observation 高水位反关联）；该后端在合并树中无调用方，
// 且其依赖类型 claudeDeviceProfileKVClient / claudeDeviceProfileKVValue / 常量 claudeDeviceProfileLockTTL
// 在合并树中未定义，keep-both 无法编译。executor 入口(claude_executor_request.go:2037)调的是本 wrapper。
// ResolveClaudeDeviceProfileRequired is the context/error-returning entrypoint that
// the (upstream-restructured) claude executor request path calls. This fork keeps the
// full anti-correlation resolve — the sanity-ceiling gate, the per-account/global
// observed high-water triple, UA-suffix/entrypoint alignment inputs, and platform
// pinning — inside ResolveClaudeDeviceProfile and runs it entirely in local mode, so
// this call always succeeds and never returns an error. The error return exists only
// to satisfy the upstream call signature so the ported executor compiles unchanged.
//
// The upstream home-KV device-profile backend (homekv-backed KVGet/KVSet/KVSetNX
// locking) is intentionally NOT adopted here: in its upstream form it persists only a
// bare UA/pkg/runtime/os/arch tuple and would bypass this fork's sanity-ceiling gate
// and observation-based high-water, weakening anti-correlation. Restart persistence is
// instead handled fidelity-preservingly via the auth.Metadata high-water triple
// (claudePersistedHighWaterProfile / SeedClaudeObservedHighWaterFromAuth).
func ResolveClaudeDeviceProfileRequired(ctx context.Context, auth *cliproxyauth.Auth, apiKey string, headers http.Header, cfg *config.Config) (ClaudeDeviceProfile, error) {
	_ = ctx
	return ResolveClaudeDeviceProfile(auth, apiKey, headers, cfg), nil
}

// ApplyClaudeDeviceProfileHeaders applies a stable software identity. An optional
// UA from a confirmed native caller supplies only this request's extension fields.
func ApplyClaudeDeviceProfileHeaders(r *http.Request, profile ClaudeDeviceProfile, requestUserAgent ...string) {
	if r == nil {
		return
	}
	userAgent := profile.UserAgent
	if len(requestUserAgent) > 0 {
		stable, validStable := parseClaudeCodeUserAgent(profile.UserAgent)
		current, validCurrent := parseClaudeCodeUserAgent(requestUserAgent[0])
		if validStable && validCurrent {
			userAgent = stable.profileUserAgent
			if len(current.requestFields) > 0 {
				userAgent = strings.TrimSuffix(userAgent, ")") + "," + strings.Join(current.requestFields, ",") + ")"
			}
		}
	}
	for _, headerName := range []string{
		"User-Agent",
		"X-Stainless-Package-Version",
		"X-Stainless-Runtime-Version",
		"X-Stainless-Os",
		"X-Stainless-Arch",
	} {
		r.Header.Del(headerName)
	}
	r.Header.Set("User-Agent", userAgent)
	r.Header.Set("X-Stainless-Package-Version", profile.PackageVersion)
	r.Header.Set("X-Stainless-Runtime-Version", profile.RuntimeVersion)
	r.Header.Set("X-Stainless-Os", profile.OS)
	r.Header.Set("X-Stainless-Arch", profile.Arch)
}

// keep-both: 保 fork 全套 UA-suffix/entrypoint 对齐反关联函数（上游无）
// defaultClaudeFingerprintUserAgentSuffix is the parenthetical suffix
// "(external, cli)" used by real interactive claude-cli. It is also the suffix
// implied by the default cc_entrypoint ("cli") derived from a non-claude-code
// inbound client. Outbound UA suffix and cc_entrypoint must reference the same
// inbound-derived entrypoint, so this default is shared by both.
const defaultClaudeFingerprintUserAgentSuffix = "(external, cli)"

// claudeSdkCliEntrypointToken / claudeNormalizedCliEntrypointToken are the
// self-reported "ENTRYPOINT" field values folded by
// config.NormalizeSdkCliEntrypointEnabled: "sdk-cli" (Claude Agent SDK /
// `claude -p` non-interactive invocations, disallowed by Anthropic policy
// against subscription OAuth) is folded to "cli" (the entrypoint real
// interactive claude-cli always emits).
const (
	claudeSdkCliEntrypointToken        = "sdk-cli"
	claudeNormalizedCliEntrypointToken = "cli"
)

// claudeUserAgentSuffixPattern captures the first parenthetical block of a
// claude-cli User-Agent, e.g. the "(external, cli)" in
// "claude-cli/2.1.211 (external, cli)".
var claudeUserAgentSuffixPattern = regexp.MustCompile(`\([^)]*\)`)

// normalizeClaudeUserAgentSuffixEntrypoint folds a "sdk-cli" ENTRYPOINT field
// inside a "(USER_TYPE, ENTRYPOINT[, extra...])" suffix into "cli", when
// config.NormalizeSdkCliEntrypointEnabled(cfg) is true. Every other suffix
// (including non-sdk-cli entrypoints, or a suffix with no parenthetical
// structure) is returned unchanged. This is the outbound-UA half of the
// sdk-cli→cli normalization. The cc_entrypoint half lives in the executor:
// parseEntrypointFromUA folds the cloak / count_tokens paths (which regenerate
// the billing header from the inbound UA), and normalizeClaudeBillingEntrypoint
// folds the verbatim /v1/messages path (real claude-cli clients whose inbound
// billing header is forwarded without cloak regeneration). All three share this
// same enable switch so the UA suffix and cc_entrypoint stay paired.
func normalizeClaudeUserAgentSuffixEntrypoint(cfg *config.Config, suffix string) string {
	if !config.NormalizeSdkCliEntrypointEnabled(cfg) {
		return suffix
	}
	if !strings.HasPrefix(suffix, "(") || !strings.HasSuffix(suffix, ")") {
		return suffix
	}
	inner := suffix[1 : len(suffix)-1]
	parts := strings.Split(inner, ",")
	if len(parts) < 2 || strings.TrimSpace(parts[1]) != claudeSdkCliEntrypointToken {
		return suffix
	}
	parts[1] = " " + claudeNormalizedCliEntrypointToken
	return "(" + strings.Join(parts, ",") + ")"
}

// claudeClientUserAgentSuffix returns the parenthetical "(USER_TYPE, ENTRYPOINT)"
// block of an inbound claude-code client User-Agent. When the inbound client is
// not a claude-code client, or carries no parenthetical block, it returns the
// default "(external, cli)" suffix — which is exactly the suffix that matches the
// default cc_entrypoint ("cli") produced for such clients. This keeps the
// outbound UA suffix and the billing cc_entrypoint derived from the same source.
func claudeClientUserAgentSuffix(clientUA string) string {
	clientUA = strings.TrimSpace(clientUA)
	if !isClaudeCodeClient(clientUA) {
		return defaultClaudeFingerprintUserAgentSuffix
	}
	if match := claudeUserAgentSuffixPattern.FindString(clientUA); match != "" {
		return match
	}
	return defaultClaudeFingerprintUserAgentSuffix
}

// AlignClaudeDeviceProfileUserAgentSuffix rewrites ONLY the ENTRYPOINT token
// (second field) inside the parenthetical suffix of the stabilized outbound
// User-Agent so it mirrors the inbound claude-code client's entrypoint, while
// preserving the high-water "claude-cli/<version>" prefix, the USER_TYPE field,
// and every other parenthetical field (agent-sdk/<version>, request-extension
// fields) in place and in order.
//
// Anti-correlation invariant: the outbound UA suffix must reference the same
// inbound entrypoint as the billing cc_entrypoint. Without this alignment the
// outbound UA suffix comes from a frozen high-water device profile (which a
// single "claude --print" can seed to "sdk-cli") while cc_entrypoint is derived
// per request, producing a UA/entrypoint pair (e.g. "(external, sdk-cli)" +
// cc_entrypoint=cli) that real claude-code never emits and that Anthropic can
// detect. After this call the outbound UA suffix reflects the inbound entrypoint
// (folded per config); the billing cc_entrypoint is folded to match by
// parseEntrypointFromUA (cloak / count_tokens paths) and by
// normalizeClaudeBillingEntrypoint (the verbatim /v1/messages path), so the pair
// stays aligned across every serving path.
//
// fork(anticorr) narrow-align: only the ENTRYPOINT token is rewritten — NOT the
// whole parenthetical. A whole-block replacement with the inbound client's own
// suffix would (1) LEAK the inbound client's self-reported agent-sdk/<version>
// verbatim onto the wire instead of presenting the account's controlled
// device-profile high-water agent-sdk value, and (2) REORDER the request-extension
// fields into the inbound client's arbitrary order, overwriting the canonical
// "(external, ENTRYPOINT, agent-sdk/<ver>, <request fields...>)" layout that
// ApplyClaudeDeviceProfileHeaders built from the stabilized profile plus the
// ordered inbound request fields. Both are de-anonymizing tells. Rewriting only
// the entrypoint token keeps the version, package/runtime version, OS, arch, the
// stabilized agent-sdk high-water, and the request-field order untouched.
//
// The desired entrypoint is derived from
// normalizeClaudeUserAgentSuffixEntrypoint, which folds a "sdk-cli" entrypoint
// into "cli" when config.NormalizeSdkCliEntrypointEnabled(cfg) is true (the
// default). This keeps the outbound UA suffix paired with the cc_entrypoint
// normalization applied in the executor by parseEntrypointFromUA (cloak /
// count_tokens paths) and normalizeClaudeBillingEntrypoint (verbatim
// /v1/messages path).
func AlignClaudeDeviceProfileUserAgentSuffix(cfg *config.Config, r *http.Request, clientUA string) {
	if r == nil {
		return
	}
	outboundUA := strings.TrimSpace(r.Header.Get("User-Agent"))
	if outboundUA == "" || !isClaudeCodeClient(outboundUA) {
		return
	}
	// Derive the entrypoint the outbound suffix must present: the inbound client's
	// entrypoint, folded per config (sdk-cli→cli). A non-claude / empty inbound
	// falls back to the default "cli" token, matching the default cc_entrypoint
	// derived for such clients.
	desiredEntrypoint := claudeUserAgentSuffixEntrypointToken(
		normalizeClaudeUserAgentSuffixEntrypoint(cfg, claudeClientUserAgentSuffix(clientUA)),
	)
	loc := claudeUserAgentSuffixPattern.FindStringIndex(outboundUA)
	if loc == nil {
		// Outbound UA has no parenthetical block (unexpected for stabilized profiles,
		// but be defensive): append a minimal "(external, ENTRYPOINT)" so it stays
		// paired with cc_entrypoint without fabricating inbound extension fields.
		r.Header.Set("User-Agent", outboundUA+" (external, "+desiredEntrypoint+")")
		return
	}
	block := outboundUA[loc[0]:loc[1]]
	aligned := rewriteClaudeUserAgentSuffixEntrypoint(block, desiredEntrypoint)
	r.Header.Set("User-Agent", outboundUA[:loc[0]]+aligned+outboundUA[loc[1]:])
}

// claudeUserAgentSuffixEntrypointToken returns the ENTRYPOINT field (second field)
// of a "(USER_TYPE, ENTRYPOINT[, extra...])" suffix, or the default "cli" token
// when the suffix has no usable second field.
func claudeUserAgentSuffixEntrypointToken(suffix string) string {
	if !strings.HasPrefix(suffix, "(") || !strings.HasSuffix(suffix, ")") {
		return claudeNormalizedCliEntrypointToken
	}
	parts := strings.Split(suffix[1:len(suffix)-1], ",")
	if len(parts) < 2 {
		return claudeNormalizedCliEntrypointToken
	}
	if ep := strings.TrimSpace(parts[1]); ep != "" {
		return ep
	}
	return claudeNormalizedCliEntrypointToken
}

// rewriteClaudeUserAgentSuffixEntrypoint rewrites ONLY the ENTRYPOINT field (second
// field) of a "(USER_TYPE, ENTRYPOINT[, extra...])" block to desiredEntrypoint,
// preserving USER_TYPE, every agent-sdk / request-extension field, and their order.
// It keeps the single leading space real claude-cli emits between comma-separated
// suffix fields (" cli"). A malformed block (no parenthesis, fewer than two fields)
// is returned unchanged.
func rewriteClaudeUserAgentSuffixEntrypoint(block, desiredEntrypoint string) string {
	if !strings.HasPrefix(block, "(") || !strings.HasSuffix(block, ")") {
		return block
	}
	parts := strings.Split(block[1:len(block)-1], ",")
	if len(parts) < 2 {
		return block
	}
	parts[1] = " " + desiredEntrypoint
	return "(" + strings.Join(parts, ",") + ")"
}

// NormalizeClaudeUserAgentEntrypoint folds the "sdk-cli" ENTRYPOINT field inside
// the parenthetical suffix of a full claude-cli User-Agent string (e.g.
// "claude-cli/2.1.215 (external, sdk-cli)" -> "claude-cli/2.1.215 (external, cli)")
// when config.NormalizeSdkCliEntrypointEnabled(cfg) is true (the default). The
// "claude-cli/<version>" prefix (an account's device-profile high-water version)
// and every other field are preserved; only the first parenthetical block's
// entrypoint is rewritten.
//
// This is the token-endpoint (OAuth refresh / reauth) counterpart of the serving
// alignment done by AlignClaudeDeviceProfileUserAgentSuffix. Both reuse the exact
// same fold routine (normalizeClaudeUserAgentSuffixEntrypoint) gated by the same
// config.NormalizeSdkCliEntrypointEnabled switch, so the high-water User-Agent a
// background token refresh/reauth injects presents the same "(external, cli)"
// suffix that this account's serving requests present, instead of the frozen
// high-water "(external, sdk-cli)" suffix a single `claude --print` can seed. When
// the gate is disabled, the UA has no parenthetical block, or the entrypoint is
// not "sdk-cli", the UA is returned unchanged.
func NormalizeClaudeUserAgentEntrypoint(cfg *config.Config, ua string) string {
	match := claudeUserAgentSuffixPattern.FindString(ua)
	if match == "" {
		return ua
	}
	normalized := normalizeClaudeUserAgentSuffixEntrypoint(cfg, match)
	if normalized == match {
		return ua
	}
	return strings.Replace(ua, match, normalized, 1)
}

// DefaultClaudeVersion returns the outbound fallback version (e.g. "2.1.211"): the
// version of the device high-water no-candidate fallback profile
// (claudeNoCandidateFallbackProfile — operator claude-header-defaults when set,
// otherwise the production c6c3d3ab1 2.1.211 triple). It is the last-resort body
// billing cc_version when no device profile resolves.
//
// fork(anticorr) device-version parity: production c6c3d3ab1 read this from its
// single 2.1.211 floor. It must NOT read the 2.1.321 native-client DETECTION floor
// (defaultClaudeFingerprint*): that floor only gates detection, while every
// outbound fallback (UA, legacy identity, OAuth token UA, billing cc_version) pairs
// with the 2.1.211 fallback so a zero-observation account never egresses two
// versions.
func DefaultClaudeVersion(cfg *config.Config) string {
	profile := claudeNoCandidateFallbackProfile(cfg)
	if version := profile.VersionString(); version != "" {
		return version
	}
	// Last-resort literal must mirror the claudeNoCandidateFallbackUserAgent
	// version so a parse failure never re-introduces a stale or detection-floor
	// version.
	return "2.1.211"
}

// DefaultClaudeFingerprintUserAgent returns the baseline (floor) outbound
// User-Agent for the current config — the operator-configured
// claude-header-defaults.user-agent when set, otherwise the hardcoded floor
// constant (default "claude-cli/<ver> (external, cli)"). This is exactly the
// User-Agent ApplyClaudeLegacyDeviceHeaders floors an unconfirmed/cloaked client
// onto when device-profile stabilization is disabled, so the executor can derive
// the billing cc_entrypoint that will actually appear in that floored UA suffix
// and keep the two self-consistent (anti-correlation invariant).
func DefaultClaudeFingerprintUserAgent(cfg *config.Config) string {
	return claudeNoCandidateFallbackProfile(cfg).UserAgent
}

func ApplyClaudeLegacyDeviceHeaders(r *http.Request, ginHeaders http.Header, cfg *config.Config, confirmedClaudeCode bool, keepNewerVersions ...bool) {
	if r == nil {
		return
	}
	allowNewer := len(keepNewerVersions) > 0 && keepNewerVersions[0]
	// fork(anticorr) device-version parity: the stabilize-off identity floors onto
	// the same production fallback triple the device profile (and therefore the
	// body billing cc_version) falls back to. Using the 2.1.321 detection floor here
	// would egress a 2.1.321 UA next to a 2.1.211 cc_version on a zero-observation
	// account — a one-account-two-versions tell production never produced (its
	// legacy path and fallback floor were the same 2.1.211 constant).
	profile := claudeNoCandidateFallbackProfile(cfg)
	miscEnsure := func(name, fallback string, valid func(string) bool) {
		if current := strings.TrimSpace(r.Header.Get(name)); current != "" && (valid == nil || valid(current)) {
			return
		}
		if incoming := strings.TrimSpace(ginHeaders.Get(name)); incoming != "" && (valid == nil || valid(incoming)) {
			r.Header.Set(name, incoming)
			return
		}
		r.Header.Set(name, fallback)
	}

	if confirmedClaudeCode {
		validRuntime := func(value string) bool {
			if !allowNewer && cfg != nil && strings.TrimSpace(cfg.ClaudeHeaderDefaults.RuntimeVersion) != "" {
				return value == profile.RuntimeVersion
			}
			return plausibleClaudeRuntimeVersion(value, profile.RuntimeVersion)
		}
		validPackage := func(value string) bool {
			if !allowNewer && cfg != nil && strings.TrimSpace(cfg.ClaudeHeaderDefaults.PackageVersion) != "" {
				return value == profile.PackageVersion
			}
			return plausibleClaudePackageVersion(value, profile.PackageVersion)
		}
		miscEnsure("X-Stainless-Runtime-Version", profile.RuntimeVersion, validRuntime)
		miscEnsure("X-Stainless-Package-Version", profile.PackageVersion, validPackage)
		miscEnsure("X-Stainless-Os", mapStainlessOS(), nil)
		miscEnsure("X-Stainless-Arch", mapStainlessArch(), nil)
		if clientUA := strings.TrimSpace(ginHeaders.Get("User-Agent")); plausibleClaudeCodeUserAgent(clientUA, cfg) {
			r.Header.Set("User-Agent", clientUA)
			return
		}
		// A confirmed native client without a plausible claude-code User-Agent is
		// contradictory, so unify the whole identity to the configured profile rather
		// than trusting a copied/third-party software profile (unchanged v8 behavior).
		r.Header.Set("X-Stainless-Runtime-Version", profile.RuntimeVersion)
		r.Header.Set("X-Stainless-Package-Version", profile.PackageVersion)
		r.Header.Set("X-Stainless-Os", profile.OS)
		r.Header.Set("X-Stainless-Arch", profile.Arch)
		r.Header.Set("User-Agent", profile.UserAgent)
		return
	}

	// Unconfirmed clients on the EXPLICIT legacy (stabilize=off) path: fork(anticorr)
	// restore baseline a8ac0c20's miscEnsure passthrough for the caller-supplied
	// software profile. The operator opted OUT of device-profile stabilization, so a
	// present X-Stainless-* field passes through verbatim and only an ABSENT field falls
	// back to the configured floor; the User-Agent is still unified to the configured
	// CLI identity. The v8 restructure force-set every field to config here, dropping a
	// genuine caller's X-Stainless-* software profile on the legacy path
	// (TestApplyClaudeHeaders_DisableDeviceProfileStabilization's third-party
	// sub-request, which expects the inbound 0.10.0 / v18.0.0 / Windows / x64). OS/Arch
	// fall back to the CONFIGURED profile (not the host mapStainless*), so a
	// no-inbound-platform account still egresses its configured platform
	// (TestApplyClaudeHeaders_LegacyThirdPartyUsesStableConfiguredOSArch).
	miscEnsure("X-Stainless-Runtime-Version", profile.RuntimeVersion, nil)
	miscEnsure("X-Stainless-Package-Version", profile.PackageVersion, nil)
	miscEnsure("X-Stainless-Os", profile.OS, nil)
	miscEnsure("X-Stainless-Arch", profile.Arch, nil)
	r.Header.Set("User-Agent", profile.UserAgent)
}
