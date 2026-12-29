package auth

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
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

// unwrapProviderExecutor follows ExecutorUnwrapper chains to the innermost
// executor. A nil result or a cycle returns the last non-nil executor.
// A visited bound prevents unbounded traversal on malformed chains.
func unwrapProviderExecutor(executor ProviderExecutor) ProviderExecutor {
	visited := make(map[ProviderExecutor]struct{})
	for executor != nil {
		// Only comparable values can be hashed; non-comparable innermost
		// executors are returned directly to avoid a panic.
		if !reflect.ValueOf(executor).Comparable() {
			return executor
		}
		if _, seen := visited[executor]; seen {
			return executor
		}
		visited[executor] = struct{}{}
		unwrapper, ok := executor.(ExecutorUnwrapper)
		if !ok || unwrapper == nil {
			return executor
		}
		inner := unwrapper.Unwrap()
		if inner == nil || sameExecutor(inner, executor) {
			return executor
		}
		executor = inner
	}
	return nil
}

// sameExecutor reports whether two executors are the same published or owned
// instance without panicking on non-comparable values.
func sameExecutor(a, b ProviderExecutor) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !reflect.ValueOf(a).Comparable() || !reflect.ValueOf(b).Comparable() {
		return false
	}
	return a == b
}

// ExecutorRevision returns the monotonic revision for a provider's executor
// registration. Each RegisterExecutor and UnregisterExecutor advances it.
func (m *Manager) ExecutorRevision(provider string) uint64 {
	if m == nil {
		return 0
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.executorRevisions[provider]
}

// RegisterExecutor registers a provider executor with the manager.
func (m *Manager) RegisterExecutor(executor ProviderExecutor) {
	m.RegisterExecutorWithRevision(executor)
}

// RegisterExecutorWithRevision registers a provider executor and returns the
// provider's executor revision captured under the same lock as publication,
// so callers can correlate the revision with this exact registration.
func (m *Manager) RegisterExecutorWithRevision(executor ProviderExecutor) uint64 {
	if executor == nil {
		return 0
	}
	provider := strings.TrimSpace(executor.Identifier())
	if provider == "" {
		return 0
	}

	var replaced ProviderExecutor
	var toReschedule []string
	var revision uint64
	m.mu.Lock()
	replaced = m.executors[provider]
	m.executors[provider] = executor
	if m.executorRevisions == nil {
		m.executorRevisions = make(map[string]uint64)
	}
	m.executorRevisions[provider]++
	revision = m.executorRevisions[provider]
	for id, auth := range m.auths {
		if auth != nil && strings.EqualFold(executorKeyFromAuth(auth), provider) {
			toReschedule = append(toReschedule, id)
		}
	}
	m.mu.Unlock()

	for _, id := range toReschedule {
		m.queueRefreshReschedule(id)
	}

	if replaced == nil || sameExecutor(replaced, executor) {
		return revision
	}
	replacedOwned := unwrapProviderExecutor(replaced)
	executorOwned := unwrapProviderExecutor(executor)
	// Rewrapping the identical owned executor must not close its sessions.
	if replacedOwned != nil && sameExecutor(replacedOwned, executorOwned) {
		return revision
	}
	if replacedOwned != nil && executorOwned != nil && !sameExecutor(replacedOwned, executorOwned) {
		if sharer, ok := replacedOwned.(ExecutionSessionSharer); ok && sharer != nil && sharer.SharesExecutionSessionsWith(executorOwned) {
			return revision
		}
	}
	if sharer, ok := replaced.(ExecutionSessionSharer); ok && sharer != nil && sharer.SharesExecutionSessionsWith(executor) {
		return revision
	}
	if closer, ok := replaced.(ExecutionSessionCloser); ok && closer != nil {
		closer.CloseExecutionSession(CloseAllExecutionSessionsID)
		return revision
	}
	if replacedOwned != nil && !sameExecutor(replacedOwned, replaced) {
		if closer, ok := replacedOwned.(ExecutionSessionCloser); ok && closer != nil {
			closer.CloseExecutionSession(CloseAllExecutionSessionsID)
		}
	}
	return revision
}

// UnregisterExecutor removes the executor associated with the provider key.
func (m *Manager) UnregisterExecutor(provider string) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return
	}
	m.mu.Lock()
	delete(m.executors, provider)
	if m.executorRevisions == nil {
		m.executorRevisions = make(map[string]uint64)
	}
	m.executorRevisions[provider]++
	m.mu.Unlock()
}

// Register inserts a new auth entry into the manager.
func (m *Manager) Register(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth == nil {
		return nil, nil
	}
	// MERGE-DECISION: keep-both — 先做 fork runtime 水合（per-account proxy_url / managed headers），
	// 再做上游 metadata 规范化 + 权重校验。
	// Fork: hydrate runtime-only fields (per-account proxy_url, managed/custom
	// headers) from metadata before the scheduler and executors observe the auth.
	hydrateRuntimeFields(auth)
	NormalizeCredentialMetadata(auth.Metadata)
	if errWeight := ValidateAuthWeight(auth); errWeight != nil {
		return nil, fmt.Errorf("register auth: %w", errWeight)
	}
	if auth.ID == "" {
		auth.ID = uuid.NewString()
	}
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, auth.ID)
	if errMutation != nil {
		return nil, errMutation
	}
	defer releaseMutation()
	now := time.Now()
	if auth.Generation == 0 {
		auth.Generation = 1
	}
	if auth.CreatedAt.IsZero() {
		auth.CreatedAt = now
	}
	if auth.AdoptedAt.IsZero() {
		auth.AdoptedAt = now
	}
	if auth.AdoptedGrantHash == "" {
		auth.AdoptedGrantHash = AuthGrantFingerprint(auth)
	}
	auth.UpdatedAt = now
	cooldownStateChanged := normalizeModelStates(auth)
	seedInitialForceCooldownDeadlines(auth)
	if auth.Disabled || auth.Status == StatusDisabled {
		cooldownStateChanged = clearCooldownStateForAuth(auth, now) || cooldownStateChanged
	} else if m.cooldownDisabledForAuth(auth) {
		cooldownStateChanged = clearDisabledCooldownStateForAuth(auth, now) || cooldownStateChanged
	}
	auth.EnsureIndex()
	// MERGE-DECISION: keep-both — fork 先取 pacingMu+mu 并把既有 account-limit policy（rate_scale 等）
	// 保留到新注册的凭证上，再接上游 epoch/credential-version/antigravity/persist 逻辑，最后统一 authClone。
	authClone := auth.Clone()
	m.pacingMu.Lock()
	m.mu.Lock()
	preserveAccountLimitPolicy(authClone, m.auths[auth.ID])
	auth = authClone.Clone()
	if m.authEpochs == nil {
		m.authEpochs = make(map[string]uint64)
	}
	if m.authEpochs[auth.ID] != 0 && strings.EqualFold(auth.Provider, "antigravity") {
		// Invalidate the old snapshot before saving the replacement. The auth
		// mutation gate also excludes publication from the old registration.
		m.mu.Unlock()
		if errInvalidate := invalidateLocalAntigravityModelEnums(ctx, auth); errInvalidate != nil {
			return nil, fmt.Errorf("register auth %s: invalidate model enums: %w", auth.ID, errInvalidate)
		}
		auth.antigravityEnumRegistration = newAntigravityEnumRegistration()
		m.mu.Lock()
	}
	if existing, exists := m.auths[auth.ID]; exists && existing != nil && existing.RegistrationEpoch > m.authEpochs[auth.ID] {
		m.authEpochs[auth.ID] = existing.RegistrationEpoch
	}
	if auth.RegistrationEpoch > m.authEpochs[auth.ID] {
		m.authEpochs[auth.ID] = auth.RegistrationEpoch
	}
	m.authEpochs[auth.ID]++
	if auth.RegistrationEpoch != 0 {
		auth.CopilotCatalog = nil
	}
	auth.RegistrationEpoch = m.authEpochs[auth.ID]
	if existing, exists := m.auths[auth.ID]; exists && existing != nil {
		auth.CredentialVersion = max(auth.CredentialVersion, existing.CredentialVersion) + 1
	} else if auth.CredentialVersion == 0 {
		auth.CredentialVersion = 1
	}
	auth.Generation = 1
	aliasTableBeforeSave := m.oauthModelAlias.Load()
	// Serialize this credential, but release the manager lock during store I/O.
	// Persist failures stay non-fatal, but must not be silent: a restart would
	// lose the credential that only exists in memory.
	if errPersist := m.persistLockedReleasePacingMu(ctx, auth); errPersist != nil {
		log.WithFields(log.Fields{"auth_id": auth.ID, "credential": auth.ID, "provider": auth.Provider}).Warnf("failed to persist registered auth %s (%s): %v", auth.Provider, auth.ID, errPersist)
	}
	if m.authEpochs[auth.ID] != auth.RegistrationEpoch {
		m.mu.Unlock()
		return nil, fmt.Errorf("auth %s changed registration during persistence", auth.ID)
	}
	if m.oauthModelAlias.Load() != aliasTableBeforeSave {
		cooldownStateChanged = m.migrateAuthAliasModelStatesLocked(auth, nil, now, false) || cooldownStateChanged
		if len(auth.ModelStates) > 0 {
			updateAggregatedAvailability(auth, now)
		}
	}
	auth.ClearFileSnapshot()
	authClone = auth.Clone()
	m.auths[auth.ID] = authClone
	m.notifyAuthChangeLocked(auth.ID)
	// Snapshot before unlocking: MarkResult mutates the published auth in place.
	var schedulerSnapshot *Auth
	if m.scheduler != nil {
		schedulerSnapshot = authClone.Clone()
	}
	m.mu.Unlock()
	// MERGE-DECISION: keep-both — fork 重建 warmup pacing 并释放 pacingMu（refreshWarmupPacingLocked 需
	// 持有 pacingMu），再做上游的早释放 mutation 锁（releaseMutation 用 sync.Once 幂等，与 defer 不冲突）。
	m.refreshWarmupPacingLocked()
	m.pacingMu.Unlock()
	releaseMutation()
	if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil {
		m.scheduler.upsertAuth(schedulerSnapshot)
	}
	m.structuralEpoch.Add(1)
	m.queueRefreshReschedule(auth.ID)
	m.hook.OnAuthRegistered(ctx, auth.Clone())
	if cooldownStateChanged {
		m.persistCooldownStates(context.Background())
	}
	return auth.Clone(), nil
}

type updateAuthMode int

const (
	updateModeReplace updateAuthMode = iota
	updateModeRefresh
	updateModePrepare
)

// UpdatePreparedAuth atomically merges request preparation results into the latest runtime auth
// under the manager lock, preserving concurrent modifications without modifying refresh lifecycle fields.
func (m *Manager) UpdatePreparedAuth(ctx context.Context, base, updated *Auth) (*Auth, error) {
	return m.updateInternal(ctx, base, updated, updateModePrepare)
}

func (m *Manager) updatePreparedAuthStrict(ctx context.Context, base, updated *Auth) (*Auth, bool, bool, error) {
	return m.updateInternalWithStatus(ctx, base, updated, updateModePrepare, true)
}

// UpdateRefreshedAuth atomically merges refresh results into the latest runtime auth
// under the manager lock, preserving concurrent modifications (proxy_url, notes, weights, etc.).
func (m *Manager) UpdateRefreshedAuth(ctx context.Context, base, updated *Auth) (*Auth, error) {
	return m.updateInternal(ctx, base, updated, updateModeRefresh)
}

func (m *Manager) updateRefreshedAuthWithStatus(ctx context.Context, base, updated *Auth) (*Auth, bool, bool, error) {
	return m.updateInternalWithStatus(ctx, base, updated, updateModeRefresh, false)
}

// Update replaces an existing auth entry and notifies hooks.
func (m *Manager) Update(ctx context.Context, auth *Auth) (*Auth, error) {
	return m.updateInternal(ctx, nil, auth, updateModeReplace)
}

// Modify loads the latest auth for id while holding the per-auth mutation gate,
// applies edit to a clone of that auth, and commits the result through the
// standard persistence and publication path. It returns (nil, false, nil) if
// the auth is not present when the gate is acquired.
func (m *Manager) Modify(ctx context.Context, id string, expectedEpoch uint64, edit func(*Auth) error) (*Auth, bool, error) {
	id = strings.TrimSpace(id)
	if m == nil || id == "" || edit == nil {
		return nil, false, nil
	}
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, id)
	if errMutation != nil {
		return nil, false, errMutation
	}
	defer releaseMutation()

	m.mu.RLock()
	existing, ok := m.auths[id]
	var current *Auth
	var currentEpoch uint64
	if ok && existing != nil {
		current = existing.Clone()
		currentEpoch = existing.RegistrationEpoch
		if m.authEpochs != nil && m.authEpochs[id] > currentEpoch {
			currentEpoch = m.authEpochs[id]
		}
	}
	m.mu.RUnlock()
	if current == nil {
		return nil, false, nil
	}
	if expectedEpoch != 0 && expectedEpoch < currentEpoch {
		return nil, false, fmt.Errorf("update auth %s: stale registration epoch %d < %d", id, expectedEpoch, currentEpoch)
	}
	if errEdit := edit(current); errEdit != nil {
		return nil, false, errEdit
	}
	if expectedEpoch != 0 {
		current.RegistrationEpoch = expectedEpoch
	}
	committedAuth, didCommit, persistCooldown, errUpdate := m.updateInternalLocked(ctx, nil, current, updateModeReplace)
	releaseMutation()
	if errUpdate == nil && didCommit && committedAuth != nil {
		m.finishAuthUpdate(ctx, committedAuth, persistCooldown)
	}
	return committedAuth, errUpdate == nil && didCommit && committedAuth != nil, errUpdate
}

func (m *Manager) updateInternal(ctx context.Context, base, auth *Auth, mode updateAuthMode) (*Auth, error) {
	committedAuth, _, _, err := m.updateInternalWithStatus(ctx, base, auth, mode, false)
	return committedAuth, err
}

func (m *Manager) updateInternalWithStatus(ctx context.Context, base, auth *Auth, mode updateAuthMode, strictPrepareVersion bool) (*Auth, bool, bool, error) {
	if auth == nil || auth.ID == "" {
		return nil, false, false, nil
	}
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, auth.ID)
	if errMutation != nil {
		return nil, false, false, errMutation
	}
	committedAuth, didCommit, baseSuperseded, persistCooldown, err := m.updateInternalLockedWithOptions(ctx, base, auth, mode, strictPrepareVersion)
	releaseMutation()
	if err == nil && didCommit && committedAuth != nil {
		m.finishAuthUpdate(ctx, committedAuth, persistCooldown)
	}
	return committedAuth, didCommit, baseSuperseded, err
}

// finishAuthUpdate runs post-commit side effects after the per-auth mutation
// gate has been released, preserving the original update ordering in which
// hooks and scheduler updates could re-enter manager operations.
func (m *Manager) finishAuthUpdate(ctx context.Context, committed *Auth, persistCooldown bool) {
	if committed == nil {
		return
	}
	if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil {
		m.scheduler.upsertAuth(committed.Clone())
	}
	m.structuralEpoch.Add(1)
	m.queueRefreshReschedule(committed.ID)
	// MERGE-FIX: 外部 hook 永远不应继承 refresh-result 写标记。该标记只覆盖
	// updateInternalLockedWithOptions 里那一次权威保存；若 hook 内部再发 Update（嵌套写），
	// 必须让旧写回滚守卫（persist_policy.go 的 isRefreshResultWrite）重新生效，否则会绕过时钟跳变保护。
	m.hook.OnAuthUpdated(withoutRefreshResultWrite(ctx), committed.Clone())
	if persistCooldown {
		m.persistCooldownStates(context.Background())
	}
}

// updateInternalLocked assumes the caller already holds the per-auth
// mutation lock. It only commits manager state; callers run
// finishAuthUpdate after releasing the gate. persistCooldownStates is also
// deferred by callers because it may re-enter manager operations.
// updateInternalLocked commits an update while the caller holds the gate.
// The second return value reports whether this call actually committed new
// state (versus returning the current snapshot for a discarded stale
// update); only real commits may run post-commit side effects.
func (m *Manager) updateInternalLocked(ctx context.Context, base, auth *Auth, mode updateAuthMode) (committedAuth *Auth, committed bool, persistCooldown bool, err error) {
	committedAuth, committed, _, persistCooldown, err = m.updateInternalLockedWithOptions(ctx, base, auth, mode, false)
	return committedAuth, committed, persistCooldown, err
}

func (m *Manager) updateInternalLockedWithOptions(ctx context.Context, base, auth *Auth, mode updateAuthMode, strictPrepareVersion bool) (committedAuth *Auth, committed bool, baseSuperseded bool, persistCooldown bool, err error) {
	if auth == nil || auth.ID == "" {
		return nil, false, false, false, nil
	}
	NormalizeCredentialMetadata(auth.Metadata)
	if errWeight := ValidateAuthWeight(auth); errWeight != nil {
		return nil, false, false, false, fmt.Errorf("update auth: %w", errWeight)
	}
	isFileSnapshot := mode == updateModeReplace && auth.HasFileSnapshot()
	if isFileSnapshot {
		m.mu.RLock()
		existing, ok := m.auths[auth.ID]
		m.mu.RUnlock()
		if !ok || existing == nil {
			return nil, false, false, false, nil
		}
		// Validate file snapshot freshness under the per-auth mutation gate
		// without holding m.mu across filesystem I/O.
		if !auth.FileSnapshotMatchesDisk() {
			m.mu.RLock()
			current := m.auths[auth.ID].Clone()
			m.mu.RUnlock()
			return current, false, false, false, nil
		}
	}
	// Fork: hydrate runtime-only fields (per-account proxy_url, managed/custom
	// headers) from metadata before merging into the live entry.
	hydrateRuntimeFields(auth)
	m.pacingMu.Lock()
	m.mu.Lock()
	existing, ok := m.auths[auth.ID]
	if !ok || existing == nil {
		m.mu.Unlock()
		// MERGE-DECISION: keep-both — 采上游 5 返回签名 + epoch/credential-version/stale 守卫，fork 在
		// 本函数持有 pacingMu（见上方 480 与成功路径 886 的 refreshWarmupPacingLocked），故给上游每条早
		// 返回补 m.pacingMu.Unlock()（紧跟 m.mu.Unlock()），避免泄漏 pacingMu 死锁。
		m.pacingMu.Unlock()
		return nil, false, false, false, nil
	}
	if m.authEpochs == nil {
		m.authEpochs = make(map[string]uint64)
	}
	if existing.RegistrationEpoch > m.authEpochs[auth.ID] {
		m.authEpochs[auth.ID] = existing.RegistrationEpoch
	}
	if (mode == updateModeRefresh || mode == updateModePrepare) && base != nil && existing.RegistrationEpoch != base.RegistrationEpoch {
		m.mu.Unlock()
		m.pacingMu.Unlock()
		return nil, false, true, false, fmt.Errorf("update auth %s: stale registration epoch %d != %d", auth.ID, base.RegistrationEpoch, existing.RegistrationEpoch)
	}
	baseSuperseded = base != nil && (existing.CredentialVersion != base.CredentialVersion || CredentialsChanged(base, existing))
	// Do not let an in-flight refresh overwrite credentials committed after its snapshot.
	if mode == updateModeRefresh && baseSuperseded {
		if auth.CodexRefreshPatch == nil || !auth.CodexRefreshPatch.CanApplyTo(existing.Metadata) {
			current := existing.Clone()
			m.mu.Unlock()
			m.pacingMu.Unlock()
			// Discarded stale refresh: committed=false so callers do not
			// run finishAuthUpdate for a state this call did not change.
			return current, false, true, false, nil
		}
	}
	if mode == updateModePrepare && strictPrepareVersion && baseSuperseded {
		current := existing.Clone()
		m.mu.Unlock()
		m.pacingMu.Unlock()
		return current, false, true, false, nil
	}
	if mode == updateModeRefresh {
		merged := MergeRefreshedAuth(base, existing, auth)
		if merged != nil {
			if merged.Disabled || merged.Status == StatusDisabled {
				merged.RefreshFailures = auth.RefreshFailures
			}
			auth = merged
			NormalizeCredentialMetadata(auth.Metadata)
		}
	} else if mode == updateModePrepare {
		merged := MergePreparedAuth(base, existing, auth)
		if merged != nil {
			auth = merged
			NormalizeCredentialMetadata(auth.Metadata)
		}
	}
	if auth.RegistrationEpoch != 0 && auth.RegistrationEpoch < m.authEpochs[auth.ID] {
		m.mu.Unlock()
		m.pacingMu.Unlock()
		return nil, false, true, false, fmt.Errorf("update auth %s: stale registration epoch %d < %d", auth.ID, auth.RegistrationEpoch, m.authEpochs[auth.ID])
	}
	if auth.RegistrationEpoch >= m.authEpochs[auth.ID] {
		m.authEpochs[auth.ID] = auth.RegistrationEpoch
	} else if auth.RegistrationEpoch == 0 {
		auth.RegistrationEpoch = m.authEpochs[auth.ID]
	}
	if !auth.indexAssigned && auth.Index == "" {
		auth.Index = existing.Index
		auth.indexAssigned = existing.indexAssigned
	}
	if isFileSnapshot && auth.CreatedAt.IsZero() {
		auth.CreatedAt = existing.CreatedAt
	}
	auth.Success = existing.Success
	auth.Failed = existing.Failed
	auth.recentRequests = existing.recentRequests
	// MERGE-DECISION: keep-both — 先保 fork account-limit policy（rate_scale）、ModelStates 继承，以及
	// 防旧写回滚守卫（isRefreshResultWrite 跳过刚成功 refresh 的写、token-owned 字段防回滚、auto-quarantine
	// 锁防回滚），再接上游 antigravity/copilot catalog/generation/credential-version 推进。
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
	auth.antigravityEnumRegistration = existing.antigravityEnumRegistration
	if existing.CopilotCatalog != nil || auth.CopilotCatalog != nil {
		// An unversioned file reload or stale clone cannot replace newer discovery.
		// A different account or upstream must discover its own permissions.
		switch {
		case existing.Provider != auth.Provider || auth.Disabled || auth.Status == StatusDisabled ||
			authMetadataString(existing, "base_url") != authMetadataString(auth, "base_url") ||
			authMetadataString(existing, "account_id") != authMetadataString(auth, "account_id") ||
			authRefreshToken(existing) != authRefreshToken(auth):
			auth.CopilotCatalog = copilot.UnavailableCatalog
		case auth.CopilotCatalog == nil || auth.Generation < existing.Generation || isFileSnapshot:
			auth.CopilotCatalog = existing.CopilotCatalog
		}
	}
	if auth.Generation <= existing.Generation {
		auth.Generation = existing.Generation + 1
	} else {
		auth.Generation++
	}
	existingVersion := existing.CredentialVersion
	if existingVersion == 0 {
		existingVersion = 1
	}
	credChanged := CredentialsChanged(existing, auth)
	if credChanged {
		auth.CredentialVersion = max(auth.CredentialVersion, existingVersion) + 1
	} else {
		auth.CredentialVersion = existingVersion
	}
	cooldownStateChanged := false
	now := time.Now()
	if !existing.Disabled && existing.Status != StatusDisabled && !auth.Disabled && auth.Status != StatusDisabled {
		if isFileSnapshot {
			auth.ModelStates = existing.ModelStates
			auth.LastRefreshedAt = existing.LastRefreshedAt
			if !credChanged {
				auth.NextRefreshAfter = existing.NextRefreshAfter
				auth.RefreshFailures = existing.RefreshFailures
			}
		} else if len(auth.ModelStates) == 0 && len(existing.ModelStates) > 0 {
			auth.ModelStates = existing.ModelStates
		}
		if isFileSnapshot || (credChanged && mode == updateModeReplace && existing.Quota.Exceeded && existing.Quota.NextRecoverAt.After(now) && !auth.Quota.NextRecoverAt.After(now)) {
			if (auth.Status == "" || auth.Status == StatusActive) && existing.Status != "" {
				auth.Status = existing.Status
			}
			if auth.StatusMessage == "" {
				auth.StatusMessage = existing.StatusMessage
			}
			auth.Unavailable = existing.Unavailable
			auth.NextRetryAfter = existing.NextRetryAfter
			if auth.LastError == nil && existing.LastError != nil {
				auth.LastError = cloneError(existing.LastError)
			}
			observation := mergeQuotaObservation(auth.Quota, existing.Quota)
			auth.Quota = existing.Quota.Clone()
			auth.Quota.ObservedAt = observation.ObservedAt
			auth.Quota.Signals = observation.Signals
			auth.cooldownRecordedSeq = existing.cooldownRecordedSeq
			auth.forceCooldownUntil = existing.forceCooldownUntil
			auth.quotaForceCooldownUntil = existing.quotaForceCooldownUntil
			auth.credQuotaForceUntil = existing.credQuotaForceUntil
			auth.credentialRetryAfter = existing.credentialRetryAfter
			auth.nonAuthCredentialRetryAfter = existing.nonAuthCredentialRetryAfter
			auth.nonAuthCredentialLastError = cloneError(existing.nonAuthCredentialLastError)
			auth.nonQuotaCooldownUntil = existing.nonQuotaCooldownUntil
			auth.forceCooldownSeeded = existing.forceCooldownSeeded
		}
		clearedAuthGrantRetry := false
		if credChanged || mode == updateModeRefresh {
			applyPreservedRejectedTokens(existing, auth, mode == updateModeRefresh)
			applyPreservedRenewalState(existing, auth, mode, now)
			if auth.RejectedAccessToken == "" || authAccessToken(auth) != auth.RejectedAccessToken {
				auth.RefreshFailures = 0
				if credChanged && mode != updateModeRefresh && auth.NextRefreshAfter.Equal(existing.NextRefreshAfter) {
					if authHasUnchangedRejectedRefreshToken(auth) {
						if exp, ok := auth.AccessTokenExpirationTime(); ok && !exp.IsZero() && exp.After(now) {
							auth.NextRefreshAfter = exp
						} else {
							auth.NextRefreshAfter = time.Time{}
						}
					} else {
						auth.NextRefreshAfter = time.Time{}
					}
				}
				canServeWithAccessToken := !auth.RequiresSignIn || auth.HasValidAccessToken(now)
				if canServeWithAccessToken {
					preserveNonAuth := mode == updateModeRefresh ||
						(credChanged && authRefreshToken(existing) != "" && authRefreshToken(existing) == authRefreshToken(auth))
					if reconcileAuthGrantCooldownAfterRefresh(auth, existing, preserveNonAuth, now) {
						clearedAuthGrantRetry = true
						cooldownStateChanged = true
					} else if !auth.Quota.NextRecoverAt.After(now) && auth.Unavailable && !auth.NextRetryAfter.After(now) && !auth.credentialRetryAfter.After(now) && !effectiveAuthForceUntil(auth).After(now) {
						auth.Unavailable = false
						auth.NextRetryAfter = time.Time{}
						auth.cooldownRecordedSeq = 0
						auth.forceCooldownUntil = time.Time{}
						auth.quotaForceCooldownUntil = time.Time{}
						auth.credentialRetryAfter = time.Time{}
						auth.nonAuthCredentialRetryAfter = time.Time{}
						auth.nonAuthCredentialLastError = nil
						auth.nonQuotaCooldownUntil = time.Time{}
						auth.LastError = nil
						auth.StatusMessage = ""
						auth.Status = StatusActive
						cooldownStateChanged = true
					}
				}
				if canServeWithAccessToken {
					resumed := clearUnauthorizedModelStates(auth, now)
					if len(resumed) > 0 {
						cooldownStateChanged = true
					}
				} else if auth.RequiresSignIn && !auth.HasValidAccessToken(now) {
					auth.Unavailable = true
					auth.Status = StatusError
					if auth.StatusMessage == "" {
						if existing.StatusMessage != "" {
							auth.StatusMessage = existing.StatusMessage
						} else {
							auth.StatusMessage = "unauthorized (refresh token invalid)"
						}
					}
					if auth.LastError == nil {
						if existing.LastError != nil {
							auth.LastError = cloneError(existing.LastError)
						} else if auth.RefreshError != nil {
							auth.LastError = refreshAccessError(auth, auth.RefreshError.Message, false, hasUnauthorizedAuthFailure(existing))
							if auth.LastError.Code == "refresh_outcome_unknown" {
								auth.StatusMessage = auth.LastError.Message
							}
						}
					}
				}
			}
		} else {
			applyPreservedRejectedTokens(existing, auth, false)
			applyPreservedRenewalState(existing, auth, mode, now)
		}
		// A refresh that confirms quota restoration (issue #6690) releases the
		// credential-wide cooldown early; otherwise the active credential
		// quota below is preserved exactly as before.
		devinQuotaRestored := mode == updateModeRefresh && applyDevinQuotaRestoration(auth, existing, now)
		if devinQuotaRestored {
			cooldownStateChanged = true
		} else if existing.Quota.Exceeded && existing.Quota.Reason == "credential_quota" && existing.Quota.NextRecoverAt.After(now) {
			auth.Unavailable = existing.Unavailable
			if clearedAuthGrantRetry {
				auth.NextRetryAfter = existing.Quota.NextRecoverAt
				if existing.forceCooldownUntil.After(auth.NextRetryAfter) {
					auth.NextRetryAfter = existing.forceCooldownUntil
				}
				if auth.credentialRetryAfter.After(auth.NextRetryAfter) {
					auth.NextRetryAfter = auth.credentialRetryAfter
				}
			} else {
				auth.NextRetryAfter = existing.NextRetryAfter
				if auth.credentialRetryAfter.After(auth.NextRetryAfter) {
					auth.NextRetryAfter = auth.credentialRetryAfter
				}
			}
			// Preserve cooldown fields; keep the newest observation snapshot.
			observation := mergeQuotaObservation(auth.Quota, existing.Quota)
			auth.Quota = existing.Quota
			auth.Quota.ObservedAt = observation.ObservedAt
			auth.Quota.Signals = observation.Signals
			auth.cooldownRecordedSeq = existing.cooldownRecordedSeq
			auth.forceCooldownUntil = existing.forceCooldownUntil
			auth.quotaForceCooldownUntil = existing.quotaForceCooldownUntil
			auth.credQuotaForceUntil = existing.credQuotaForceUntil
			if !clearedAuthGrantRetry {
				auth.credentialRetryAfter = existing.credentialRetryAfter
				auth.nonAuthCredentialRetryAfter = existing.nonAuthCredentialRetryAfter
				auth.nonAuthCredentialLastError = cloneError(existing.nonAuthCredentialLastError)
				auth.nonQuotaCooldownUntil = existing.nonQuotaCooldownUntil
			}
			auth.forceCooldownSeeded = existing.forceCooldownSeeded
			if auth.Status == StatusActive {
				auth.Status = existing.Status
			}
		} else if !credChanged && mode == updateModeReplace && existing.forceCooldownUntil.After(now) && !auth.NextRetryAfter.After(now) {
			auth.Unavailable = existing.Unavailable
			auth.NextRetryAfter = existing.NextRetryAfter
			auth.cooldownRecordedSeq = existing.cooldownRecordedSeq
			auth.forceCooldownUntil = existing.forceCooldownUntil
			auth.quotaForceCooldownUntil = existing.quotaForceCooldownUntil
			auth.credQuotaForceUntil = existing.credQuotaForceUntil
			auth.credentialRetryAfter = existing.credentialRetryAfter
			auth.nonAuthCredentialRetryAfter = existing.nonAuthCredentialRetryAfter
			auth.nonAuthCredentialLastError = cloneError(existing.nonAuthCredentialLastError)
			auth.nonQuotaCooldownUntil = existing.nonQuotaCooldownUntil
			auth.forceCooldownSeeded = existing.forceCooldownSeeded
			if auth.LastError == nil && existing.LastError != nil {
				auth.LastError = cloneError(existing.LastError)
			}
			if auth.StatusMessage == "" {
				auth.StatusMessage = existing.StatusMessage
			}
			if auth.Status == StatusActive {
				auth.Status = existing.Status
			}
		}
		// Invariant: never leave a self-contradictory "quarantined but active"
		// persisted view. The reconcile branches above (Path A's
		// Unavailable/Status reset at the clearedAuthGrantRetry else-if, and
		// Path B's reconcileAuthGrantCooldownAfterRefresh success path) may clear
		// Status/Unavailable after a successful token refresh. But a successful
		// refresh only proves the refresh_token is still renewable -- it is NOT
		// one of the two sanctioned signals that lift the automatic terminal-auth
		// quarantine lock (a real successful request via MarkResult, or a
		// completed re-auth). While AutoQuarantined is still set, keep the derived
		// status fields in sync with the lock the selector actually gates on
		// (selector.go isAuthBlockedForModel). One guard at the end of this
		// non-disabled reconcile branch covers every sub-path above. Mirrors
		// markAutoQuarantine and the management anticorr sync-back guard
		// (a8ac0c20).
		if auth.AutoQuarantined {
			auth.Status = StatusQuarantined
			auth.StatusMessage = AutoQuarantineStatusMessage
			auth.Unavailable = true
		}
	} else {
		applyPreservedRejectedTokens(existing, auth, mode == updateModeRefresh)
		applyPreservedRenewalState(existing, auth, mode, now)
		// Refresh updates must retain their outcome rather than the pending job marker.
		if mode != updateModeRefresh {
			if !credChanged {
				auth.LastRefreshedAt = existing.LastRefreshedAt
				auth.NextRefreshAfter = existing.NextRefreshAfter
				auth.RefreshFailures = existing.RefreshFailures
			} else if authHasUnchangedRejectedRefreshToken(auth) {
				if exp, ok := auth.AccessTokenExpirationTime(); ok && !exp.IsZero() && exp.After(now) {
					auth.NextRefreshAfter = exp
				} else {
					auth.NextRefreshAfter = time.Time{}
				}
			}
		}
	}
	auth.UpdatedAt = now
	cooldownStateChanged = m.migrateAuthAliasModelStatesLocked(auth, nil, now, false) || cooldownStateChanged
	seedInitialForceCooldownDeadlines(auth)
	if auth.Disabled || auth.Status == StatusDisabled {
		cooldownStateChanged = clearCooldownStateForAuth(auth, now) || cooldownStateChanged
	} else if m.cooldownDisabledForAuth(auth) {
		cooldownStateChanged = clearDisabledCooldownStateForAuth(auth, now) || cooldownStateChanged
	}
	if existing.Metadata != nil {
		if persistedHints, hasHints := existing.Metadata["antigravity_capability_hints"]; hasHints {
			if auth.Metadata == nil {
				auth.Metadata = make(map[string]any)
			}
			auth.Metadata["antigravity_capability_hints"] = persistedHints
		}
	}
	auth.EnsureIndex()
	// Save before publication, including the transactional Meta mint path.
	// Runtime-only changes made during I/O are merged below, never overwritten.
	existingBeforeSave := existing.Clone()
	refreshPatchBeforeSave := auth.CodexRefreshPatch
	persistMetaMint := (mode == updateModePrepare || mode == updateModeRefresh) && strings.EqualFold(strings.TrimSpace(auth.Provider), "meta")
	if errPersist := m.persistLockedReleasePacingMu(ctx, auth); errPersist != nil {
		// A minted Meta key must reach the store before requests can use it.
		if persistMetaMint {
			m.mu.Unlock()
			m.pacingMu.Unlock() // MERGE-REVIEW: release fork pacingMu on this upstream early-return path.
			return nil, false, baseSuperseded, false, fmt.Errorf("persist meta auth: %w", errPersist)
		}
		// Ordinary persistence failures remain non-fatal, but never silent.
		log.WithFields(log.Fields{"auth_id": auth.ID, "credential": auth.ID, "provider": auth.Provider}).Warnf("failed to persist updated auth %s (%s): %v", auth.Provider, auth.ID, errPersist)
	}
	if m.authEpochs[auth.ID] != auth.RegistrationEpoch {
		m.mu.Unlock()
		m.pacingMu.Unlock() // MERGE-REVIEW: release fork pacingMu on this upstream early-return path.
		return nil, false, true, false, fmt.Errorf("auth %s changed registration during persistence", auth.ID)
	}
	mergeAuthSaveDelta(auth, existingBeforeSave, existing, false)
	if m.migrateAuthAliasModelStatesLocked(auth, nil, now, false) {
		cooldownStateChanged = true
		updateAggregatedAvailability(auth, now)
	}
	if (auth.RejectedAccessToken == "" && existing.RejectedAccessToken != "") || (auth.RejectedSIWCAccessToken == "" && existing.RejectedSIWCAccessToken != "") {
		probe := auth.Clone()
		probe.CodexRefreshPatch = refreshPatchBeforeSave
		applyPreservedRejectedTokens(existing, probe, mode == updateModeRefresh)
		auth.RejectedAccessToken = probe.RejectedAccessToken
		auth.RejectedSIWCAccessToken = probe.RejectedSIWCAccessToken
	}
	if existing.RequiresSignIn != existingBeforeSave.RequiresSignIn ||
		!equalErrorPtr(existing.RefreshError, existingBeforeSave.RefreshError) ||
		existing.RejectedRefreshToken != existingBeforeSave.RejectedRefreshToken ||
		existing.RejectedSIWCRefreshToken != existingBeforeSave.RejectedSIWCRefreshToken ||
		existing.RenewalWarnedRefreshToken != existingBeforeSave.RenewalWarnedRefreshToken ||
		!existing.RenewalEventAt.Equal(existingBeforeSave.RenewalEventAt) ||
		existing.InferenceVerified != existingBeforeSave.InferenceVerified ||
		!existing.LastInferenceVerifiedAt.Equal(existingBeforeSave.LastInferenceVerifiedAt) ||
		existing.RenewalVerified != existingBeforeSave.RenewalVerified ||
		!existing.LastRenewalVerifiedAt.Equal(existingBeforeSave.LastRenewalVerifiedAt) {
		probe := auth.Clone()
		probe.CodexRefreshPatch = refreshPatchBeforeSave
		applyPreservedRenewalState(existing, probe, mode, now)
		auth.RequiresSignIn = probe.RequiresSignIn
		auth.RefreshError = probe.RefreshError
		auth.RejectedRefreshToken = probe.RejectedRefreshToken
		auth.RejectedSIWCRefreshToken = probe.RejectedSIWCRefreshToken
		auth.RenewalWarnedRefreshToken = probe.RenewalWarnedRefreshToken
		auth.RenewalEventAt = probe.RenewalEventAt
		auth.AdoptedAt = probe.AdoptedAt
		auth.AdoptedGrantHash = probe.AdoptedGrantHash
		auth.InferenceVerified = probe.InferenceVerified
		auth.LastInferenceVerifiedAt = probe.LastInferenceVerifiedAt
		auth.RenewalVerified = probe.RenewalVerified
		auth.LastRenewalVerifiedAt = probe.LastRenewalVerifiedAt
		if authHasUnchangedRejectedRefreshToken(auth) && !existingBeforeSave.RequiresSignIn {
			if exp, okExp := auth.AccessTokenExpirationTime(); okExp && !exp.IsZero() && exp.After(now) {
				if auth.NextRefreshAfter.IsZero() || auth.NextRefreshAfter.Before(exp) {
					auth.NextRefreshAfter = exp
				}
			}
		}
	}
	if existing.Generation >= auth.Generation {
		auth.Generation = existing.Generation + 1
	}
	auth.ClearFileSnapshot()
	authClone := auth.Clone()
	m.auths[auth.ID] = authClone
	// MERGE-DECISION: keep-both — 上游收尾（watcher 通知 + scheduler 快照 + 权重遗忘判定）在 mu 内先算好，
	// 释放 mu 后做 fork 收尾（warmup pacing 重建 + pacingMu 释放、API key alias 重建、refresh 重排、
	// 外部 hook OnAuthUpdated 带 withoutRefreshResultWrite 守卫）。notifyAuthChangeLocked 只通知内部 watcher、
	// 与外部 hook.OnAuthUpdated 互补，二者都保留。
	// MERGE-REVIEW: fork 原 `if clearedCooldown { persistCooldownStates }` 的 clearedCooldown 变量在本次合并前
	// 已随更早的冲突解析丢失声明（全函数仅此一处引用），cooldown 持久化改由返回值 cooldownStateChanged(persistCooldown)
	// 交给调用方，故移除该内联块，待 lead 确认是否需恢复。
	m.notifyAuthChangeLocked(auth.ID)
	// Snapshot before unlocking: MarkResult mutates the published auth in place.
	var schedulerSnapshot *Auth
	if m.scheduler != nil {
		schedulerSnapshot = authClone.Clone()
	}
	shouldForgetWeighted := authClone.Disabled ||
		authClone.Status == StatusDisabled ||
		(authWeight(existingBeforeSave) > 0 && authWeight(authClone) <= 0) ||
		executorKeyFromAuth(existingBeforeSave) != executorKeyFromAuth(authClone)
	forgetEpoch := authClone.RegistrationEpoch
	forgetGen := authClone.Generation
	m.mu.Unlock()
	m.refreshWarmupPacingLocked()
	m.pacingMu.Unlock()
	_ = schedulerSnapshot
	if shouldForgetWeighted {
		m.forgetWeightedAuthUpTo(authClone.ID, forgetEpoch, forgetGen)
	}
	// MERGE-FIX: 这里只保留 fork 专属的 warmup pacing / pacingMu 收尾（上方 909-910）。
	// 合并曾把 rebuildAPIKeyModelAlias / queueRefreshReschedule / 外部 hook.OnAuthUpdated 一并内联到此，
	// 但本函数所有调用方（updateInternalWithStatus / Modify / selection）在释放 mutation gate 后都会跑
	// finishAuthUpdate，由它统一做这三件事（上游单点通知语义）。内联版本会让每次提交重复触发外部
	// hook.OnAuthUpdated（RejectsReplacedAccount 观察到 updates=2），还在 gate 仍持有时就触发，与上游
	// “hook 在 gate 释放后触发、可安全 re-enter” 的设计冲突。故移除内联三件事，交回 finishAuthUpdate
	// （其中 hook 的 refresh-result 标记剥离见 finishAuthUpdate）。durable 持久化仍由上方
	// persistLockedReleasePacingMu 做一次。
	return auth.Clone(), true, baseSuperseded, cooldownStateChanged, nil
}

func equalErrorPtr(a, b *Error) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Code == b.Code && a.Message == b.Message && a.Retryable == b.Retryable && a.HTTPStatus == b.HTTPStatus
}

// Remove deletes an auth from runtime state without persisting.
// Disk and token-store deletion must be handled by the caller.
func (m *Manager) Remove(ctx context.Context, id string) {
	m.RemoveIf(ctx, id, nil)
}

// RemoveIf deletes an auth from runtime state while holding the per-auth
// mutation gate when predicate is nil or returns true for the current auth.
func (m *Manager) RemoveIf(ctx context.Context, id string, predicate func(*Auth) bool) bool {
	// MERGE-DECISION: keep-both — 采上游 Remove→RemoveIf 拆分，fork 的 pacing admission 通知移进实际实现，
	// 账号移除后唤醒 pacing 准入等待者（notifyPacingAdmission 为包级函数，nil-safe）。
	defer notifyPacingAdmission()
	if m == nil {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	releaseMutation := m.lockAuthMutation(id)
	defer releaseMutation()

	if predicate != nil {
		m.mu.RLock()
		snapshot := m.auths[id]
		if snapshot != nil {
			snapshot = snapshot.Clone()
		}
		m.mu.RUnlock()
		if !predicate(snapshot) {
			return false
		}
	}

	m.pacingMu.Lock()
	m.mu.Lock()
	existing := m.auths[id]
	if existing == nil {
		m.mu.Unlock()
		m.pacingMu.Unlock()
		return false
	}
	provider := strings.TrimSpace(existing.Provider)
	delete(m.auths, id)
	// MERGE-DECISION: keep-both — fork 的 persistedPolicies 清理 + 上游的 watcher 通知。
	m.persistedPolicies.Delete(id)
	m.notifyAuthChangeLocked(id)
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
	if m.authEpochs == nil {
		m.authEpochs = make(map[string]uint64)
	}
	if existing.RegistrationEpoch > m.authEpochs[id] {
		m.authEpochs[id] = existing.RegistrationEpoch
	}
	m.authEpochs[id]++
	tombstoneEpoch := m.authEpochs[id]
	m.mu.Unlock()
	// MERGE-DECISION: keep-both — fork 释放 pacingMu + 上游权重遗忘与早释放 mutation 锁（sync.Once 幂等）。
	m.pacingMu.Unlock()
	m.forgetWeightedAuthUpTo(id, tombstoneEpoch, ^uint64(0))
	releaseMutation()

	if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil {
		m.scheduler.RecordRemovalTombstone(id, tombstoneEpoch)
	}
	m.structuralEpoch.Add(1)
	m.queueRefreshUnschedule(id)
	m.invalidateSessionAffinity(id)

	if provider != "" {
		if exec, ok := m.Executor(provider); ok && exec != nil {
			if authCloser, okAuthCloser := exec.(AuthExecutionSessionCloser); okAuthCloser && authCloser != nil {
				authCloser.CloseAuthExecutionSessions(id)
			} else if closer, okCloser := exec.(ExecutionSessionCloser); okCloser {
				closer.CloseExecutionSession(CloseAllExecutionSessionsID)
			}
		}
	}
	m.persistCooldownStates(context.Background())
	return true
}

func (m *Manager) invalidateSessionAffinity(authID string) {
	if m == nil || authID == "" {
		return
	}
	sel := m.Selector()
	if invalidator, ok := sel.(interface{ InvalidateAuth(string) }); ok && invalidator != nil {
		invalidator.InvalidateAuth(authID)
	}
}

func (m *Manager) forgetWeightedAuthUpTo(authID string, maxEpoch, maxGen uint64) {
	if m == nil || authID == "" {
		return
	}
	sel := m.Selector()
	if epochForgetter, ok := sel.(interface {
		ForgetAuthUpTo(string, uint64, uint64)
	}); ok && epochForgetter != nil {
		epochForgetter.ForgetAuthUpTo(authID, maxEpoch, maxGen)
		return
	}
	if forgetter, ok := sel.(interface{ ForgetAuth(string) }); ok && forgetter != nil {
		forgetter.ForgetAuth(authID)
	}
}

// Load resets manager state from the backing store.
func (m *Manager) Load(ctx context.Context) error {
	// Exclude complete Save/publication transactions, including new registrations
	// not yet present in auths. Never wait for this barrier while holding m.mu.
	lockCtx := ctx
	if lockCtx == nil {
		lockCtx = context.Background()
	}
	if errAcquire := m.authLoadGate.Acquire(lockCtx, math.MaxInt64); errAcquire != nil {
		return errAcquire
	}
	defer m.authLoadGate.Release(math.MaxInt64)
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
	// MERGE-DECISION: keep-both — fork 先取 pacingMu（本函数末尾 refreshWarmupPacingLocked 需持有），再做
	// 上游的 antigravity 重引入检测与失效处理，然后取 mu。注意 antigravity 失效的 error return 发生在持有
	// pacingMu、未持 mu 时，必须先释放 pacingMu 再返回，避免死锁。
	m.pacingMu.Lock()
	// A reload can also reintroduce an ID previously removed from this
	// manager. Invalidate those registrations, not an ordinary warm startup.
	var reintroduced []*Auth
	m.mu.RLock()
	for _, auth := range items {
		if auth != nil && m.authEpochs[auth.ID] != 0 && m.auths[auth.ID] == nil && strings.EqualFold(auth.Provider, "antigravity") {
			reintroduced = append(reintroduced, auth)
		}
	}
	m.mu.RUnlock()
	if errInvalidate := invalidateLocalAntigravityModelEnums(lockCtx, reintroduced...); errInvalidate != nil {
		m.pacingMu.Unlock()
		return fmt.Errorf("load auths: invalidate model enums: %w", errInvalidate)
	}
	m.mu.Lock()
	now := time.Now()
	previousAuths := m.auths
	m.auths = make(map[string]*Auth, len(items))
	if m.authEpochs == nil {
		m.authEpochs = make(map[string]uint64, len(items))
	}
	for _, auth := range items {
		if auth == nil || auth.ID == "" {
			continue
		}
		NormalizeCredentialMetadata(auth.Metadata)
		if errWeight := ValidateAuthWeight(auth); errWeight != nil {
			continue
		}
		auth.EnsureIndex()
		_ = m.migrateAuthAliasModelStatesLocked(auth, nil, now, false)
		seedInitialForceCooldownDeadlines(auth)
		if len(auth.ModelStates) > 0 {
			updateAggregatedAvailability(auth, now)
		}
		auth.CopilotCatalog = nil
		knownRegistration := m.authEpochs[auth.ID] != 0
		m.authEpochs[auth.ID] = max(m.authEpochs[auth.ID], auth.RegistrationEpoch) + 1
		auth.RegistrationEpoch = m.authEpochs[auth.ID]
		auth.Generation = 1
		if prev, exists := previousAuths[auth.ID]; exists && prev != nil {
			auth.antigravityEnumRegistration = prev.antigravityEnumRegistration
			auth.CredentialVersion = max(auth.CredentialVersion, prev.CredentialVersion)
			if CredentialsChanged(prev, auth) {
				auth.CredentialVersion++
			}
		} else if knownRegistration && strings.EqualFold(auth.Provider, "antigravity") {
			auth.antigravityEnumRegistration = newAntigravityEnumRegistration()
		}
		if auth.CredentialVersion == 0 {
			auth.CredentialVersion = 1
		}
		m.auths[auth.ID] = auth.Clone()
	}

	type removalTombstone struct {
		id    string
		epoch uint64
	}
	var removedTombstones []removalTombstone
	for prevID := range previousAuths {
		if _, exists := m.auths[prevID]; !exists {
			m.authEpochs[prevID]++
			removedTombstones = append(removedTombstones, removalTombstone{
				id:    prevID,
				epoch: m.authEpochs[prevID],
			})
		}
	}

	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}
	m.rebuildAPIKeyModelAliasLocked(cfg)
	for id := range m.authChangeWatchers {
		m.notifyAuthChangeLocked(id)
	}
	m.mu.Unlock()
	// MERGE-DECISION: keep-both — fork 重建 warmup pacing 并释放 pacingMu（refreshWarmupPacingLocked 需
	// 持有 pacingMu），再做上游的移除 tombstone 记录、权重遗忘与结构 epoch 自增。
	m.refreshWarmupPacingLocked()
	m.pacingMu.Unlock()

	if m.scheduler != nil {
		for _, rt := range removedTombstones {
			m.scheduler.RecordRemovalTombstone(rt.id, rt.epoch)
		}
	}
	for _, rt := range removedTombstones {
		m.forgetWeightedAuthUpTo(rt.id, rt.epoch, ^uint64(0))
	}
	m.structuralEpoch.Add(1)
	m.syncScheduler()
	return nil
}

type authPersistLock struct {
	mu             sync.Mutex
	lastEpoch      uint64
	lastGeneration uint64
}

func (m *Manager) persist(ctx context.Context, auth *Auth) error {
	m.mu.RLock()
	store := m.store
	m.mu.RUnlock()
	if store == nil || auth == nil {
		return nil
	}
	if errWeight := ValidateAuthWeight(auth); errWeight != nil {
		return fmt.Errorf("persist auth: %w", errWeight)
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
	// MERGE-DECISION: keep-both — 采上游 per-auth persistLocks 的 epoch/generation 排序 + foreground 存储门控
	// （防旧注册覆盖新注册），并把 fork 的账号限额 policy 保留穿进实际 save：延迟到达的 token/header refresh
	// 不得覆盖更新的、已成功持久化的 operator policy patch（limit_overrides/temporary_limits/speed_profile/
	// warmup_mode/warmup_period_days）。fork 原全局 policyPersistenceMu 的序列化职责由 per-auth pLock 覆盖
	// （persistedPolicies 为 sync.Map，按 auth.ID 键并发安全）。
	policyToSave := func() *Auth {
		toSave := auth
		saveCtx := ctx
		if saveCtx == nil {
			saveCtx = context.Background()
		}
		if explicit, _ := saveCtx.Value(accountPolicyWriteKey{}).(bool); !explicit {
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
		return toSave
	}
	recordPersistedPolicy := func(saved *Auth) {
		policy := &Auth{Metadata: map[string]any{}}
		preserveAccountLimitPolicy(policy, saved)
		m.persistedPolicies.Store(auth.ID, policy)
	}

	lockVal, _ := m.persistLocks.LoadOrStore(auth.ID, &authPersistLock{})
	pLock, _ := lockVal.(*authPersistLock)
	if pLock != nil {
		pLock.mu.Lock()
		defer pLock.mu.Unlock()
		if auth.RegistrationEpoch < pLock.lastEpoch || (auth.RegistrationEpoch == pLock.lastEpoch && auth.Generation < pLock.lastGeneration) {
			return nil
		}
		pLock.lastEpoch = auth.RegistrationEpoch
		pLock.lastGeneration = auth.Generation
		if shouldSkipPersist(ctx) {
			return nil
		}
		releaseFg, errWait := m.beginForegroundStoreSave(ctx)
		if errWait != nil {
			return errWait
		}
		defer releaseFg()
		toSave := policyToSave()
		_, err := store.Save(ctx, toSave)
		if err == nil {
			recordPersistedPolicy(toSave)
		}
		return err
	}

	if shouldSkipPersist(ctx) {
		return nil
	}
	releaseFg, errWait := m.beginForegroundStoreSave(ctx)
	if errWait != nil {
		return errWait
	}
	defer releaseFg()
	toSave := policyToSave()
	_, err := store.Save(ctx, toSave)
	if err == nil {
		recordPersistedPolicy(toSave)
	}
	return err
}
