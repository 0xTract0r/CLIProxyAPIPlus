// Package ccbridge serves a private Responses alias without registering a
// provider, credential, or fallback in the shared model router.
package ccbridge

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

const (
	Alias       = "cc-1214-sol"
	upstream    = "deepseek-v4.1-flash-1214-uncensored"
	endpoint    = "https://inference.compute.cheap/v1/chat/completions"
	contextSize = 1048576
)

type Bridge struct {
	key, scope, model string
	settings          Settings
	client            *http.Client
	vision            visionFunc
	cache             *noteCache
}

// Route keeps no credentials between requests. Operators can atomically
// install or withdraw the private file after a normal backend deployment.
type Route struct {
	manager *auth.Manager
	path    string
	cache   noteCache
	lock    settingsLock
}

func New(manager *auth.Manager) *Route {
	return &Route{manager: manager, path: configPath()}
}

func (r *Route) Handle(c *gin.Context, raw []byte, compact bool) bool {
	name := gjson.GetBytes(raw, "model").String()
	reserved := Reserved(name)
	if before, ok := c.Get(privateRequest); ok && before != reserved {
		fail(c, 409, "Model configuration changed")
		return true
	}
	if !reserved {
		return false
	}
	return r.active().handlePrivate(c, raw, compact)
}

func (r *Route) active() *Bridge {
	if r == nil || r.manager == nil || r.manager.HomeEnabled() {
		return nil
	}
	cfg, err := readConfig(r.path)
	if err != nil || cfg.Disabled {
		return nil
	}
	model := cfg.Vision
	manager := r.manager
	b := &Bridge{key: cfg.Key, scope: cfg.Scope, model: model, cache: &r.cache, settings: cfg.Settings,
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	b.vision = func(ctx context.Context, data, question string) (string, error) {
		if manager.HomeEnabled() {
			return "", errVision
		}
		// No Gin context, user headers, conversation IDs, tool definitions,
		// model router or plugin callbacks cross this boundary.
		payload, _ := json.Marshal(gin.H{"model": model, "store": false, "input": []any{gin.H{"role": "user", "content": []any{
			gin.H{"type": "input_text", "text": question}, gin.H{"type": "input_image", "image_url": data, "detail": "original"},
		}}}})
		format := translator.FromString(constant.OpenaiResponse)
		out, err := manager.Execute(ctx, []string{"codex"}, executor.Request{Model: model, Payload: payload}, executor.Options{
			SourceFormat: format, ResponseFormat: format, OriginalRequest: payload, Alt: executor.PrivateVisionAlt,
			Metadata: map[string]any{executor.CallerScopeMetadataKey: b.scope, executor.RequestedModelMetadataKey: model},
		})
		if err != nil {
			return "", errVision
		}
		root := gjson.ParseBytes(out.Payload)
		if root.Get("status").String() != "completed" || root.Get("error").IsObject() {
			return "", errVision
		}
		var text []string
		for _, item := range root.Get("output").Array() {
			if item.Get("type").String() != "message" || item.Get("role").String() != "assistant" {
				continue
			}
			for _, part := range item.Get("content").Array() {
				if part.Get("type").String() == "output_text" {
					text = append(text, part.Get("text").String())
				}
			}
		}
		return strings.Join(text, "\n"), nil
	}
	return b
}

func Reserved(model string) bool {
	name := strings.ToLower(strings.TrimSpace(model))
	for _, part := range strings.Split(name, "/") {
		base, _, _ := strings.Cut(part, "(")
		if base == Alias || base == upstream {
			return true
		}
		if aliasPattern.MatchString(base) || modelPattern.MatchString(base) {
			names, err := readReservations(configPath() + ".reserved")
			if err != nil || names[nameDigest(base)] {
				return true
			}
			cfg, err := readConfig(configPath())
			if err == nil && (strings.EqualFold(cfg.Alias, base) || cfg.Upstream == base) {
				return true
			}
		}
	}
	return false
}

func (b *Bridge) routeAlias() string {
	if b.settings.Alias != "" {
		return b.settings.Alias
	}
	return Alias
}

func (b *Bridge) upstreamModel() string {
	if b.settings.Upstream != "" {
		return b.settings.Upstream
	}
	return upstream
}

func (b *Bridge) Allowed(c *gin.Context) bool {
	if b == nil || b.key == "" || b.vision == nil || c.GetString("accessProvider") != access.DefaultAccessProviderName {
		return false
	}
	principal := c.GetString("userApiKey")
	return principal != "" && subtle.ConstantTimeCompare([]byte(session.CallerScope(principal)), []byte(b.scope)) == 1
}

func (r *Route) Model(c *gin.Context) map[string]any {
	b := r.active()
	if !b.Allowed(c) {
		return nil
	}
	return gin.H{"id": b.routeAlias(), "object": "model", "owned_by": "compute-cheap", "display_name": b.settings.DisplayName, "description": b.settings.Description, "context_length": contextSize, "input_modalities": []string{"text", "image"}, "supported_input_modalities": []string{"text", "image"}}
}

// Decorate only a freshly synthesized entry, never a cached model template.
func Decorate(entry map[string]any) {
	entry["input_modalities"] = []string{"text", "image"}
	entry["supports_image_detail_original"] = true
	entry["prefer_websockets"] = false
	entry["use_responses_lite"] = false
	entry["supports_search_tool"] = false
	entry["supports_reasoning_summaries"] = false
	entry["supports_reasoning_summary_parameter"] = false
	entry["default_reasoning_level"] = "high"
	entry["auto_compact_token_limit"] = 800000
	entry["supported_reasoning_levels"] = []gin.H{{"effort": "none", "description": "No reasoning"}, {"effort": "high", "description": "High reasoning"}}
}

func fail(c *gin.Context, code int, message string) {
	c.AbortWithStatusJSON(code, gin.H{"error": gin.H{"type": "invalid_request_error", "message": message}})
}

// Handle runs after CPA authentication, before any shared handler or fallback.
func (b *Bridge) Handle(c *gin.Context, raw []byte, compact bool) bool {
	model := gjson.GetBytes(raw, "model").String()
	if !Reserved(model) && (b == nil || model != b.routeAlias()) {
		return false
	}
	return b.handlePrivate(c, raw, compact)
}

func (b *Bridge) handlePrivate(c *gin.Context, raw []byte, compact bool) bool {
	model := gjson.GetBytes(raw, "model").String()
	if !b.Allowed(c) || (model != Alias && model != b.routeAlias()) || !strings.HasPrefix(c.Request.URL.Path, "/v1/responses") {
		fail(c, 404, "Model unavailable")
		return true
	}
	c.Header("Cache-Control", "no-store")
	root, err := decodeRoot(raw, model)
	if err == nil {
		if compact {
			if items, ok := root["input"].([]any); ok && len(items) > 0 {
				last, _ := items[len(items)-1].(map[string]any)
				if last["type"] == "compaction_trigger" {
					root["input"] = items[:len(items)-1]
				}
			}
		}
		sessionID := strings.TrimSpace(c.GetHeader("session_id"))
		if sessionID == "" {
			sessionID = strings.TrimSpace(c.GetHeader("X-Session-Id"))
		}
		if sessionID == "" {
			sessionID, _ = root["prompt_cache_key"].(string)
		}
		if compact && root["stream"] == true {
			err = errFormat
		} else {
			err = b.sanitize(c.Request.Context(), root, sessionID, c.GetHeader("X-CPA-Vision-Refresh") == "1")
		}
	}
	if err == nil {
		err = normalizeInput(root)
	}
	if err == nil {
		err = b.complete(c, root, compact)
	}
	if err != nil && c.Writer.Written() {
		_, _ = c.Writer.WriteString("event: error\ndata: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"CC stream interrupted\"}\n\n")
		c.Writer.Flush()
		return true
	}
	switch err {
	case nil:
	case errVision:
		fail(c, 502, errVision.Error())
	case errLimit:
		fail(c, 413, errLimit.Error())
	case errPicture, errFormat:
		fail(c, 400, err.Error())
	default:
		fail(c, 502, "CC request failed")
	}
	return true
}
