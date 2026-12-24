package convtitle

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// Target names a registered route, never a URL or a credential.
type Target struct {
	Provider string `json:"provider" yaml:"provider"`
	Model    string `json:"model" yaml:"model"`
}

type targetKey struct{}

// WithTarget binds a single generation attempt. The caller owns fallback policy.
func WithTarget(ctx context.Context, t Target) context.Context {
	return context.WithValue(ctx, targetKey{}, t)
}

const compatibilityPrefix = "openai:"

func validName(s string) bool {
	return s != "" && len(s) <= 256 && utf8.ValidString(s) &&
		strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}

// Valid checks the route syntax only. The configuration API must additionally
// check the provider's model catalog, and generation must select a matching auth.
func (t Target) Valid() bool {
	_, kind := t.route()
	return kind != "" && validName(t.Model) &&
		!strings.ContainsAny(t.Model, "?#()\\") && !strings.Contains(t.Model, "://") &&
		strings.IndexFunc(t.Model, unicode.IsSpace) < 0
}

func (t Target) route() (provider, kind string) {
	switch t.Provider {
	case "codex", "claude", "gemini-cli":
		return t.Provider, auth.AuthKindOAuth
	case "gemini":
		return t.Provider, auth.AuthKindAPIKey
	}
	name, ok := strings.CutPrefix(t.Provider, compatibilityPrefix)
	if !ok || !validName(name) || strings.ToLower(name) != name || strings.ContainsAny(name, ":/?#@\\") {
		return "", ""
	}
	switch name {
	case "codex", "claude", "gemini", "gemini-cli":
		return "", ""
	}
	return util.OpenAICompatibleProviderKey(name), auth.AuthKindAPIKey
}

// ProviderForAuth is shared by the model catalog and dispatch. Native provider
// names cannot be used to silently route titles to a custom endpoint.
func ProviderForAuth(a *auth.Auth) string {
	if a == nil || a.Disabled || strings.TrimSpace(a.ID) == "" {
		return ""
	}
	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	base := strings.TrimRight(strings.TrimSpace(a.Attributes["base_url"]), "/")
	compat := strings.TrimSpace(a.Attributes["compat_name"])
	if compat != "" {
		name := strings.ToLower(compat)
		internalKey := util.OpenAICompatibleProviderKey(name)
		if key := strings.TrimSpace(a.Attributes["provider_key"]); key != "" && util.OpenAICompatibleProviderKey(key) != internalKey {
			return ""
		}
		if provider != internalKey && provider != name && provider != "openai-compatibility" {
			return ""
		}
		u, err := url.Parse(base)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return ""
		}
		provider = compatibilityPrefix + name
	} else {
		var official string
		switch provider {
		case "codex":
			official = "https://chatgpt.com/backend-api/codex"
		case "claude":
			official = "https://api.anthropic.com"
		case "gemini":
			official = "https://generativelanguage.googleapis.com"
		case "gemini-cli":
			official = "https://cloudcode-pa.googleapis.com"
		default:
			return ""
		}
		if base != "" && base != official {
			return ""
		}
	}
	_, kind := (Target{Provider: provider}).route()
	if kind == "" || a.AuthKind() != kind || (kind == auth.AuthKindAPIKey && strings.TrimSpace(a.Attributes["api_key"]) == "") {
		return ""
	}
	return provider
}

var errRetryable = errors.New("title provider unavailable")

// IsRetryable deliberately excludes ambiguous failures, policy denials,
// malformed responses and cancellations. Never rely on text from upstream.
func IsRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, errRetryable) {
		return true
	}
	var scoped executor.RequestScopedError
	if errors.As(err, &scoped) && scoped.IsRequestScoped() {
		return false
	}
	var authErr *auth.Error
	if errors.As(err, &authErr) {
		switch authErr.Code {
		case "home_unavailable", "invalid_auth_kind":
			return false
		case "auth_not_found", "auth_unavailable", "executor_not_found", "model_not_found", "credential_expired", "quota_exceeded":
			return true
		}
	}
	var status executor.StatusError
	if errors.As(err, &status) {
		switch status.StatusCode() {
		case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusTooManyRequests,
			http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
	}
	return false
}

func classifyError(err error) error {
	if IsRetryable(err) {
		return errRetryable
	}
	return errUnavailable
}
