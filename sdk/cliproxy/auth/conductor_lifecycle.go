package auth

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// SetRetryConfig updates retry attempts, credential retry limit and cooldown wait interval.
//
// fork(harden-account-scheduling-limiter ERR-2): maxRetryCredentials default wiring.
// yaml cannot distinguish an omitted max-retry-credentials from an explicit 0, so both
// land here as 0 and now default to internalconfig.DefaultMaxRetryCredentials (2) --
// bounding the cross-credential failover blast radius of one failed request instead of
// the legacy "walk every available credential" behavior. A negative value (e.g. -1) is
// the explicit escape hatch for that legacy unbounded behavior: it is stored as 0, which
// conductor_execution.go's `maxRetryCredentials > 0` cap check already treats as
// unbounded. A positive value is used as-is. Negative values must reach this call
// un-clamped -- see the matching fork notes in internal/config/parse.go and
// internal/config/config_load.go.
func (m *Manager) SetRetryConfig(retry int, maxRetryInterval time.Duration, maxRetryCredentials int) {
	if m == nil {
		return
	}
	if retry < 0 {
		retry = 0
	}
	switch {
	case maxRetryCredentials == 0:
		maxRetryCredentials = internalconfig.DefaultMaxRetryCredentials
	case maxRetryCredentials < 0:
		maxRetryCredentials = 0
	}
	if maxRetryInterval < 0 {
		maxRetryInterval = 0
	}
	m.requestRetry.Store(int32(retry))
	m.maxRetryCredentials.Store(int32(maxRetryCredentials))
	m.maxRetryInterval.Store(maxRetryInterval.Nanoseconds())
}

// RegisterExecutor registers a provider executor with the manager.
func (m *Manager) RegisterExecutor(executor ProviderExecutor) {
	if executor == nil {
		return
	}
	provider := strings.TrimSpace(executor.Identifier())
	if provider == "" {
		return
	}

	var replaced ProviderExecutor
	m.mu.Lock()
	replaced = m.executors[provider]
	m.executors[provider] = executor
	m.mu.Unlock()

	if replaced == nil || replaced == executor {
		return
	}
	if closer, ok := replaced.(ExecutionSessionCloser); ok && closer != nil {
		closer.CloseExecutionSession(CloseAllExecutionSessionsID)
	}
}

// UnregisterExecutor removes the executor associated with the provider key.
func (m *Manager) UnregisterExecutor(provider string) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return
	}
	m.mu.Lock()
	delete(m.executors, provider)
	m.mu.Unlock()
}

// Register inserts a new auth entry into the manager.
func (m *Manager) Register(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth == nil {
		return nil, nil
	}
	// Fork: hydrate runtime-only fields (per-account proxy_url, managed/custom
	// headers) from metadata before the scheduler and executors observe the auth.
	hydrateRuntimeFields(auth)
	if auth.ID == "" {
		auth.ID = uuid.NewString()
	}
	now := time.Now()
	clearedCooldown := false
	if m.cooldownDisabledForAuth(auth) || auth.Disabled || auth.Status == StatusDisabled {
		clearedCooldown = clearCooldownStateForAuth(auth, now)
	}
	auth.EnsureIndex()
	authClone := auth.Clone()
	m.pacingMu.Lock()
	m.mu.Lock()
	preserveAccountLimitPolicy(authClone, m.auths[auth.ID])
	auth = authClone.Clone()
	m.auths[auth.ID] = authClone
	m.mu.Unlock()
	m.refreshWarmupPacingLocked()
	m.pacingMu.Unlock()
	if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil {
		m.scheduler.upsertAuth(authClone)
	}
	m.queueRefreshReschedule(auth.ID)
	_ = m.persist(ctx, auth)
	m.hook.OnAuthRegistered(ctx, auth.Clone())
	if clearedCooldown {
		m.persistCooldownStates(ctx)
	}
	return auth.Clone(), nil
}

// Update replaces an existing auth entry and notifies hooks.
func (m *Manager) Update(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth == nil || auth.ID == "" {
		return nil, nil
	}
	// Fork: hydrate runtime-only fields (per-account proxy_url, managed/custom
	// headers) from metadata before merging into the live entry.
	hydrateRuntimeFields(auth)
	m.pacingMu.Lock()
	m.mu.Lock()
	existing, ok := m.auths[auth.ID]
	if !ok || existing == nil {
		m.mu.Unlock()
		m.pacingMu.Unlock()
		return nil, nil
	}
	if !auth.indexAssigned && auth.Index == "" {
		auth.Index = existing.Index
		auth.indexAssigned = existing.indexAssigned
	}
	auth.Success = existing.Success
	auth.Failed = existing.Failed
	auth.recentRequests = existing.recentRequests
	preserveAccountLimitPolicy(auth, existing)
	if !existing.Disabled && existing.Status != StatusDisabled && !auth.Disabled && auth.Status != StatusDisabled {
		if len(auth.ModelStates) == 0 && len(existing.ModelStates) > 0 {
			auth.ModelStates = existing.ModelStates
		}
	}
	// Guard against a stale write-back rolling token state backwards: if a
	// refresh advanced the stored tokens after the caller cloned this auth,
	// keep the newer token-owned fields while still applying the caller's
	// non-token metadata changes. Writes carrying a successful upstream refresh
	// result skip this guard: the rotated token is authoritative, and local
	// timestamps on the stored record may be future-dated after a clock jump.
	if !isRefreshResultWrite(ctx) && preserveNewerTokenOwnedFields(auth, existing) {
		logEntryWithRequestID(ctx).WithField("auth_id", auth.ID).Warn("auth update carried stale token-owned fields; preserved newer stored token state")
	}
	// Guard against a stale write-back silently rolling back the automatic
	// terminal-auth quarantine lock: a caller that cloned this auth before a
	// concurrent MarkResult quarantined it would otherwise wholesale-overwrite
	// the live entry with its unaware zero-value quarantine fields.
	if preserveQuarantineFieldsOnStaleWriteback(auth, existing) {
		logEntryWithRequestID(ctx).WithField("auth_id", auth.ID).Warn("auth update carried stale auto-quarantine fields; preserved live quarantine state")
	}
	// Guard against a stale write-back silently rolling back the terminal
	// reauth-required lock: a background quota-snapshot poll whose manager.List()
	// clone predates a completed re-auth would otherwise resurrect the cleared
	// lock (or, symmetrically, clear a freshly-set lock) by wholesale-overwriting
	// the live entry. Keyed off the in-memory reauthLockStateAt freshness clock,
	// parallel to the quarantine guard above. Left ungated by isRefreshResultWrite
	// (like the quarantine guard, unlike the token guard): the reauth lock is a
	// terminal "this credential is bad" lock the selector gates on, and the
	// freshness clock -- not the write's provenance -- is what decides the winner.
	if preserveReauthLockFieldsOnStaleWriteback(auth, existing) {
		logEntryWithRequestID(ctx).WithField("auth_id", auth.ID).Warn("auth update carried stale reauth-lock fields; preserved live reauth state")
	}
	now := time.Now()
	clearedCooldown := false
	if m.cooldownDisabledForAuth(auth) || auth.Disabled || auth.Status == StatusDisabled {
		clearedCooldown = clearCooldownStateForAuth(auth, now)
	}
	auth.EnsureIndex()
	authClone := auth.Clone()
	m.auths[auth.ID] = authClone
	m.mu.Unlock()
	m.refreshWarmupPacingLocked()
	m.pacingMu.Unlock()
	if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil {
		m.scheduler.upsertAuth(authClone)
	}
	m.queueRefreshReschedule(auth.ID)
	_ = m.persist(ctx, auth)
	// The refresh-result marker only covers this write; nested hook writes must
	// keep the stale write-back guard.
	m.hook.OnAuthUpdated(withoutRefreshResultWrite(ctx), auth.Clone())
	if clearedCooldown {
		m.persistCooldownStates(ctx)
	}
	return auth.Clone(), nil
}

// Remove deletes an auth from runtime state without persisting.
// Disk and token-store deletion must be handled by the caller.
func (m *Manager) Remove(ctx context.Context, id string) {
	defer notifyPacingAdmission()
	if m == nil {
		return
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	_ = ctx

	m.pacingMu.Lock()
	m.mu.Lock()
	existing := m.auths[id]
	if existing == nil {
		m.mu.Unlock()
		m.pacingMu.Unlock()
		return
	}
	provider := strings.TrimSpace(existing.Provider)
	delete(m.auths, id)
	m.persistedPolicies.Delete(id)
	if m.modelPoolOffsets != nil {
		delete(m.modelPoolOffsets, id)
	}
	for sessionID, sessionAuths := range m.homeRuntimeAuths {
		if sessionAuths == nil {
			continue
		}
		delete(sessionAuths, id)
		if len(sessionAuths) == 0 {
			delete(m.homeRuntimeAuths, sessionID)
		}
	}
	m.mu.Unlock()
	m.pacingMu.Unlock()

	if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil {
		m.scheduler.removeAuth(id)
	}
	m.queueRefreshUnschedule(id)
	m.invalidateSessionAffinity(id)

	if provider != "" {
		if exec, ok := m.Executor(provider); ok && exec != nil {
			if closer, okCloser := exec.(ExecutionSessionCloser); okCloser {
				closer.CloseExecutionSession(CloseAllExecutionSessionsID)
			}
		}
	}
	m.persistCooldownStates(ctx)
}

func (m *Manager) invalidateSessionAffinity(authID string) {
	if m == nil || authID == "" {
		return
	}
	if invalidator, ok := m.selector.(interface{ InvalidateAuth(string) }); ok && invalidator != nil {
		invalidator.InvalidateAuth(authID)
	}
}

// Load resets manager state from the backing store.
func (m *Manager) Load(ctx context.Context) error {
	m.mu.RLock()
	store := m.store
	m.mu.RUnlock()
	if store == nil {
		return nil
	}
	items, err := store.List(ctx)
	if err != nil {
		return err
	}
	m.pacingMu.Lock()
	m.mu.Lock()
	m.auths = make(map[string]*Auth, len(items))
	for _, auth := range items {
		if auth == nil || auth.ID == "" {
			continue
		}
		auth.EnsureIndex()
		m.auths[auth.ID] = auth.Clone()
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}
	m.rebuildAPIKeyModelAliasLocked(cfg)
	m.mu.Unlock()
	m.refreshWarmupPacingLocked()
	m.pacingMu.Unlock()
	m.syncScheduler()
	return nil
}

func (m *Manager) persist(ctx context.Context, auth *Auth) error {
	if m.store == nil || auth == nil {
		return nil
	}
	if shouldSkipPersist(ctx) {
		return nil
	}
	if IsConfigAPIKeyAuth(auth) {
		return nil
	}
	if auth.Attributes != nil {
		if v := strings.ToLower(strings.TrimSpace(auth.Attributes["runtime_only"])); v == "true" {
			return nil
		}
	}
	if IsPluginVirtualAuth(auth) {
		return nil
	}
	// Skip persistence when metadata is absent (e.g., runtime-only auths).
	if auth.Metadata == nil {
		return nil
	}
	// Every writer shares the same storage boundary. A delayed token/header
	// refresh must not overwrite a newer, successfully persisted operator patch.
	m.policyPersistenceMu.Lock()
	defer m.policyPersistenceMu.Unlock()
	toSave := auth
	if ctx == nil {
		ctx = context.Background()
	}
	explicit, _ := ctx.Value(accountPolicyWriteKey{}).(bool)
	if !explicit {
		if current, ok := m.persistedPolicies.Load(auth.ID); ok {
			policy := current.(*Auth)
			_, fixed := accountSchedulingRawValue(policy.Metadata, "limit_overrides")
			_, temporary := accountSchedulingRawValue(policy.Metadata, "temporary_limits")
			_, profile := accountSchedulingRawValue(policy.Metadata, "speed_profile")
			_, mode := accountSchedulingRawValue(policy.Metadata, "warmup_mode")
			_, period := accountSchedulingRawValue(policy.Metadata, "warmup_period_days")
			if fixed || temporary || profile || mode || period {
				toSave = auth.Clone()
				preserveAccountLimitPolicy(toSave, policy)
			}
		}
	}
	_, err := m.store.Save(ctx, toSave)
	if err == nil {
		policy := &Auth{Metadata: map[string]any{}}
		preserveAccountLimitPolicy(policy, toSave)
		m.persistedPolicies.Store(auth.ID, policy)
	}
	return err
}
