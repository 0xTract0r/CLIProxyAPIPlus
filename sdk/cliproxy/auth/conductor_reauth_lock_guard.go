package auth

import "reflect"

// reauthRequiredLockStatusMessage is the Status/StatusMessage and LastError.Code
// marker markRefreshReauthRequiredWithReason stamps on a credential whose refresh
// token was rejected as terminal. preserveReauthLockFieldsOnStaleWriteback uses
// it to recognise (and reset) a stale clone's lingering in-memory reauth display
// without clobbering an unrelated error state.
const reauthRequiredLockStatusMessage = "reauth_required"

// reauthLockMetadataKeys is the full set of Metadata keys a terminal
// reauth-required lock owns, so the stale-write-back guard can reconcile all of
// them to the live entry in one pass. Two groups:
//
//   - The lock keys written verbatim by markRefreshReauthRequiredWithReason and
//     cleared by a completed re-auth (clearStaleReauthLockOnSave) or an operator
//     refresh re-enable (clearAuthReauthRequiredLock). These are owned by this
//     package, so they are listed as the exact literals that function writes.
//   - The derived quota-probe runtime observations a completed re-auth
//     deliberately drops (the management package's reauthRuntimeMetadataKeys).
//     A background quota-snapshot poll whose List() clone predates a re-auth
//     would otherwise write these pre-re-auth observations back onto the
//     recovered record. Their string values are mirrored here as literals
//     because the auth package cannot import the management package (that package
//     imports this one). A drift test in the management package
//     (TestReauthRuntimeMetadataKeysGuardedAgainstStaleWriteback) asserts every
//     reauthRuntimeMetadataKeys entry stays covered by IsReauthLockMetadataKey.
var reauthLockMetadataKeys = []string{
	// Lock keys written by markRefreshReauthRequiredWithReason.
	"reauth_required",
	"refresh_status",
	"refresh_error_code",
	"refresh_disabled_reason",
	"refresh_disabled",
	"refresh_disabled_at",
	"last_refresh_error",
	// Derived quota-probe runtime observations dropped on re-auth (management
	// reauthRuntimeMetadataKeys).
	"quota_refresh_status",
	"quota_refresh_error",
	"quota_next_refresh_after",
	"quota_refresh_http_status",
	"quota_refresh_retry_after_seconds",
}

var reauthLockMetadataKeySet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(reauthLockMetadataKeys))
	for _, key := range reauthLockMetadataKeys {
		set[key] = struct{}{}
	}
	return set
}()

// IsReauthLockMetadataKey reports whether key is one of the Metadata keys the
// reauth-lock stale-write-back guard protects. Exported so a management-package
// drift test can assert its reauthRuntimeMetadataKeys stay covered here (the auth
// package cannot import the management package to share the constants directly).
func IsReauthLockMetadataKey(key string) bool {
	_, ok := reauthLockMetadataKeySet[key]
	return ok
}

// reauthMetadataValue returns the value of a protected reauth-lock key and
// whether it was present on the record.
func reauthMetadataValue(a *Auth, key string) (any, bool) {
	if a == nil || a.Metadata == nil {
		return nil, false
	}
	v, ok := a.Metadata[key]
	return v, ok
}

// reauthLockStateDiffers reports whether incoming and existing disagree on any
// protected reauth-lock Metadata key (by presence or value). The reauth lock is
// authoritative in Metadata -- the selector gates on isReauthRequiredMetadata --
// so matching metadata means there is nothing to roll back even if the two
// records' display fields happen to differ.
func reauthLockStateDiffers(incoming, existing *Auth) bool {
	for _, key := range reauthLockMetadataKeys {
		iv, iok := reauthMetadataValue(incoming, key)
		ev, eok := reauthMetadataValue(existing, key)
		if iok != eok {
			return true
		}
		if iok && !reflect.DeepEqual(iv, ev) {
			return true
		}
	}
	return false
}

// preserveReauthLockFieldsOnStaleWriteback guards the terminal reauth-required
// lock against being silently rolled back by a stale in-flight clone, exactly
// the way preserveQuarantineFieldsOnStaleWriteback guards the auto-quarantine
// lock and preserveNewerTokenOwnedFields guards token material.
//
// The motivating race (see conductor_lifecycle.go Update): a completed re-auth
// clears the reauth lock, writes a fresh token and stamps the live entry's
// reauthLockStateAt; meanwhile the background quota-snapshot poller
// (internal/api/handlers/management/quota_snapshots.go) took a point-in-time
// manager.List() clone BEFORE the re-auth landed and, a second or two later,
// calls manager.Update with that stale clone -- whose Metadata still carries the
// old reauth_required lock keys (and old quota-failure observations). A plain
// wholesale overwrite would resurrect the lock, leaving the account stuck
// reauth_required even though the operator just re-authenticated. The two
// Manager.Update guards that already existed -- preserveNewerTokenOwnedFields
// (token keys) and preserveQuarantineFieldsOnStaleWriteback (quarantine keys) --
// do not cover the reauth-lock keys, so without this guard the reauth lock is the
// one terminal lock a stale clone can still roll back.
//
// Staleness is decided by reauthLockStateAt, an in-memory-only freshness clock
// stamped on every reauth-lock mutation (set: markRefreshReauthRequiredWithReason;
// clear: ClearCredentialUnauthorized, or StampReauthLockState from the management
// recovery paths) and preserved unchanged by Auth.Clone. A strictly-older
// incoming clock means the incoming record predates the live entry's last reauth
// decision, so the live (existing) reauth-lock view must win -- in BOTH
// directions: a stale clone must not roll a cleared lock back to set, and must
// not roll a freshly-set lock back to cleared. A same-or-newer incoming clock is
// trusted as-is (a completed re-auth, or a fresh probe-set lock), so legitimate
// recoveries and escalations still apply unchanged.
//
// Like the quarantine guard it only reconciles the reauth-lock-owned fields;
// unrelated field changes the stale caller carried still apply (this is a
// targeted field guard, not a whole-write rejection). Returns whether the
// incoming record's reauth-lock fields were actually rolled back. Callers must
// hold m.mu (called only from Manager.Update).
func preserveReauthLockFieldsOnStaleWriteback(incoming, existing *Auth) bool {
	if incoming == nil || existing == nil {
		return false
	}
	if !existing.reauthLockStateAt.After(incoming.reauthLockStateAt) {
		// incoming is at least as current as the live entry: trust it as-is,
		// so a completed re-auth / fresh probe lock still applies normally.
		return false
	}
	rolledBack := reauthLockStateDiffers(incoming, existing)
	if rolledBack {
		// Reconcile every protected Metadata key to the live entry's value: copy
		// the live value when present, delete it from incoming when the live entry
		// does not have it (a completed re-auth removed it). Only incoming.Metadata
		// is ever serialized, so this also stops the stale clone from persisting a
		// resurrected lock on the next List()/restart.
		for _, key := range reauthLockMetadataKeys {
			if value, ok := existing.Metadata[key]; ok {
				if incoming.Metadata == nil {
					incoming.Metadata = make(map[string]any)
				}
				incoming.Metadata[key] = value
			} else if incoming.Metadata != nil {
				delete(incoming.Metadata, key)
			}
		}
		// Keep the in-memory display fields consistent with the restored metadata,
		// matching what ApplyReauthRequiredStateFromMetadata would re-derive on the
		// next reload.
		if isReauthRequiredMetadata(existing.Metadata) {
			// The live entry holds the lock: force its locked view. Copying from
			// existing is always consistent because existing already resolved any
			// stronger disabled/quarantine priority on its own record.
			incoming.Status = existing.Status
			incoming.StatusMessage = existing.StatusMessage
			incoming.Unavailable = existing.Unavailable
			incoming.LastError = existing.LastError
			incoming.NextRefreshAfter = existing.NextRefreshAfter
		} else if incoming.StatusMessage == reauthRequiredLockStatusMessage {
			// The live entry cleared the lock but the stale clone still shows the
			// reauth display: reset exactly the reauth-owned display fields to the
			// live (cleared) values, leaving any unrelated state alone.
			incoming.StatusMessage = existing.StatusMessage
			if incoming.Status == StatusError {
				incoming.Status = existing.Status
			}
			incoming.Unavailable = existing.Unavailable
			if incoming.LastError != nil && incoming.LastError.Code == reauthRequiredLockStatusMessage {
				incoming.LastError = existing.LastError
			}
			incoming.NextRefreshAfter = existing.NextRefreshAfter
		}
	}
	// Advance the (strictly older) incoming clock to the live value even when
	// nothing was rolled back, so storing it back as the new live entry cannot
	// regress the freshness clock below a later comparison baseline.
	incoming.reauthLockStateAt = existing.reauthLockStateAt
	return rolledBack
}
