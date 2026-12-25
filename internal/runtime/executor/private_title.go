package executor

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/convtitle"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func privateTitleAttempt(ctx context.Context, opts cliproxyexecutor.Options) bool {
	return opts.Alt == cliproxyexecutor.PrivateTitleAlt || cliproxyexecutor.IsPrivateTitleContext(ctx)
}

func denyPrivateTitle() error {
	return statusErr{code: http.StatusForbidden, msg: "private title route unavailable"}
}

// Recheck the selected credential after routing. The request model may have
// been mapped from a provider-prefixed name or configured compatibility alias;
// the bound model must still match the original payload and metadata.
func privateTitleAllowed(ctx context.Context, provider string, a *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, compat *config.OpenAICompatibility) bool {
	if !cliproxyexecutor.IsPrivateTitleContext(ctx) || a == nil || opts.Stream ||
		opts.SourceFormat != sdktranslator.FormatOpenAI || cliproxyexecutor.ResponseFormatOrSource(opts) != sdktranslator.FormatOpenAI ||
		len(opts.Headers) != 0 || len(opts.Query) != 0 || req.Metadata["action"] != nil ||
		!bytes.Equal(req.Payload, opts.OriginalRequest) {
		return false
	}
	requested, _ := opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey].(string)
	if requested == "" || requested != gjson.GetBytes(opts.OriginalRequest, "model").String() ||
		!cliproxyexecutor.PrivateTitleMatches(opts, provider, requested, a.ID) {
		return false
	}
	id := convtitle.ProviderForAuth(a)
	if id == "" || !(convtitle.Target{Provider: id, Model: req.Model}).Valid() || !(convtitle.Target{Provider: id, Model: requested}).Valid() {
		return false
	}
	if p := strings.TrimSpace(a.Prefix); p != "" {
		requested = strings.TrimPrefix(requested, p+"/")
	}
	if compat != nil {
		return id == "openai:"+strings.ToLower(strings.TrimSpace(compat.Name)) &&
			provider == util.OpenAICompatibleProviderKey(compat.Name) &&
			privateCompatMatch(a, compat, requested, req.Model)
	}
	if id != provider || requested != req.Model {
		return false
	}
	switch provider {
	case "claude", "gemini-cli":
		return true
	case "gemini":
		// Gemini embeds this field in the HTTP path.
		return geminiAPIKey(a) != "" && !strings.ContainsAny(req.Model, "/%:")
	default:
		return false
	}
}

func privateCompatMatch(a *cliproxyauth.Auth, cfg *config.OpenAICompatibility, requested, upstream string) bool {
	if requested == "" || cfg.Disabled || !strings.EqualFold(strings.TrimSpace(cfg.Name), strings.TrimSpace(a.Attributes["compat_name"])) ||
		strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/") != strings.TrimRight(strings.TrimSpace(a.Attributes["base_url"]), "/") ||
		strings.TrimSpace(cfg.Prefix) != strings.TrimSpace(a.Prefix) {
		return false
	}
	key := strings.TrimSpace(a.Attributes["api_key"])
	found := false
	for _, entry := range cfg.APIKeyEntries {
		if key != "" && strings.TrimSpace(entry.APIKey) == key {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	if len(cfg.Models) == 0 {
		return requested == upstream
	}
	for _, m := range cfg.Models {
		if strings.TrimSpace(m.Name) == upstream &&
			(requested == upstream || (requested != "" && requested == strings.TrimSpace(m.Alias))) {
			return true
		}
	}
	return false
}

// Clone the client, not its transport, so proxy selection and TLS stay intact.
func privateTitleClient(c *http.Client) *http.Client {
	client := *c
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Jar = nil
	return &client
}

// Do not let response headers, transport details or upstream errors escape
// into the scheduler or the management exchange.
func privateTitleResult(ctx context.Context, resp *cliproxyexecutor.Response, err *error) {
	resp.Headers = nil
	if *err == nil {
		return
	}
	if ctx.Err() != nil {
		*err = ctx.Err()
		return
	}
	code := 0
	var e cliproxyexecutor.StatusError
	if errors.As(*err, &e) {
		code = e.StatusCode()
	}
	*err = statusErr{code: code, msg: "private title request failed"}
}

func privateTitleHTTPError(resp *http.Response) error {
	return statusErr{code: resp.StatusCode, msg: "private title response rejected"}
}

// Recheck the pinned private image request after account selection and alias
// resolution. The compatibility channel must still refer to the same origin.
func privateVisionAllowed(provider string, a *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, compat *config.OpenAICompatibility) bool {
	if opts.Alt != cliproxyexecutor.PrivateVisionAlt || a == nil || a.Disabled || a.ID == "" ||
		opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] != a.ID || opts.Stream ||
		len(opts.Headers) != 0 || len(opts.Query) != 0 || req.Metadata["action"] != nil ||
		!bytes.Equal(req.Payload, opts.OriginalRequest) {
		return false
	}
	requested, _ := opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey].(string)
	if requested == "" || requested != gjson.GetBytes(req.Payload, "model").String() ||
		cliproxyexecutor.ResponseFormatOrSource(opts) != opts.SourceFormat {
		return false
	}
	if provider == "claude" {
		return a.Provider == "claude" && a.Attributes["compat_name"] == "" && requested == req.Model &&
			strings.HasPrefix(requested, "claude-") && opts.SourceFormat == sdktranslator.FromString("claude") &&
			opts.Metadata["cc_vision_source"] == "claude" && opts.Metadata["cc_vision_target"] == ""
	}
	if compat == nil || opts.SourceFormat != sdktranslator.FormatOpenAI {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(compat.Name))
	target := strings.TrimRight(strings.TrimSpace(compat.BaseURL), "/")
	if provider != util.OpenAICompatibleProviderKey(name) || convtitle.ProviderForAuth(a) != "openai:"+name ||
		opts.Metadata["cc_vision_source"] != "channel:"+name || opts.Metadata["cc_vision_target"] != target {
		return false
	}
	if prefix := strings.TrimSpace(a.Prefix); prefix != "" {
		requested = strings.TrimPrefix(requested, prefix+"/")
	}
	if !privateCompatMatch(a, compat, requested, req.Model) {
		return false
	}
	// A channel without a model list accepts an explicit ID only. Recheck
	// this against current config even after the scheduler pinned the key.
	manual := opts.Metadata["cc_vision_manual"] == true
	if len(compat.Models) == 0 || manual {
		return manual && len(compat.Models) == 0 && requested == req.Model
	}
	for _, model := range compat.Models {
		if model.Image || strings.TrimSpace(model.Name) != req.Model ||
			(requested != req.Model && requested != strings.TrimSpace(model.Alias)) {
			continue
		}
		// Missing metadata is unknown. An explicit text-only declaration
		// still excludes this model.
		if len(model.InputModalities) == 0 {
			return true
		}
		for _, modality := range model.InputModalities {
			if strings.EqualFold(strings.TrimSpace(modality), "image") {
				return true
			}
		}
	}
	return false
}
