package auth

// resetSharedPacingAdmissionQueueForTest clears the package-global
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
// This is test-only isolation of a process-global that a single real process
// never shares across synctest bubbles; production behavior is untouched.
func resetSharedPacingAdmissionQueueForTest() {
	q := &sharedPacingAdmissionQueue
	q.mu.Lock()
	q.tickets = nil
	q.bytes = 0
	q.changed = nil
	q.mu.Unlock()
}
