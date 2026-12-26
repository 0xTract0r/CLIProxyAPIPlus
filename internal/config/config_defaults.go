package config

import "time"

const (
	DefaultPanelGitHubRepository = "https://github.com/router-for-me/Cli-Proxy-API-Management-Center"
	DefaultPprofAddr             = "127.0.0.1:8316"
	DefaultAuthDir               = "~/.cli-proxy-api"
	// MERGE-DECISION: 保 fork 日志默认（7/30、时区 +8），上游 discovery/kvstore 默认 keep-both 并入首 const 块
	DefaultErrorLogsMaxFiles     = 10
	DefaultLogsCompressAfterDays = 7
	DefaultLogsDeleteAfterDays   = 30
	// DefaultLoggingDisplayTimezoneOffsetHours 是「人看的日志」默认显示时区偏移（小时）。
	// 默认 8 = UTC+8（东八区）。只影响日志显示/解析，不影响出站时间字段。
	DefaultLoggingDisplayTimezoneOffsetHours = 8
	DefaultDiscoveryServiceType  = "_ai-gateway._tcp"
	DefaultKVStorePath           = "kv.db"
)

const (
	DefaultQuotaSnapshotRefreshInterval            = 45 * time.Minute
	DefaultQuotaSnapshotRefreshJitter              = 10 * time.Minute
	DefaultQuotaSnapshotRefreshStartupMaxStaleness = 24 * time.Hour

	DefaultQuotaSnapshotRefreshIntervalString            = "45m"
	DefaultQuotaSnapshotRefreshJitterString              = "10m"
	DefaultQuotaSnapshotRefreshStartupMaxStalenessString = "24h"
)

const (
	ClaudeSonnetLongContextPolicyFailWithHint  = "fail_with_hint"
	ClaudeSonnetLongContextPolicyRouteToOpus1M = "route_to_opus_1m"
	ClaudeSonnetLongContextPolicyCompact       = "compact_required"
)

// Routing strategy values (RoutingConfig.Strategy). RoundRobin and FillFirst
// are the pre-existing values (named here as constants for callers that
// previously used inline string literals — see
// sdk/cliproxy/service_config.go:newRoutingSelector, which normalizes
// arbitrary user input onto these). Adaptive is new
// (openspec/changes/add-adaptive-account-scheduling): it opts into
// tier/quota-aware weighted selection driven by AccountSchedulingConfig
// (Config.AccountScheduling). Wiring is live: newRoutingSelector recognizes
// Adaptive and constructs coreauth.NewAdaptiveSelector for it, so an "adaptive"
// strategy value takes effect immediately — it is no longer a no-op that falls
// back to round-robin. Before enabling it, backfill every account's
// first_production_at anchor, or an un-anchored account is treated as brand-new
// "cold" and throttled to the tightest warm-up stage.
const (
	RoutingStrategyRoundRobin = "round-robin"
	RoutingStrategyFillFirst  = "fill-first"
	RoutingStrategyAdaptive   = "adaptive"
)

// Adaptive account-scheduling defaults
// (openspec/changes/add-adaptive-account-scheduling/design.md §5). All are
// config-overridable via Config.AccountScheduling; these are only the
// fallback values applied when a config omits the corresponding field. See
// account_scheduling.go for the config schema and DefaultAccountSchedulingConfig
// (curve defaults live there since they are composite values, not scalars).
const (
	// DefaultAccountMatureRPMLimit / Burst / ConcurrencyLimit (design §5.3):
	// calibrated above the real observed peak (~40 rpm sustained, up to ~43
	// rpm burst) on a 4.5-month unbanned production Claude Max 20x account —
	// deliberately generous so this ceiling only intervenes on pathological
	// bursts, never on normal healthy-account throughput.
	DefaultAccountMatureRPMLimit         = 45
	DefaultAccountMatureBurst            = 10
	DefaultAccountMatureConcurrencyLimit = 4

	// DefaultAccountTierWeightUnknown is the fallback base-capacity weight
	// used when a subscription tier cannot be identified (spec.md requires
	// falling back to a coarse tier rather than misjudging it into a specific
	// one). Design §5.2 does not specify this value numerically (O4 is still
	// open); set to the lowest known-tier baseline
	// (Claude pro / Codex plus = 1) so an unidentified account is neither
	// starved (weight 0) nor favored over a confirmed entry-tier account.
	// Revisit once O4 (tier map calibration against a real 5x/team/business
	// account) closes.
	DefaultAccountTierWeightUnknown = 1.0

	// Claude tier base-capacity weights (design §5.2): relative multiples of
	// the Max subscription tiers vs. the Pro baseline, matching real
	// subscription pricing multiples (Max 20x / Max 5x).
	DefaultAccountTierWeightClaudeMax20x = 20.0
	DefaultAccountTierWeightClaudeMax5x  = 5.0
	DefaultAccountTierWeightClaudePro    = 1.0

	// Codex tier base-capacity weights (design §5.2, explicitly a placeholder
	// pending O4 real-quota calibration): Codex Pro ($200) is modeled as ~10x
	// Plus ($20) usage, Plus is the baseline.
	DefaultAccountTierWeightCodexPro  = 10.0
	DefaultAccountTierWeightCodexPlus = 1.0

	// DefaultAccountSchedulingRateScale is the global default per-account
	// safety-test speed multiplier (design §8.3). 1.0 = no effect; a per-account
	// metadata override (account_scheduling.rate_scale) or this config value can
	// lower it (< 1) to throttle an account's derived rate ceilings for low-risk
	// testing, or raise it (> 1). See AccountSchedulingConfig.RateScale.
	DefaultAccountSchedulingRateScale = 1.0

	// Health-gated warm-up ramp defaults (ANCHOR-Q4,
	// openspec/changes/add-adaptive-account-scheduling/design.md §10). The gate
	// makes warm-up promotion depend on account health (early risk-control
	// signals) rather than calendar age alone: distress decelerates (only
	// lowers) the effective warm-up stage; sustained health re-ramps. design.md
	// §10 does not pin these numbers, so they are conservative fail-safe
	// defaults (revisit against real 201 data — see this slice's gaps).
	//
	// DefaultAccountHealthGateEnabled: on by default (design §10.6 "启用开关
	// default 开"). A zero-value AccountSchedulingConfig (e.g. hand-built in a
	// test that bypasses DefaultAccountSchedulingConfig) leaves it false, which
	// makes the whole gate a no-op — effective stage == age stage, i.e. exactly
	// the pre-ANCHOR-Q4 behavior.
	DefaultAccountHealthGateEnabled = true
	// DefaultAccountHealthGateFailureClusterThreshold: >= this many failed
	// requests inside the observation window = distress (recentRequests ring,
	// success/failed only — design §10.3 "近窗口失败聚簇").
	DefaultAccountHealthGateFailureClusterThreshold = 3
	// DefaultAccountHealthGateBackoffLevelThreshold: Quota.BackoffLevel (the
	// escalating plan-quota 429 backoff exponent) >= this = distress (design
	// §10.3 "429 退避计数 BackoffLevel 抬升"). 1 = any active plan-quota backoff.
	DefaultAccountHealthGateBackoffLevelThreshold = 1
	// DefaultAccountHealthGateObservationWindowMinutes: how far back the
	// recent-window failure cluster is summed. 30min ≈ 3 recentRequests buckets.
	DefaultAccountHealthGateObservationWindowMinutes = 30
	// DefaultAccountHealthGateDemoteStep: how many warm-up stages the effective
	// cap drops per distress hit (only ever lowers — fail-safe).
	DefaultAccountHealthGateDemoteStep = 1
	// DefaultAccountHealthGatePromoteCooldownMinutes: minimum time since the
	// last distress before a healthy request may re-raise the cap one stage
	// (design §10.4 "升档冷静期").
	DefaultAccountHealthGatePromoteCooldownMinutes = 30
)
