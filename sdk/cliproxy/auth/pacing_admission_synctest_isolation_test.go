package auth

// resetSharedPacingAdmissionQueueForTest is the auth-package-local alias used by
// this package's own synctest cases. It delegates to the exported
// ResetSharedPacingAdmissionQueueForTest so the isolation logic has a single
// source of truth (the exported helper also lets sibling packages' synctest
// cases, e.g. internal/runtime/executor, reset the same process-global).
func resetSharedPacingAdmissionQueueForTest() {
	ResetSharedPacingAdmissionQueueForTest()
}
