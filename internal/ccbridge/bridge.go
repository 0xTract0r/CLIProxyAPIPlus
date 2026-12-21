// Package ccbridge serves private Responses aliases without registering a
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
	endpoint    = defaultURL + completions
	contextSize = 1048576
)

type Bridge struct {
	key, scope, model string
	id, base          string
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
	return r.active(name).handlePrivate(c, raw, compact)
}

func (r *Route) active(name string) *Bridge {
	if r == nil || r.manager == nil || r.manager.HomeEnabled() {
		return nil
	}
	cfg, err := loadRoutes(r.path)
	if err != nil {
		return nil
	}
	for _, rec := range cfg.Routes {
		if !rec.Disabled && (name == rec.Alias || name == Alias && rec.ID == legacyID) {
			return r.bridge(rec, cfg.Scope)
		}
	}
	return nil
}

func (r *Route) bridge(rec routeRecord, scope string) *Bridge {
	model := rec.Vision
	manager := r.manager
	b := &Bridge{key: rec.Key, scope: scope, model: model, id: rec.ID, base: rec.BaseURL, cache: &r.cache, settings: rec.Settings, client: providerClient(rec.BaseURL)}
	b.vision = func(ctx context.Context, data, question string) (string, error) {
		if model == "off" || manager.HomeEnabled() {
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

// Match raw names, prefixed requests and effort suffixes before the shared
// router or body logger can observe them. The sidecar retains digests after
// rename, deletion or withdrawal of the private file.
func Reserved(model string) bool {
	name, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(model)), "(")
	if name == "" {
		return false
	}
	path := configPath()
	names, readErr := readReservations(path + ".reserved")
	if len(names) == 0 {
		if names == nil {
			names = make(map[string]bool)
		}
		if cfg, err := loadRoutes(path); err == nil {
			for _, v := range cfg.Routes {
				names[nameDigest(v.Alias)] = true
				names[nameDigest(v.Upstream)] = true
			}
		}
	}
	// Only suffixes up to the maximum upstream ID length can be reserved.
	// Bound hashing work even for a request with a very large prefix.
	for suffix := name; ; {
		if suffix == Alias || suffix == upstream || len(suffix) <= 160 && names[nameDigest(suffix)] {
			return true
		}
		_, rest, ok := strings.Cut(suffix, "/")
		if !ok {
			break
		}
		suffix = rest
	}
	// An unreadable tombstone file must not disable unrelated registered
	// public models. Unknown names remain private until recovery.
	return readErr != nil && !sharedModel(name)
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

func allowed(c *gin.Context, scope string) bool {
	if c.GetString("accessProvider") != access.DefaultAccessProviderName {
		return false
	}
	principal := c.GetString("userApiKey")
	return principal != "" && subtle.ConstantTimeCompare([]byte(session.CallerScope(principal)), []byte(scope)) == 1
}

func (b *Bridge) Allowed(c *gin.Context) bool {
	return b != nil && b.key != "" && b.vision != nil && allowed(c, b.scope)
}

// A nil slice means there is no authorized snapshot. An empty, non-nil slice
// means this caller has disabled all routes and a sync client may prune them.
func (r *Route) Models(c *gin.Context) []map[string]any {
	if r == nil || r.manager == nil || r.manager.HomeEnabled() {
		return nil
	}
	cfg, err := loadRoutes(r.path)
	if err != nil || !allowed(c, cfg.Scope) {
		return nil
	}
	models := make([]map[string]any, 0, len(cfg.Routes))
	for _, rec := range cfg.Routes {
		if rec.Disabled {
			continue
		}
		modalities := []string{"text"}
		if rec.Vision != "off" {
			modalities = append(modalities, "image")
		}
		size, provider := contextSize, "compute-cheap"
		if rec.BaseURL != defaultURL {
			size, provider = 128000, "private-route"
		}
		models = append(models, gin.H{"id": rec.Alias, "private_route_id": rec.ID, "object": "model", "owned_by": provider, "display_name": rec.DisplayName, "description": rec.Description, "context_length": size, "input_modalities": modalities, "supported_input_modalities": modalities})
	}
	return models
}

// Decorate only a freshly synthesized entry, never a cached model template.
func Decorate(entry, model map[string]any) {
	for _, field := range []string{"private_route_id", "input_modalities", "display_name", "description"} {
		entry[field] = model[field]
	}
	entry["supports_image_detail_original"] = len(model["input_modalities"].([]string)) > 1
	entry["context_window"] = model["context_length"]
	entry["max_context_window"] = model["context_length"]
	entry["supported_in_api"] = true
	entry["visibility"] = "list"
	entry["prefer_websockets"] = false
	entry["use_responses_lite"] = false
	entry["supports_search_tool"] = false
	entry["supports_reasoning_summaries"] = false
	entry["supports_reasoning_summary_parameter"] = false
	entry["supports_reasoning_effort_updates"] = false
	if model["owned_by"] == "compute-cheap" {
		entry["default_reasoning_level"] = "high"
		entry["auto_compact_token_limit"] = 800000
		entry["supported_reasoning_levels"] = []gin.H{{"effort": "none", "description": "No reasoning"}, {"effort": "high", "description": "High reasoning"}}
	} else {
		entry["default_reasoning_level"] = "none"
		entry["auto_compact_token_limit"] = 100000
		entry["supported_reasoning_levels"] = []gin.H{{"effort": "none", "description": "Provider default"}}
	}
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
	if !b.Allowed(c) || (model != b.routeAlias() && (model != Alias || (b.id != "" && b.id != legacyID))) || !strings.HasPrefix(c.Request.URL.Path, "/v1/responses") {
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
