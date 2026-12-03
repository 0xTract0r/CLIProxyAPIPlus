package auth

import (
	"context"
	"errors"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

var ErrAccountSchedulingNotFound = errors.New("account scheduling target not found")
var ErrAccountSchedulingPersist = errors.New("account scheduling persistence failed")

type accountPolicyWriteKey struct{}

// UpdateAccountScheduling serializes read/merge/save/publication with live
// account updates. A failed save never publishes part of an operator patch.
func (m *Manager) UpdateAccountScheduling(ctx context.Context, id, index string, apply func(*Auth, internalconfig.AccountSchedulingConfig) error) (*Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Hold the per-auth mutation gate across the whole read-modify-save-publish,
	// exactly like Register / Update / PersistMetadataEntry (lockAuthMutation ->
	// pacingMu -> m.mu). The fork kept this operation fully atomic by persisting
	// INSIDE pacingMu+m.mu; the cancellation-hang fix moved the store I/O outside
	// both locks (persistLockedReleasePacingMu), which reopened a window where a
	// concurrent same-account writer (another policy patch, or a generic Update
	// that bumps Generation) reads a stale base and then either clobbers this
	// patch (lost update) or forces this save to be skipped by the per-auth
	// generation guard. The per-auth gate restores the fork's serialization for
	// the SAME account without re-wedging unrelated mutations (pacingMu is still
	// released across the blocking Save, so the cancellation-hang fix stands).
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, id)
	if errMutation != nil {
		return nil, errMutation
	}
	defer releaseMutation()

	m.pacingMu.Lock()
	m.mu.Lock()
	a := m.auths[id]
	if a == nil || (index != "" && a.Index != index) {
		m.mu.Unlock()
		m.pacingMu.Unlock()
		return nil, ErrAccountSchedulingNotFound
	}
	updated := a.Clone()
	if err := apply(updated, m.accountSchedulingConfig()); err != nil {
		m.mu.Unlock()
		m.pacingMu.Unlock()
		return nil, err
	}
	updated.UpdatedAt = time.Now()
	// Caller holds m.mu.Lock() (and pacingMu); use persistLockedReleasePacingMu
	// so the store I/O runs with BOTH m.mu and pacingMu released (fork persisted
	// outside pacingMu). Raw persist re-acquires m.mu via RLock and would
	// self-deadlock (sync.RWMutex is non-reentrant); plain persistLocked would
	// keep pacingMu across a blocked Save and wedge unrelated mutations. The
	// per-auth gate above still serializes concurrent same-account writers across
	// this released-lock window, so the in-memory read/commit stays atomic.
	if err := m.persistLockedReleasePacingMu(context.WithValue(ctx, accountPolicyWriteKey{}, true), updated); err != nil {
		m.mu.Unlock()
		m.pacingMu.Unlock()
		return nil, ErrAccountSchedulingPersist
	}
	m.auths[id] = updated.Clone()
	m.mu.Unlock()
	m.refreshWarmupPacingLocked()
	m.pacingMu.Unlock()
	// Release the per-auth gate before the external, possibly re-entrant hooks
	// (matches updateInternalWithStatus releasing before finishAuthUpdate). The
	// release func is idempotent (sync.Once), so the deferred release is a no-op.
	releaseMutation()
	if m.scheduler != nil {
		m.scheduler.upsertAuth(updated)
	}
	m.hook.OnAuthUpdated(ctx, updated.Clone())
	notifyPacingAdmission()
	return updated.Clone(), nil
}
