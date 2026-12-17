package auth

import (
	"context"
	"testing"
	"time"
)

// TestManagerUpdate_StaleWritebackDoesNotResurrectClearedReauthLock reproduces
// the race this guard fixes: a completed re-auth clears the terminal
// reauth-required lock and writes a fresh token, but a background
// quota-snapshot poll whose manager.List() clone was taken BEFORE the re-auth
// landed then writes that stale clone back -- still carrying the old lock keys
// and a pre-re-auth quota-failure observation. Without the guard the wholesale
// overwrite resurrects the lock, leaving the account stuck reauth_required even
// though the operator just re-authenticated.
func TestManagerUpdate_StaleWritebackDoesNotResurrectClearedReauthLock(t *testing.T) {
	mgr := NewManager(nil, nil, nil)
	ctx := WithSkipPersist(context.Background())

	// ProxyURL must be set: an auth missing proxy_url is force-marked
	// Status=StatusError/Unavailable=true by the scheduler's upsertAuthLocked on
	// every Register/Update (an unrelated gate), which would mask the assertions.
	healthy := &Auth{
		ID:       "reauth-race",
		Provider: "claude",
		ProxyURL: "http://test-proxy:8080",
		Status:   StatusActive,
		Metadata: map[string]any{"type": "claude", "access_token": "tok-old"},
	}
	if _, err := mgr.Register(ctx, healthy); err != nil {
		t.Fatalf("Register returned error: %v", err)
	}

	// A terminal refresh failure locks the live entry (writes the lock keys and
	// stamps reauthLockStateAt to lockTime).
	locker, ok := mgr.GetByID("reauth-race")
	if !ok || locker == nil {
		t.Fatalf("GetByID returned ok=%v auth=%v", ok, locker)
	}
	lockTime := time.Now().Add(-10 * time.Second)
	locker.markRefreshReauthRequiredWithReason(lockTime, "invalid_grant")
	if _, err := mgr.Update(ctx, locker); err != nil {
		t.Fatalf("Update (lock) returned error: %v", err)
	}

	// The background quota poller takes a point-in-time clone while still locked.
	staleClone, ok := mgr.GetByID("reauth-race")
	if !ok || staleClone == nil {
		t.Fatalf("GetByID returned ok=%v auth=%v", ok, staleClone)
	}
	if !isReauthRequiredMetadata(staleClone.Metadata) {
		t.Fatalf("precondition failed: live entry not locked after terminal refresh failure")
	}
	if !staleClone.reauthLockStateAt.Equal(lockTime) {
		t.Fatalf("precondition failed: clone reauthLockStateAt = %v, want %v", staleClone.reauthLockStateAt, lockTime)
	}
	// A real poll clone from before the re-auth also carries the stale
	// quota-failure observation the probe wrote.
	staleClone.Metadata["quota_refresh_status"] = "reauth_required"

	// Meanwhile a completed re-auth clears the lock + the stale observation, writes
	// a new token and stamps a NEWER reauthLockStateAt than the clone.
	recovered, ok := mgr.GetByID("reauth-race")
	if !ok || recovered == nil {
		t.Fatalf("GetByID returned ok=%v auth=%v", ok, recovered)
	}
	for _, key := range reauthLockMetadataKeys {
		delete(recovered.Metadata, key)
	}
	recovered.Metadata["access_token"] = "tok-new"
	recovered.Status = StatusActive
	recovered.StatusMessage = ""
	recovered.Unavailable = false
	recovered.LastError = nil
	recovered.LastRefreshedAt = time.Now() // token-owned freshness so the new token is kept
	recovered.StampReauthLockState(time.Now())
	if _, err := mgr.Update(ctx, recovered); err != nil {
		t.Fatalf("Update (recover) returned error: %v", err)
	}
	if got, _ := mgr.GetByID("reauth-race"); got == nil || isReauthRequiredMetadata(got.Metadata) {
		t.Fatalf("precondition failed: live entry still locked after re-auth, got=%+v", got)
	}

	// The stale quota poll finally writes back its pre-re-auth clone, with an
	// unrelated field change, unaware the account was re-authenticated.
	staleClone.Label = "updated-by-stale-poll"
	if _, err := mgr.Update(ctx, staleClone); err != nil {
		t.Fatalf("Update (stale write-back) returned error: %v", err)
	}

	got, ok := mgr.GetByID("reauth-race")
	if !ok || got == nil {
		t.Fatalf("GetByID returned ok=%v auth=%v", ok, got)
	}
	if isReauthRequiredMetadata(got.Metadata) {
		t.Fatalf("reauth lock resurrected by a stale write-back, want it to stay cleared")
	}
	for _, key := range reauthLockMetadataKeys {
		if _, present := got.Metadata[key]; present {
			t.Fatalf("stale reauth-lock key %q resurrected by stale write-back, want removed", key)
		}
	}
	if got.Metadata["access_token"] != "tok-new" {
		t.Fatalf("access_token = %v after stale write-back, want preserved tok-new", got.Metadata["access_token"])
	}
	if got.StatusMessage == reauthRequiredLockStatusMessage {
		t.Fatalf("StatusMessage = %q after stale write-back, want reauth display cleared", got.StatusMessage)
	}
	if got.Status == StatusError {
		t.Fatalf("Status = %q after stale write-back, want not StatusError", got.Status)
	}
	// The unrelated field change must still apply: this is a targeted field guard,
	// not a whole-write rejection.
	if got.Label != "updated-by-stale-poll" {
		t.Fatalf("Label = %q, want %q (unrelated field write must still apply)", got.Label, "updated-by-stale-poll")
	}
}

// TestManagerUpdate_StaleWritebackDoesNotClearFreshReauthLock covers the
// symmetric direction: a stale clone taken BEFORE a terminal refresh failure
// must not roll a freshly-set reauth lock back to cleared.
func TestManagerUpdate_StaleWritebackDoesNotClearFreshReauthLock(t *testing.T) {
	mgr := NewManager(nil, nil, nil)
	ctx := WithSkipPersist(context.Background())

	healthy := &Auth{
		ID:       "reauth-reverse",
		Provider: "claude",
		ProxyURL: "http://test-proxy:8080",
		Status:   StatusActive,
		Metadata: map[string]any{"type": "claude", "access_token": "tok-1"},
	}
	if _, err := mgr.Register(ctx, healthy); err != nil {
		t.Fatalf("Register returned error: %v", err)
	}

	// The background poller clones the healthy, unlocked entry (zero reauth clock).
	staleClone, ok := mgr.GetByID("reauth-reverse")
	if !ok || staleClone == nil {
		t.Fatalf("GetByID returned ok=%v auth=%v", ok, staleClone)
	}
	if isReauthRequiredMetadata(staleClone.Metadata) {
		t.Fatalf("precondition failed: clone already locked")
	}

	// Meanwhile a terminal refresh failure locks the live entry with a fresh clock.
	target, ok := mgr.GetByID("reauth-reverse")
	if !ok || target == nil {
		t.Fatalf("GetByID returned ok=%v auth=%v", ok, target)
	}
	target.markRefreshReauthRequiredWithReason(time.Now(), "invalid_grant")
	if _, err := mgr.Update(ctx, target); err != nil {
		t.Fatalf("Update (lock) returned error: %v", err)
	}
	if got, _ := mgr.GetByID("reauth-reverse"); got == nil || !isReauthRequiredMetadata(got.Metadata) {
		t.Fatalf("precondition failed: live entry not locked, got=%+v", got)
	}

	// The stale poll writes back the pre-lock clone with an unrelated change.
	staleClone.Label = "updated-by-stale-poll"
	if _, err := mgr.Update(ctx, staleClone); err != nil {
		t.Fatalf("Update (stale write-back) returned error: %v", err)
	}

	got, ok := mgr.GetByID("reauth-reverse")
	if !ok || got == nil {
		t.Fatalf("GetByID returned ok=%v auth=%v", ok, got)
	}
	if !isReauthRequiredMetadata(got.Metadata) {
		t.Fatalf("fresh reauth lock cleared by a stale write-back, want it preserved")
	}
	if _, present := got.Metadata["reauth_required"]; !present {
		t.Fatalf("reauth_required key dropped by stale write-back, want preserved")
	}
	if got.StatusMessage != reauthRequiredLockStatusMessage {
		t.Fatalf("StatusMessage = %q after stale write-back, want preserved %q", got.StatusMessage, reauthRequiredLockStatusMessage)
	}
	if got.Status != StatusError {
		t.Fatalf("Status = %q after stale write-back, want preserved %q", got.Status, StatusError)
	}
	if got.Label != "updated-by-stale-poll" {
		t.Fatalf("Label = %q, want %q (unrelated field write must still apply)", got.Label, "updated-by-stale-poll")
	}
}

// TestManagerUpdate_SameAgeReauthWriteStillApplies pins the freshness boundary:
// the guard only rejects a STRICTLY older write. A same-age write (reauthLockStateAt
// equal to the live entry's) is a legitimate current writer and must still apply,
// so a completed re-auth that lands on the same clock tick is never blocked.
func TestManagerUpdate_SameAgeReauthWriteStillApplies(t *testing.T) {
	mgr := NewManager(nil, nil, nil)
	ctx := WithSkipPersist(context.Background())

	healthy := &Auth{
		ID:       "reauth-sameage",
		Provider: "claude",
		ProxyURL: "http://test-proxy:8080",
		Status:   StatusActive,
		Metadata: map[string]any{"type": "claude", "access_token": "tok-1"},
	}
	if _, err := mgr.Register(ctx, healthy); err != nil {
		t.Fatalf("Register returned error: %v", err)
	}

	lockTime := time.Now()
	locker, _ := mgr.GetByID("reauth-sameage")
	locker.markRefreshReauthRequiredWithReason(lockTime, "invalid_grant")
	if _, err := mgr.Update(ctx, locker); err != nil {
		t.Fatalf("Update (lock) returned error: %v", err)
	}

	// A current writer clears the lock but, unlike the real recovery paths, leaves
	// the reauth clock at the SAME value as the live entry (no advance). The guard
	// must treat this as same-or-newer and let the clear through.
	current, ok := mgr.GetByID("reauth-sameage")
	if !ok || current == nil {
		t.Fatalf("GetByID returned ok=%v auth=%v", ok, current)
	}
	if !current.reauthLockStateAt.Equal(lockTime) {
		t.Fatalf("precondition failed: current clock = %v, want %v", current.reauthLockStateAt, lockTime)
	}
	for _, key := range reauthLockMetadataKeys {
		delete(current.Metadata, key)
	}
	current.Status = StatusActive
	current.StatusMessage = ""
	current.LastError = nil
	if _, err := mgr.Update(ctx, current); err != nil {
		t.Fatalf("Update (same-age clear) returned error: %v", err)
	}

	got, ok := mgr.GetByID("reauth-sameage")
	if !ok || got == nil {
		t.Fatalf("GetByID returned ok=%v auth=%v", ok, got)
	}
	if isReauthRequiredMetadata(got.Metadata) {
		t.Fatalf("same-age reauth clear was wrongly rolled back; a legitimate recovery must still apply")
	}
}

// TestIsReauthLockMetadataKey_CoversLockAndQuotaRuntimeKeys documents the exact
// Metadata key surface the guard protects, so an accidental removal is caught.
func TestIsReauthLockMetadataKey_CoversLockAndQuotaRuntimeKeys(t *testing.T) {
	protected := []string{
		"reauth_required",
		"refresh_status",
		"refresh_error_code",
		"refresh_disabled_reason",
		"refresh_disabled",
		"refresh_disabled_at",
		"last_refresh_error",
		"quota_refresh_status",
		"quota_refresh_error",
		"quota_next_refresh_after",
		"quota_refresh_http_status",
		"quota_refresh_retry_after_seconds",
	}
	for _, key := range protected {
		if !IsReauthLockMetadataKey(key) {
			t.Fatalf("IsReauthLockMetadataKey(%q) = false, want true", key)
		}
	}
	if IsReauthLockMetadataKey("access_token") {
		t.Fatalf("IsReauthLockMetadataKey(access_token) = true, want false (token keys are not reauth-lock keys)")
	}
}
