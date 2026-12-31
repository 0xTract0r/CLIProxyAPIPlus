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
	"github.com/router-for-me/CLIProxyAPI/v7/internal/convtitle"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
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
	imageMode, providerName  string
	media                    map[string]nativeImage
	timings                  *timingHistory
	timingKey                [32]byte
	timing                   *requestTiming
	backup                   *textTarget
	key, scope, model        string
	id, base, mode           string
	settings                 Settings
	client                   *http.Client
	vision                   visionFunc
	visionMode, visionTarget string
	cache                    *noteCache
	history                  *historyStore
	historyLimit             int
}

// Route keeps no credentials between requests. Operators can atomically
// install or withdraw the private file after a normal backend deployment.
type Route struct {
	timings timingHistory
	manager *auth.Manager
	path    string
	cache   noteCache
	history historyStore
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
			b := r.bridge(rec, cfg.Scope)
			if rec.UseBackup {
				target := cfg.backupFor(rec)
				if target == nil {
					return nil
				}
				b.providerName = target.Provider
				b.backup = &textTarget{base: target.BaseURL, key: target.Key, model: target.Upstream}
				b.client = providerClient(target.BaseURL)
			}
			return b
		}
	}
	return nil
}

func (r *Route) bridge(rec routeRecord, scope string) *Bridge {
	timingKey := routeTimingKey(scope, rec)
	rec.visionDefaults()
	model := rec.Vision
	manager := r.manager
	b := &Bridge{key: rec.Key, scope: scope, model: model, id: rec.ID, mode: rec.Mode, base: rec.BaseURL, cache: &r.cache, settings: rec.Settings, client: providerClient(rec.BaseURL)}
	if b.desktop1214() && !rec.UseBackup {
		b.client.Transport = desktopTransport
	}
	b.imageMode, b.providerName = rec.imageMode(), rec.Provider
	b.timings, b.timingKey = &r.timings, timingKey
	b.visionMode = rec.VisionMode
	b.visionTarget = strings.Join([]string{rec.VisionSource, rec.VisionBaseURL, rec.VisionTarget}, "\n")
	if rec.directVision() {
		b.visionTarget += "\ndirect"
	}
	if rec.RecentTokens != nil {
		b.history = &r.history
		b.historyLimit = *rec.RecentTokens
	}
	b.vision = func(ctx context.Context, data, question string) (string, error) {
		if manager.HomeEnabled() || model == "off" {
			return "", errVision
		}
		ctx = isolatedVisionContext(ctx)
		if rec.VisionSource != codexVision {
			return r.inspectVision(ctx, rec, scope, data, question)
		}
		if !registry.PrivateVisionAllowed(model) {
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
			return "", visionRequestFailure(err)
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

func (b *Bridge) desktop1214() bool {
	return supportsHandoff(b.id, b.baseURL(), b.upstreamModel())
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
		if rec.imageMode() != "off" && (rec.Vision != "off" || (!rec.UseBackup && nativeTarget(rec.BaseURL, rec.Upstream) && rec.imageMode() != "separate")) {
			modalities = append(modalities, "image")
		}
		base := rec.BaseURL
		if rec.UseBackup {
			base = cfg.backupFor(rec).BaseURL
		}
		size, provider := textWindow(base), "compute-cheap"
		if base != defaultURL {
			provider = "private-route"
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
	b = b.timed(c)
	root, err := decodeRoot(raw, model)
	defer func() { b.saveTiming(err != nil || c.IsAborted() || c.Request.Context().Err() != nil) }()
	// Capture the original client body before any sanitization so image
	// descriptions never reach the title excerpt; settle on every exit path.
	var settleTitle func(bool)
	if err == nil && !compact {
		settleTitle = convtitle.CaptureCodex(c, monitoringSession(c, root), raw)
	}
	if settleTitle != nil {
		// Compaction turns (including streams converted by a trigger) are not
		// user turns and settle as no-ops.
		defer func() { settleTitle(err == nil && !compact) }()
	}
	history := b.historyRequest(c, root)
	if err == nil {
		compact, err = b.prepareCompaction(root, compact)
	}
	var refs []string
	if err == nil && b.enhanced() && b.mode == recentMode {
		refs = markHistory(root, compact)
	}
	if err == nil && (b.desktop1214() || b.replayImages() && hasImageData(string(raw))) {
		err = normalizeDesktopReceipts(root)
		if err == errPicture {
			b.rejectInput("desktop_receipt", err)
		}
	}
	primary := b.desktop1214() && b.backup == nil
	if err == nil && primary {
		restoreChildBootstrap(root)
	}
	var calls map[string]string
	if err == nil && primary && !compact {
		calls = childToolCandidates(root)
	}
	if err == nil {
		sessionID := strings.TrimSpace(c.GetHeader("session_id"))
		if sessionID == "" {
			sessionID = strings.TrimSpace(c.GetHeader("X-Session-Id"))
		}
		if b.replayImages() {
			// A prompt cache key can be shared by unrelated agent threads.
			sessionID = visionSession(c, root)
		} else if sessionID == "" {
			sessionID, _ = root["prompt_cache_key"].(string)
		}
		err = b.sanitize(c.Request.Context(), root, sessionID, c.GetHeader("X-CPA-Vision-Refresh") == "1")
	}
	if err == nil {
		err = normalizeInput(root)
	}
	if err == nil {
		if b.desktop1214() {
			omitMalformedHistory(root, primary)
		}
		var cursor *replyCursor
		if primary && !compact && root["stream"] == true {
			cursor = &replyCursor{}
		}
		err = b.complete(c, root, compact, refs, history, calls, cursor)
		if err == errPicture {
			b.rejectInput("chat_projection", err)
		}
		if cursor != nil && replyFailure(err) != "" {
			cursor.incomplete(c, err)
			return true
		}
	}
	if err != nil && c.Writer.Written() {
		if err == errInvalidReply || err == errRetryReply {
			_, _ = c.Writer.WriteString("event: error\ndata: {\"type\":\"error\",\"code\":\"invalid_model_output\",\"message\":\"Invalid model output; verify previous steps before continuing\"}\n\n")
		} else {
			_, _ = c.Writer.WriteString("event: error\ndata: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"CC stream interrupted\"}\n\n")
		}
		c.Writer.Flush()
		return true
	}
	switch err {
	case nil:
	case errOutputLimit, errEmptyReply:
		fail(c, 422, err.Error())
	case errInvalidReply, errRetryReply:
		fail(c, 422, errInvalidReply.Error())
	case errUploadStalled:
		fail(c, http.StatusGatewayTimeout, errUploadStalled.Error())
	case errVision:
		if b.imageMode == "off" || b.replayImages() && (b.unlidImages() || b.stopReplay(visionSession(c, root), raw, true)) {
			fail(c, http.StatusUnprocessableEntity, "image inspection did not complete; check the image model before retrying")
		} else {
			fail(c, 502, errVision.Error())
		}
	case errImageRejected, errImageInterrupted:
		fail(c, http.StatusUnprocessableEntity, err.Error())
	case errLimit:
		fail(c, 413, errLimit.Error())
	case errPicture, errFormat:
		fail(c, 400, err.Error())
	default:
		fail(c, 502, "CC request failed")
	}
	return true
}
