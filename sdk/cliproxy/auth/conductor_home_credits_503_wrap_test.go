package auth

import (
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// TestShouldAttemptAntigravityCreditsFallback_AuthUnavailable503WrapsQuotaCause
// locks in recovery for the real production error shape where the whole
// Antigravity pool runs out of credits with a future recovery window. The
// scheduler/selection layer then returns the aggregate authUnavailableError,
// which surfaces as a 503 with code "auth_unavailable" while wrapping the last
// per-credential cause (e.g. a 429 carrying INSUFFICIENT_G1_CREDITS_BALANCE).
//
// extractErrorBody collapses that aggregate to "no auth available", so the
// plain isAntigravityCreditsCapacity503 body check cannot see the wrapped quota
// signal. Production (pre-v8) recovered here via the credits fallback; the v8
// upstream gate regressed it to false. The gate must re-evaluate the wrapped
// cause with the same quota/capacity recognizers while still rejecting
// terminal / TOS / transient / non-quota forms.
func TestShouldAttemptAntigravityCreditsFallback_AuthUnavailable503WrapsQuotaCause(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
	})

	now := time.Now()
	future := now.Add(15 * time.Minute)
	shortRetry := 3 * time.Second

	g1JSONCause := &Error{
		HTTPStatus: http.StatusTooManyRequests,
		Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INSUFFICIENT_G1_CREDITS_BALANCE"}]}}`,
	}
	g1PlainCause := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "INSUFFICIENT_G1_CREDITS_BALANCE"}
	capacity503Cause := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "MODEL_CAPACITY_EXHAUSTED"}
	tosCause := &Error{HTTPStatus: http.StatusForbidden, Code: "tos_violation", Message: "TOS_VIOLATION"}
	generic503Cause := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "upstream temporarily unavailable"}
	shortRateLimitCause := issue7658StatusErr{
		status:     http.StatusTooManyRequests,
		msg:        `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`,
		retryAfter: &shortRetry,
	}

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "allow_aggregate_503_wraps_insufficient_g1_json",
			err:  newAuthUnavailableErrorWithCause(future, now, g1JSONCause),
			want: true,
		},
		{
			name: "allow_aggregate_503_wraps_insufficient_g1_plain",
			err:  newAuthUnavailableErrorWithCause(future, now, g1PlainCause),
			want: true,
		},
		{
			name: "allow_aggregate_503_wraps_capacity_503_cause",
			err:  newAuthUnavailableErrorWithCause(future, now, capacity503Cause),
			want: true,
		},
		{
			name: "reject_terminal_auth_unavailable_503",
			err:  NewTerminalAuthError(&Error{Code: "auth_unavailable", Message: "no auth available", HTTPStatus: http.StatusServiceUnavailable}, g1JSONCause),
			want: false,
		},
		{
			name: "reject_aggregate_503_wraps_tos_cause",
			err:  newAuthUnavailableErrorWithCause(future, now, tosCause),
			want: false,
		},
		{
			name: "reject_aggregate_503_wraps_generic_503_cause",
			err:  newAuthUnavailableErrorWithCause(future, now, generic503Cause),
			want: false,
		},
		{
			name: "reject_aggregate_503_wraps_short_burst_rate_limit_cause",
			err:  newAuthUnavailableErrorWithCause(future, now, shortRateLimitCause),
			want: false,
		},
		{
			name: "reject_aggregate_503_without_cause",
			err:  newAuthUnavailableErrorWithCause(future, now, nil),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldAttemptAntigravityCreditsFallback(manager, tc.err, []string{"antigravity"})
			if got != tc.want {
				t.Fatalf("shouldAttemptAntigravityCreditsFallback(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
