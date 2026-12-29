package management

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

const (
	oauthCallbackWaitTimeout = 15 * time.Minute
	// oauthSessionTTL must cover device-code flows (xAI ~30m, Kimi ~15m).
	oauthSessionTTL             = 30 * time.Minute
	oauthCompletedSessionTTL    = time.Minute
	maxOAuthStateLength         = 128
	oauthSessionStatusComplete  = "ok"
	oauthSessionStatusCancelled = "cancelled"
)

const (
	oauthSessionSourceBuiltin = "builtin"
	oauthSessionSourcePlugin  = "plugin"
)

var (
	errInvalidOAuthState      = errors.New("invalid oauth state")
	errUnsupportedOAuthFlow   = errors.New("unsupported oauth provider")
	errOAuthSessionNotPending = errors.New("oauth session is not pending")
	errOAuthSessionExists     = errors.New("oauth session already exists")
)

// ErrSIWCCallbackRequiresV8 prevents legacy callback sinks from accepting SIWC codes.
var ErrSIWCCallbackRequiresV8 = fmt.Errorf("%w: SIWC callbacks require /v8/management/oauth/callback", errOAuthSessionNotPending)

type oauthRecoveryTarget struct {
	AuthID           string
	FileName         string
	Path             string
	Provider         string
	Email            string
	AccountID        string
	OrganizationID   string
	VerifyAfterLogin bool
	VerifyModel      string
}

type oauthSession struct {
	Provider  string
	Status    string
	Source    string
	Metadata  map[string]any
	ProxyURL  string
	Completed bool
	CreatedAt time.Time
	ExpiresAt time.Time
	// fork-only session bookkeeping (result-bearing completion + cancel tombstone)
	SavedPath   string
	AuthName    string
	Note        string
	CompletedAt time.Time
	cancel      context.CancelFunc
	// upstream SIWC / recovery-target / adoption bookkeeping
	SIWC            *siwcBindSession
	Target          *oauthRecoveryTarget
	AuthID          string
	SavedGrantHash  string
	Saved           bool
	Adopted         bool
	BaselineExisted bool
	BaselineVersion uint64
	BaselineEpoch   uint64
	AdoptedVersion  uint64
	AdoptedEpoch    uint64
	AdoptError      string
	VerifyError     string
	Committing      bool
	SIWCCommitting  bool
}

type oauthSessionStore struct {
	mu           sync.RWMutex
	ttl          time.Duration
	completedTTL time.Duration
	sessions     map[string]oauthSession
}

func newOAuthSessionStore(ttl time.Duration) *oauthSessionStore {
	if ttl <= 0 {
		ttl = oauthSessionTTL
	}
	completedTTL := oauthCompletedSessionTTL
	if ttl < completedTTL {
		completedTTL = ttl
	}
	return &oauthSessionStore{
		ttl:          ttl,
		completedTTL: completedTTL,
		sessions:     make(map[string]oauthSession),
	}
}

func (s *oauthSessionStore) purgeExpiredLocked(now time.Time) {
	for state, session := range s.sessions {
		if (session.Completed || (!session.Committing && !session.SIWCCommitting)) && !session.ExpiresAt.IsZero() && now.After(session.ExpiresAt) {
			if session.SIWC != nil {
				session.SIWC.cancel()
			}
			delete(s.sessions, state)
		}
	}
}

func (s *oauthSessionStore) Register(state, provider string) {
	s.RegisterWithProxy(state, provider, "")
}

func (s *oauthSessionStore) RegisterWithProxy(state, provider, proxyURL string) {
	state = strings.TrimSpace(state)
	provider = strings.ToLower(strings.TrimSpace(provider))
	proxyURL = strings.TrimSpace(proxyURL)
	if state == "" || provider == "" {
		return
	}
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.purgeExpiredLocked(now)
	s.sessions[state] = oauthSession{
		Provider:  provider,
		Status:    "",
		Source:    oauthSessionSourceBuiltin,
		ProxyURL:  proxyURL,
		CreatedAt: now,
		ExpiresAt: now.Add(s.ttl),
	}
}

func (s *oauthSessionStore) RegisterPlugin(state, provider string, metadata map[string]any) error {
	return s.RegisterPluginWithProxy(state, provider, metadata, "")
}

func (s *oauthSessionStore) RegisterPluginWithProxy(state, provider string, metadata map[string]any, proxyURL string) error {
	state = strings.TrimSpace(state)
	provider = strings.ToLower(strings.TrimSpace(provider))
	proxyURL = strings.TrimSpace(proxyURL)
	if state == "" || provider == "" {
		return fmt.Errorf("%w: empty state or provider", errInvalidOAuthState)
	}
	if errState := ValidateOAuthState(state); errState != nil {
		return errState
	}
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.purgeExpiredLocked(now)
	if _, ok := s.sessions[state]; ok {
		return errOAuthSessionExists
	}
	s.sessions[state] = oauthSession{
		Provider:  provider,
		Status:    "",
		Source:    oauthSessionSourcePlugin,
		ProxyURL:  proxyURL,
		Metadata:  cloneOAuthSessionMetadata(metadata),
		CreatedAt: now,
		ExpiresAt: now.Add(s.ttl),
	}
	return nil
}

func (s *oauthSessionStore) SetError(state, message string) {
	state = strings.TrimSpace(state)
	message = strings.TrimSpace(message)
	if state == "" {
		return
	}
	if message == "" {
		message = "Authentication failed"
	}
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.purgeExpiredLocked(now)
	session, ok := s.sessions[state]
	if !ok || session.Completed || session.Committing {
		return
	}
	if isOAuthSessionCancelledStatus(session.Status) || isOAuthSessionCompleteStatus(session.Status) {
		return
	}
	// fork guard above preserves terminal tombstones; upstream redaction below strips any
	// proxy URL from the status message and clears per-session proxy / SIWC-commit state.
	session.Status = redactSessionProxyInString(message, session.ProxyURL)
	session.ProxyURL = ""
	session.SIWCCommitting = false
	session.ExpiresAt = now.Add(s.ttl)
	s.sessions[state] = session
}

func (s *oauthSessionStore) FailCommit(state, message string) {
	state = strings.TrimSpace(state)
	message = strings.TrimSpace(message)
	if state == "" {
		return
	}
	if message == "" {
		message = "Authentication failed"
	}
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.purgeExpiredLocked(now)
	session, ok := s.sessions[state]
	if !ok || session.Completed {
		return
	}
	session.Status = redactSessionProxyInString(message, session.ProxyURL)
	session.ProxyURL = ""
	session.Committing = false
	session.SIWCCommitting = false
	session.ExpiresAt = now.Add(s.ttl)
	s.sessions[state] = session
}

func (s *oauthSessionStore) FailPendingPoll(state, message string) (errStatus string, completed bool, committing bool, ok bool) {
	state = strings.TrimSpace(state)
	message = strings.TrimSpace(message)
	if state == "" {
		return "", false, false, false
	}
	if message == "" {
		message = "Authentication failed"
	}
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.purgeExpiredLocked(now)
	session, exists := s.sessions[state]
	if !exists {
		return "", false, false, false
	}
	if session.Completed {
		return "", true, false, true
	}
	if session.Committing || session.SIWCCommitting {
		return "", false, true, true
	}
	if session.Status != "" {
		return session.Status, false, false, true
	}
	session.Status = redactSessionProxyInString(message, session.ProxyURL)
	session.ProxyURL = ""
	session.ExpiresAt = now.Add(s.ttl)
	s.sessions[state] = session
	return session.Status, false, false, true
}

func (s *oauthSessionStore) Complete(state string) {
	s.CompleteWithAuth(state, "")
}

func (s *oauthSessionStore) CompleteWithAuth(state, authID string) {
	s.CompleteWithOutcome(state, authID, "", strings.TrimSpace(authID) != "", strings.TrimSpace(authID) != "", false, 0, 0, 0, 0, "", "")
}

func (s *oauthSessionStore) CompleteWithOutcome(state, authID, savedGrantHash string, saved, adopted, baselineExisted bool, baselineVersion, baselineEpoch, adoptedVersion, adoptedEpoch uint64, adoptErr, verifyErr string) {
	state = strings.TrimSpace(state)
	authID = strings.TrimSpace(authID)
	if state == "" {
		return
	}
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.purgeExpiredLocked(now)
	session, ok := s.sessions[state]
	if !ok || session.Completed {
		return
	}
	session.Status = ""
	session.ProxyURL = ""
	session.Metadata = nil
	session.AuthID = authID
	session.SavedGrantHash = strings.TrimSpace(savedGrantHash)
	session.Saved = saved
	session.Adopted = adopted
	session.BaselineExisted = baselineExisted
	session.BaselineVersion = baselineVersion
	session.BaselineEpoch = baselineEpoch
	session.AdoptedVersion = adoptedVersion
	session.AdoptedEpoch = adoptedEpoch
	session.AdoptError = strings.TrimSpace(adoptErr)
	session.VerifyError = strings.TrimSpace(verifyErr)
	session.Committing = false
	session.SIWCCommitting = false
	session.Completed = true
	session.ExpiresAt = now.Add(s.completedTTL)
	s.sessions[state] = session
}

func (s *oauthSessionStore) CompleteWithResult(state string, result oauthSessionResult) {
	state = strings.TrimSpace(state)
	if state == "" {
		return
	}
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.purgeExpiredLocked(now)
	session, ok := s.sessions[state]
	if !ok {
		return
	}
	session.Status = oauthSessionStatusComplete
	session.SavedPath = strings.TrimSpace(result.SavedPath)
	session.AuthName = strings.TrimSpace(result.AuthName)
	session.Note = strings.TrimSpace(result.Note)
	session.ProxyURL = strings.TrimSpace(result.ProxyURL)
	if provider := strings.ToLower(strings.TrimSpace(result.Provider)); provider != "" {
		session.Provider = provider
	}
	session.CompletedAt = now
	session.ExpiresAt = now.Add(s.ttl)
	session.cancel = nil
	s.sessions[state] = session
}

func (s *oauthSessionStore) SetTarget(state string, target oauthRecoveryTarget) {
	state = strings.TrimSpace(state)
	if state == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[state]
	if !ok || session.Completed {
		return
	}
	copyTarget := target
	session.Target = &copyTarget
	s.sessions[state] = session
}

func (s *oauthSessionStore) MarkAdopted(state string, adoptedVersion, adoptedEpoch uint64) {
	state = strings.TrimSpace(state)
	if state == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[state]
	if !ok || !session.Completed {
		return
	}
	session.Adopted = true
	session.AdoptedVersion = adoptedVersion
	session.AdoptedEpoch = adoptedEpoch
	session.AdoptError = ""
	s.sessions[state] = session
}

func (s *oauthSessionStore) GetTarget(state string) (oauthRecoveryTarget, bool) {
	state = strings.TrimSpace(state)
	if state == "" {
		return oauthRecoveryTarget{}, false
	}
	session, ok := s.Get(state)
	if !ok || session.Target == nil {
		return oauthRecoveryTarget{}, false
	}
	return *session.Target, true
}

func (s *oauthSessionStore) CompleteProvider(provider string, source string) int {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return 0
	}
	source = strings.TrimSpace(source)
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.purgeExpiredLocked(now)
	removed := 0
	for state, session := range s.sessions {
		// MERGE-REVIEW: upstream guard — never clobber a SIWC or in-flight-commit session;
		// fork's result-preserving completion logic follows below.
		if session.SIWC != nil || session.Committing || session.SIWCCommitting {
			continue
		}
		if session.Completed || !strings.EqualFold(session.Provider, provider) {
			continue
		}
		if source != "" && session.Source != source {
			continue
		}
		// Preserve fork result-bearing sessions: a session already completed with a
		// result (Status "ok") or cancelled must not be clobbered here.
		if isOAuthSessionCancelledStatus(session.Status) || isOAuthSessionCompleteStatus(session.Status) {
			continue
		}
		session.Status = ""
		session.Metadata = nil
		session.Completed = true
		session.ExpiresAt = now.Add(s.completedTTL)
		s.sessions[state] = session
		removed++
	}
	return removed
}

func (s *oauthSessionStore) SetCancel(state string, cancel context.CancelFunc) bool {
	state = strings.TrimSpace(state)
	if state == "" || cancel == nil {
		return false
	}
	now := time.Now()
	cancelImmediately := false

	s.mu.Lock()
	s.purgeExpiredLocked(now)
	session, ok := s.sessions[state]
	if !ok || isOAuthSessionCancelledStatus(session.Status) {
		cancelImmediately = true
	} else {
		session.cancel = cancel
		s.sessions[state] = session
	}
	s.mu.Unlock()

	if cancelImmediately {
		cancel()
		return false
	}
	return true
}

func (s *oauthSessionStore) Get(state string) (oauthSession, bool) {
	state = strings.TrimSpace(state)
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.purgeExpiredLocked(now)
	session, ok := s.sessions[state]
	session.Metadata = cloneOAuthSessionMetadata(session.Metadata)
	return session, ok
}

func (s *oauthSessionStore) IsPending(state, provider string) bool {
	state = strings.TrimSpace(state)
	provider = strings.ToLower(strings.TrimSpace(provider))
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.purgeExpiredLocked(now)
	session, ok := s.sessions[state]
	if !ok {
		return false
	}
	if session.Completed {
		return false
	}
	if session.Status != "" {
		// Kiro device-code / auth_url flows store intermediate state in Status but
		// remain pending; every other provider with a non-empty Status is terminal.
		if !strings.EqualFold(session.Provider, "kiro") {
			return false
		}
		if !strings.HasPrefix(session.Status, "device_code|") && !strings.HasPrefix(session.Status, "auth_url|") {
			return false
		}
	}
	if provider == "" {
		return true
	}
	return strings.EqualFold(session.Provider, provider)
}

func (s *oauthSessionStore) claimCommit(state, provider string) bool {
	state = strings.TrimSpace(state)
	provider = strings.ToLower(strings.TrimSpace(provider))
	if state == "" {
		return false
	}
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.purgeExpiredLocked(now)
	session, ok := s.sessions[state]
	if !ok || session.Completed || session.Status != "" || session.Committing || session.SIWCCommitting {
		return false
	}
	if provider != "" && !strings.EqualFold(session.Provider, provider) {
		return false
	}
	session.Committing = true
	s.sessions[state] = session
	return true
}

// Cancel marks a pending OAuth session cancelled so background waiters exit without saving
// credentials. Returns true when a pending session was cancelled. Any registered cancel func
// (from SetCancel) is invoked after unlock to interrupt an in-flight token exchange or metadata
// fetch immediately.
//
// Fork behavior (restored after the v7.2.101 upstream merge): rather than deleting the session
// (upstream), Cancel keeps it as a "cancelled" tombstone so GetAuthStatus can report an explicit
// "cancelled" status to the management UI instead of "unknown or expired state". Background
// waiters still exit because IsPending treats a non-empty terminal Status as not-pending. The
// upstream guard is preserved so an already completed/errored/status-bearing session is left
// untouched (a completed "ok" tombstone must not be clobbered into "cancelled").
//
// SIWC binding (upstream d50a1995c): a SIWC session shares a per-session gate
// (flow.mu) with its completion/commit path. Cancel takes that gate before the
// store lock so a cancel that wins the gate interrupts the bind and removes the
// session (a late callback is then rejected as unknown state), while a cancel
// that loses to a committed bind becomes a no-op (Completed/Status already set).
// The fork "cancelled" tombstone is kept only for ordinary OAuth sessions below.
func (s *oauthSessionStore) Cancel(state string) bool {
	state = strings.TrimSpace(state)
	if state == "" {
		return false
	}
	// Serialize SIWC cancel against the flow's exchange/commit via the per-session
	// gate before touching the store, matching the completion path's lock order.
	if session, ok := s.Get(state); ok && session.SIWC != nil {
		session.SIWC.mu.Lock()
		defer session.SIWC.mu.Unlock()
	}
	now := time.Now()
	var cancel context.CancelFunc

	s.mu.Lock()
	s.purgeExpiredLocked(now)
	session, ok := s.sessions[state]
	if !ok || session.Completed || session.Status != "" {
		s.mu.Unlock()
		return false
	}
	// Commit barrier: once claimCommit has transitioned the session into the
	// committing state (Committing / SIWCCommitting set, Status still empty),
	// credentials are already being persisted. A cancel that wins here would race
	// the save and could drop the session proxy or report true while a credential
	// commit is in flight, so refuse it -- cancellation and commit are mutually
	// exclusive. FailPendingPoll applies the same guard; the committing path clears
	// the flag via Complete / FailCommit, after which a late cancel observes the
	// terminal Status/Completed above and is a no-op.
	if session.Committing || session.SIWCCommitting {
		s.mu.Unlock()
		return false
	}
	// Upstream SIWC cancel: interrupt the in-flight bind and delete the session so
	// a subsequent callback is rejected as unknown/expired state rather than
	// accepted. A durable commit already holding flow.mu cannot race here because
	// this cancel holds the same gate and would observe Completed/Status above.
	if session.SIWC != nil {
		session.SIWC.cancel()
		session.SIWC.pkce = nil
		delete(s.sessions, state)
		s.mu.Unlock()
		return true
	}
	cancel = session.cancel
	session.cancel = nil
	session.Status = oauthSessionStatusCancelled
	session.ExpiresAt = now.Add(s.ttl)
	s.sessions[state] = session
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	return true
}

func cloneOAuthSessionMetadata(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

var oauthSessions = newOAuthSessionStore(oauthSessionTTL)

func RegisterOAuthSession(state, provider string) { oauthSessions.Register(state, provider) }

func RegisterOAuthSessionWithProxy(state, provider, proxyURL string) {
	oauthSessions.RegisterWithProxy(state, provider, proxyURL)
}

func RegisterPluginOAuthSession(state, provider string, metadata map[string]any) error {
	return oauthSessions.RegisterPlugin(state, provider, metadata)
}

func RegisterPluginOAuthSessionWithProxy(state, provider string, metadata map[string]any, proxyURL string) error {
	return oauthSessions.RegisterPluginWithProxy(state, provider, metadata, proxyURL)
}

func GetOAuthSessionProxyURL(state string) string {
	session, ok := oauthSessions.Get(state)
	if !ok || session.Completed || session.Status != "" {
		return ""
	}
	return strings.TrimSpace(session.ProxyURL)
}

func redactSessionProxyInString(text, proxyURL string) string {
	proxyURL = strings.TrimSpace(proxyURL)
	if text == "" || proxyURL == "" {
		return text
	}
	redacted := proxyutil.Redact(proxyURL)
	if redacted != "" && redacted != proxyURL {
		text = strings.ReplaceAll(text, proxyURL, redacted)
	}
	if parsed, errParse := url.Parse(proxyURL); errParse == nil && parsed != nil && parsed.User != nil {
		if userInfo := parsed.User.String(); userInfo != "" {
			text = strings.ReplaceAll(text, userInfo, "redacted")
		}
		if password, hasPass := parsed.User.Password(); hasPass && password != "" {
			text = strings.ReplaceAll(text, password, "redacted")
		}
	}
	return text
}

func SetOAuthSessionError(state, message string) { oauthSessions.SetError(state, message) }

func FailOAuthSessionCommit(state, message string) { oauthSessions.FailCommit(state, message) }

func CompleteOAuthSession(state string) { oauthSessions.Complete(state) }

func CompleteOAuthSessionWithResult(state string, result oauthSessionResult) {
	oauthSessions.CompleteWithResult(state, result)
}

func CancelOAuthSessionState(state string) bool { return oauthSessions.Cancel(state) }

func CompleteOAuthSessionWithAuth(state, authID string) {
	oauthSessions.CompleteWithAuth(state, authID)
}

func CompleteOAuthSessionWithOutcome(state, authID, savedGrantHash string, saved, adopted, baselineExisted bool, baselineVersion, baselineEpoch, adoptedVersion, adoptedEpoch uint64, adoptErr, verifyErr string) {
	oauthSessions.CompleteWithOutcome(state, authID, savedGrantHash, saved, adopted, baselineExisted, baselineVersion, baselineEpoch, adoptedVersion, adoptedEpoch, adoptErr, verifyErr)
}

func SetOAuthSessionTarget(state string, target oauthRecoveryTarget) {
	oauthSessions.SetTarget(state, target)
}

func GetOAuthSessionTarget(state string) (oauthRecoveryTarget, bool) {
	return oauthSessions.GetTarget(state)
}

func CompleteOAuthSessionsByProvider(provider string) int {
	return oauthSessions.CompleteProvider(provider, oauthSessionSourceBuiltin)
}

func CompletePluginOAuthSessionsByProvider(provider string) int {
	return oauthSessions.CompleteProvider(provider, oauthSessionSourcePlugin)
}

func SetOAuthSessionCancel(state string, cancel context.CancelFunc) bool {
	return oauthSessions.SetCancel(state, cancel)
}

func GetOAuthSession(state string) (provider string, status string, ok bool) {
	session, ok := oauthSessions.Get(state)
	if !ok || session.Completed {
		return "", "", false
	}
	return session.Provider, session.Status, true
}

func GetOAuthSessionDetails(state string) (provider string, status string, isPlugin bool, metadata map[string]any, completed bool, ok bool) {
	session, ok := oauthSessions.Get(state)
	if !ok {
		return "", "", false, nil, false, false
	}
	return session.Provider, session.Status, session.Source == oauthSessionSourcePlugin, cloneOAuthSessionMetadata(session.Metadata), session.Completed, true
}

func IsOAuthSessionPending(state, provider string) bool {
	return oauthSessions.IsPending(state, provider)
}

func isOAuthSessionCancelledStatus(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), oauthSessionStatusCancelled)
}

func isOAuthSessionCompleteStatus(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), oauthSessionStatusComplete)
}

// guardOAuthSessionPendingForSave returns errOAuthSessionNotPending when the session
// is no longer pending (cancelled, completed, errored, or expired).
// Call immediately before persisting credentials so a cancel that races with token
// exchange or metadata fetch cannot save credentials for a cancelled flow.
func guardOAuthSessionPendingForSave(state, provider string) error {
	if IsOAuthSessionPending(state, provider) {
		return nil
	}
	return errOAuthSessionNotPending
}

// claimOAuthSessionCommit atomically verifies that the session is still pending
// and transitions it into the committing state so a concurrent CancelOAuthSession
// cannot report true while credentials are being persisted.
func claimOAuthSessionCommit(state, provider string) error {
	if oauthSessions.claimCommit(state, provider) {
		return nil
	}
	return errOAuthSessionNotPending
}

// CancelOAuthSession cancels a pending OAuth session by state.
// Background callback and device-code waiters observe IsOAuthSessionPending as false and exit without saving credentials.
func CancelOAuthSession(state string) bool {
	return oauthSessions.Cancel(state)
}

func oauthSessionErrorWithCause(message string, cause error) string {
	message = strings.TrimSpace(message)
	if message == "" {
		message = "Authentication failed"
	}
	if cause == nil {
		return message
	}
	detail := strings.TrimSpace(cause.Error())
	if detail == "" {
		return message
	}
	return message + ": " + detail
}

func ValidateOAuthState(state string) error {
	trimmed := strings.TrimSpace(state)
	if trimmed == "" {
		return fmt.Errorf("%w: empty", errInvalidOAuthState)
	}
	if len(trimmed) > maxOAuthStateLength {
		return fmt.Errorf("%w: too long", errInvalidOAuthState)
	}
	if strings.Contains(trimmed, "/") || strings.Contains(trimmed, "\\") {
		return fmt.Errorf("%w: contains path separator", errInvalidOAuthState)
	}
	if strings.Contains(trimmed, "..") {
		return fmt.Errorf("%w: contains '..'", errInvalidOAuthState)
	}
	for _, r := range trimmed {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.':
		default:
			return fmt.Errorf("%w: invalid character", errInvalidOAuthState)
		}
	}
	return nil
}

func NormalizeOAuthProvider(provider string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "anthropic", "claude":
		return "anthropic", nil
	case "codex", "openai":
		return "codex", nil
	case "gitlab":
		return "gitlab", nil
	case "gemini", "google":
		return "gemini", nil
	case "antigravity", "anti-gravity":
		return "antigravity", nil
	case "kiro":
		return "kiro", nil
	case "github":
		return "github", nil
	case "xai", "x-ai", "x.ai", "grok":
		return "xai", nil
	case "devin", "cognition":
		return "devin", nil
	case "meta", "muse":
		return "meta", nil
	default:
		return "", errUnsupportedOAuthFlow
	}
}

func NormalizeOAuthCallbackProvider(provider string) (string, error) {
	if normalized, errNormalize := NormalizeOAuthProvider(provider); errNormalize == nil {
		return normalized, nil
	}
	return NormalizePluginOAuthCallbackProvider(provider)
}

func NormalizePluginOAuthCallbackProvider(provider string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(provider))
	if trimmed == "" {
		return "", errUnsupportedOAuthFlow
	}
	for _, r := range trimmed {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-':
		default:
			return "", errUnsupportedOAuthFlow
		}
	}
	return trimmed, nil
}

func normalizeOAuthCallbackProviderForPendingSession(provider, state string) (string, error) {
	session, ok := oauthSessions.Get(state)
	if ok && session.Source == oauthSessionSourcePlugin {
		return NormalizePluginOAuthCallbackProvider(provider)
	}
	return NormalizeOAuthCallbackProvider(provider)
}

type oauthCallbackFilePayload struct {
	Code  string `json:"code"`
	State string `json:"state"`
	Error string `json:"error"`
}

func WriteOAuthCallbackFile(authDir, provider, state, code, errorMessage string) (string, error) {
	canonicalProvider, err := NormalizeOAuthCallbackProvider(provider)
	if err != nil {
		return "", err
	}
	return writeOAuthCallbackFile(authDir, canonicalProvider, state, code, errorMessage)
}

func writeOAuthCallbackFile(authDir, canonicalProvider, state, code, errorMessage string) (string, error) {
	if strings.TrimSpace(authDir) == "" {
		return "", fmt.Errorf("auth dir is empty")
	}
	canonicalProvider = strings.TrimSpace(canonicalProvider)
	if canonicalProvider == "" {
		return "", errUnsupportedOAuthFlow
	}
	if err := ValidateOAuthState(state); err != nil {
		return "", err
	}

	fileName := fmt.Sprintf(".oauth-%s-%s.oauth", canonicalProvider, state)
	filePath := filepath.Join(authDir, fileName)
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		return "", fmt.Errorf("create oauth callback dir: %w", err)
	}
	payload := oauthCallbackFilePayload{
		Code:  strings.TrimSpace(code),
		State: strings.TrimSpace(state),
		Error: strings.TrimSpace(errorMessage),
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal oauth callback payload: %w", err)
	}
	if err := writeOAuthCallbackFileAtomic(filePath, data); err != nil {
		return "", fmt.Errorf("write oauth callback file: %w", err)
	}
	return filePath, nil
}

// writeOAuthCallbackFileAtomic writes data to a temp file in the same
// directory and renames it over path, so a polling OAuth handler never reads a
// partially written callback file. The temp name (<file>.tmp-<random>) never
// matches the exact callback path the handlers poll, nor the *.json auth-file
// watcher filter.
func writeOAuthCallbackFileAtomic(path string, data []byte) (errWrite error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		if errWrite != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// readOAuthCallbackFile returns the parsed callback payload and removes the
// file. A missing file or a payload that is not (yet) valid JSON reports
// ok=false and leaves the file in place, so the poller waits for the next tick
// instead of consuming a partial write as an empty payload and failing the
// session with a state mismatch.
func readOAuthCallbackFile(path string) (map[string]string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var payload map[string]string
	if err = json.Unmarshal(data, &payload); err != nil {
		return nil, false
	}
	_ = os.Remove(path)
	return payload, true
}

func WriteOAuthCallbackFileForPendingSession(authDir, provider, state, code, errorMessage string) (string, error) {
	canonicalProvider, err := normalizeOAuthCallbackProviderForPendingSession(provider, state)
	if err != nil {
		return "", err
	}
	if session, ok := oauthSessions.Get(state); ok && session.SIWC != nil {
		return "", ErrSIWCCallbackRequiresV8
	}
	if !IsOAuthSessionPending(state, canonicalProvider) {
		return "", errOAuthSessionNotPending
	}
	return writeOAuthCallbackFile(authDir, canonicalProvider, state, code, errorMessage)
}
