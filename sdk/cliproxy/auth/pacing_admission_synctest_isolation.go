package auth

// ResetSharedPacingAdmissionQueueForTest clears the package-global
// sharedPacingAdmissionQueue so each synctest bubble starts from a pristine
// queue. signalLocked (reached via notifyPacingAdmission on every account
// register/remove/update, plus pacing release/notify) closes and recreates
// q.changed; a channel created inside one synctest bubble and later closed from
// a different bubble triggers Go's "close of synctest channel from outside
// bubble" fatal. Setting q.changed back to nil at the start of each bubble
// DROPS (never closes) any channel left bubbled to a previously finished
// bubble, so the next bubble's signalLocked only ever closes channels it
// created itself. Clearing tickets/bytes also prevents cross-test state bleed.
//
// It mirrors the long-standing SetContinuityClockForTest convention: an
// exported, test-only helper that lives in a non-test file purely so sibling
// packages' synctest cases (e.g. internal/runtime/executor) can isolate this
// process-global, which a single real process never shares across synctest
// bubbles. Production never calls it and production behavior is untouched.
func ResetSharedPacingAdmissionQueueForTest() {
	q := &sharedPacingAdmissionQueue
	q.mu.Lock()
	q.tickets = nil
	q.bytes = 0
	q.changed = nil
	q.mu.Unlock()
}
