package auth

import (
	"errors"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// ErrPrivateVisionEgress means no selected channel credential had an outbound route.
var ErrPrivateVisionEgress = errors.New("private vision channel has no configured egress")

// PrivateVisionEgressMissing describes the existing account egress guard.
// A managed provider must not silently fall back to a direct connection.
func (m *Manager) PrivateVisionEgressMissing(a *Auth) bool {
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	return authMissingProxyURL(a) && (cfg == nil || strings.TrimSpace(cfg.ProxyURL) == "") && m.roundTripperFor(a) == nil
}

// PrivateVisionChannel exposes only eligibility and whether an administrator
// must supply a model ID. An empty registry alone is not an open allowlist.
func (m *Manager) PrivateVisionChannel(a *Auth) (manual, enabled bool) {
	if m == nil {
		return false, false
	}
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	channel := privateVisionConfig(cfg, a)
	return channel != nil && len(channel.Models) == 0, channel != nil
}

// PrivateVisionDirectAllowed is checked during selection and again at the
// executor. A configured route, even a broken proxy, always takes precedence.
func PrivateVisionDirectAllowed(cfg *config.Config, a *Auth, opts executor.Options) bool {
	if opts.Alt != executor.PrivateVisionAlt || opts.Metadata[executor.PrivateVisionDirectKey] != true || opts.Stream ||
		cfg == nil || strings.TrimSpace(cfg.ProxyURL) != "" || !authMissingProxyURL(a) {
		return false
	}
	channel := privateVisionConfig(cfg, a)
	if channel == nil || opts.Metadata["cc_vision_source"] != "channel:"+strings.ToLower(strings.TrimSpace(channel.Name)) ||
		opts.Metadata["cc_vision_target"] != strings.TrimRight(strings.TrimSpace(channel.BaseURL), "/") {
		return false
	}
	for _, entry := range channel.APIKeyEntries {
		if strings.TrimSpace(entry.ProxyURL) != "" {
			return false
		}
	}
	return true
}

func privateVisionConfig(cfg *config.Config, a *Auth) *config.OpenAICompatibility {
	if a == nil || a.Disabled || !isConfiguredOpenAICompatAuth(a) {
		return nil
	}
	name := strings.TrimSpace(a.Attributes["compat_name"])
	key := strings.TrimSpace(a.Attributes["api_key"])
	if cfg == nil || name == "" || key == "" {
		return nil
	}
	var channel *config.OpenAICompatibility
	for i := range cfg.OpenAICompatibility {
		row := &cfg.OpenAICompatibility[i]
		if row.Disabled || !strings.EqualFold(strings.TrimSpace(row.Name), name) {
			continue
		}
		if channel != nil {
			return nil
		}
		channel = row
	}
	if channel == nil || strings.TrimRight(strings.TrimSpace(channel.BaseURL), "/") != strings.TrimRight(strings.TrimSpace(a.Attributes["base_url"]), "/") ||
		strings.TrimSpace(channel.Prefix) != strings.TrimSpace(a.Prefix) {
		return nil
	}
	for _, entry := range channel.APIKeyEntries {
		if strings.TrimSpace(entry.APIKey) == key {
			return channel
		}
	}
	return nil
}

// This exception is limited to private image inspection on an explicitly
// chosen, unlisted compatibility channel. Normal serving still needs registry
// membership. Keep the real model for plan checks, cooldown and accounting.
func (m *Manager) manualVisionMatch(a *Auth, model string, opts executor.Options) bool {
	if opts.Alt != executor.PrivateVisionAlt || !isConfiguredOpenAICompatAuth(a) ||
		opts.Stream || model == "" || opts.Metadata[executor.RequestedModelMetadataKey] != model {
		return false
	}
	manual, enabled := m.PrivateVisionChannel(a)
	if !manual || !enabled {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(a.Attributes["compat_name"]))
	if executorKeyFromAuth(a) != util.OpenAICompatibleProviderKey(name) ||
		opts.Metadata["cc_vision_source"] != "channel:"+name ||
		opts.Metadata["cc_vision_target"] != strings.TrimRight(strings.TrimSpace(a.Attributes["base_url"]), "/") {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	return cfg != nil && (!cfg.ForceModelPrefix || a.Prefix == "" || strings.HasPrefix(model, a.Prefix+"/"))
}
