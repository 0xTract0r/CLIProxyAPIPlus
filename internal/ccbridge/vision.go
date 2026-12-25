package ccbridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// Carry deadlines, cancellation and the local trace ID, but no inbound
// headers, Gin state, session identity or plugin hooks.
type visionContext struct{ context.Context }

func (visionContext) Value(any) any { return nil }
func isolatedVisionContext(ctx context.Context) context.Context {
	return logging.WithRequestID(visionContext{ctx}, logging.GetRequestID(ctx))
}

func visionPayload(anthropic bool, model, data, question string) ([]byte, error) {
	imagePart := gin.H{"type": "image_url", "image_url": gin.H{"url": data}}
	if anthropic {
		head, encoded, ok := strings.Cut(data, ",")
		if !ok {
			return nil, errVision
		}
		mime := strings.TrimSuffix(strings.TrimPrefix(head, "data:"), ";base64")
		imagePart = gin.H{"type": "image", "source": gin.H{"type": "base64", "media_type": mime, "data": encoded}}
	}
	return json.Marshal(gin.H{
		"model": model, "stream": false, "max_tokens": 4096,
		"messages": []any{gin.H{"role": "user", "content": []any{gin.H{"type": "text", "text": question}, imagePart}}},
	})
}

// Only these local categories may cross the management boundary. Never send
// upstream bodies, credentials, host names or raw error strings to the editor.
type visionFailure string

func (v visionFailure) Error() string { return string(v) }

func visionRequestFailure(err error) error {
	var status interface{ StatusCode() int }
	var timeout net.Error
	var dns *net.DNSError
	switch {
	case errors.Is(err, errDestination):
		return visionFailure("vision_destination")
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout():
		return visionFailure("vision_timeout")
	case errors.As(err, &dns):
		return visionFailure("vision_dns")
	case errors.As(err, &status) && status.StatusCode() > 0:
		return visionHTTPFailure(status.StatusCode())
	default:
		return visionFailure("vision_connection")
	}
}

func visionHTTPFailure(status int) error {
	switch status {
	case 401, 403:
		return visionFailure("vision_auth")
	case 404:
		return visionFailure("vision_not_found")
	case 429:
		return visionFailure("vision_rate_limit")
	case 408, 504:
		return visionFailure("vision_timeout")
	}
	if status >= 500 {
		return visionFailure("vision_upstream")
	}
	if status >= 400 {
		return visionFailure("vision_rejected")
	}
	return errVision
}

func (r *Route) inspectVision(ctx context.Context, rec routeRecord, scope, data, question string) (string, error) {
	anthropic := rec.VisionSource == customAnthropic || rec.VisionSource == claudeVision
	payload, err := visionPayload(anthropic, rec.Vision, data, question)
	if err != nil {
		return "", errVision
	}
	if !rec.customVision() {
		return r.managedVisionRequest(ctx, rec, scope, payload)
	}
	// Even a custom URL equal to the legacy CC URL must use the restricted
	// transport. It must never inherit CC's environment proxy exception.
	raw, err := customVisionRequest(ctx, providerClient(""), rec, payload)
	if err != nil {
		return "", err
	}
	text, err := readVisionText(anthropic, raw)
	if err != nil {
		return "", visionFailure("vision_response")
	}
	if rec.VisionKey != "" && strings.Contains(text, rec.VisionKey) {
		return "", errVision
	}
	return text, nil
}

func customVisionRequest(ctx context.Context, client *http.Client, rec routeRecord, payload []byte) ([]byte, error) {
	if !rec.customVision() || !rec.validVision() || !rec.validVisionSecrets() {
		return nil, errVision
	}
	target := rec.VisionBaseURL + completions
	if rec.VisionSource == customAnthropic {
		base, _ := url.Parse(rec.VisionBaseURL)
		if base.Path == "" {
			base.Path = "/v1"
		}
		target = base.String() + "/messages"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return nil, errVision
	}
	req.Header.Set("Content-Type", "application/json")
	if rec.VisionSource == customAnthropic {
		req.Header.Set("x-api-key", rec.VisionKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+rec.VisionKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, visionRequestFailure(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, visionHTTPFailure(resp.StatusCode)
	}
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit {
		return nil, errVision
	}
	return raw, nil
}

func (r *Route) managedVisionRequest(ctx context.Context, rec routeRecord, scope string, payload []byte) (string, error) {
	provider, format := claudeVision, translator.FromString("claude")
	if name, ok := strings.CutPrefix(rec.VisionSource, channelPrefix); ok {
		provider, format = util.OpenAICompatibleProviderKey(name), translator.FromString("openai")
	} else if rec.VisionSource != claudeVision {
		return "", errVision
	}
	opts := executor.Options{
		SourceFormat: format, ResponseFormat: format, OriginalRequest: payload, Alt: executor.PrivateVisionAlt,
		Metadata: map[string]any{executor.CallerScopeMetadataKey: scope, executor.RequestedModelMetadataKey: rec.Vision,
			"cc_vision_source": rec.VisionSource, "cc_vision_target": rec.VisionTarget},
	}
	if rec.directVision() {
		opts.Metadata[executor.PrivateVisionDirectKey] = true
	}
	selected, err := r.manager.SelectAuth(ctx, provider, rec.Vision, opts)
	if errors.Is(err, auth.ErrPrivateVisionEgress) {
		return "", visionFailure("vision_proxy")
	}
	if err != nil || selected == nil || r.manager.HomeEnabled() {
		return "", visionFailure("vision_channel_unavailable")
	}
	id, target := managedVisionSource(selected)
	if id != rec.VisionSource || target != rec.VisionTarget {
		return "", errVision
	}
	// Recheck just the selected credential. Building the entire management
	// catalog here would copy every registered account for every image.
	manual := false
	if id != claudeVision {
		var enabled bool
		manual, enabled = r.manager.PrivateVisionChannel(selected)
		if !enabled {
			return "", visionFailure("vision_channel_unavailable")
		}
		opts.Metadata["cc_vision_manual"] = manual
	}
	if !manual && !slices.ContainsFunc(registry.GetGlobalRegistry().GetModelsForClient(selected.ID), func(m *registry.ModelInfo) bool {
		return m != nil && m.ID == rec.Vision && visionImageModel(m, id == claudeVision)
	}) {
		return "", errVision
	}
	opts.Metadata[executor.PinnedAuthMetadataKey] = selected.ID
	out, err := r.manager.Execute(ctx, []string{provider}, executor.Request{Model: rec.Vision, Payload: payload}, opts)
	if err != nil {
		return "", visionRequestFailure(err)
	}
	text, err := readVisionText(id == claudeVision, out.Payload)
	if err != nil {
		return "", visionFailure("vision_response")
	}
	token, _ := selected.Metadata["access_token"].(string)
	for _, key := range []string{selected.Attributes["api_key"], token} {
		if key != "" && strings.Contains(text, key) {
			return "", errVision
		}
	}
	return text, err
}

func readVisionText(anthropic bool, raw []byte) (string, error) {
	if !json.Valid(raw) {
		return "", errVision
	}
	root := gjson.ParseBytes(raw)
	if root.Get("error").Exists() && root.Get("error").Type != gjson.Null {
		return "", errVision
	}
	var text string
	if anthropic {
		if root.Get("stop_reason").String() != "end_turn" {
			return "", errVision
		}
		var lines []string
		for _, part := range root.Get("content").Array() {
			if part.Get("type").String() == "text" && part.Get("text").Type == gjson.String {
				lines = append(lines, part.Get("text").String())
			}
		}
		text = strings.Join(lines, "\n")
	} else {
		choice := root.Get("choices.0")
		if choice.Get("finish_reason").String() != "stop" || choice.Get("message.content").Type != gjson.String {
			return "", errVision
		}
		text = choice.Get("message.content").String()
	}
	text = strings.TrimSpace(text)
	if !validVisionText(text) {
		return "", errVision
	}
	return text, nil
}

func validVisionText(text string) bool {
	return text != "" && len(text) <= maxDescription && !containsMedia(text) && !hasImageData(text)
}

var visionSample = sync.OnceValue(func() string {
	img := image.NewRGBA(image.Rect(0, 0, 192, 96))
	for y := 0; y < 96; y++ {
		for x := 0; x < 192; x++ {
			col := color.RGBA{R: 235, G: 30, B: 30, A: 255}
			if x >= 96 {
				col = color.RGBA{R: 20, G: 45, B: 245, A: 255}
			}
			img.SetRGBA(x, y, col)
		}
	}
	var buf bytes.Buffer
	if png.Encode(&buf, img) != nil {
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
})

func (r *Route) testVision(c *gin.Context, p routeChange) {
	var candidate routeRecord
	// Resolve the same revision and key binding as save without holding the
	// config lock across the provider call or writing any state to disk.
	r.lock.Lock()
	f, err := loadRoutes(r.path)
	if err != nil || p.Revision != f.Revision {
		r.lock.Unlock()
		c.Status(http.StatusConflict)
		return
	}
	for _, rec := range f.Routes {
		if rec.ID == p.ID {
			candidate = rec
			break
		}
	}
	if candidate.ID != p.ID || p.KeyBox != "" {
		err = errSettings
	} else {
		err = r.prepareVision(&f, &candidate, p)
	}
	r.lock.Unlock()
	if err == errKey {
		c.JSON(400, gin.H{"error": "invalid_key_box"})
		return
	}
	if err != nil || p.Fields.Vision == "off" || visionSample() == "" {
		c.Status(400)
		return
	}
	candidate.routeFields = *p.Fields
	start := time.Now()
	text, err := r.bridge(candidate, f.Scope).vision(c.Request.Context(), visionSample(), "Name the two solid colors in this image from left to right. Reply with just their names.")
	text = strings.TrimSpace(text)
	if reason, ok := err.(visionFailure); ok {
		c.JSON(502, gin.H{"error": string(reason)})
		return
	}
	if err != nil || !validVisionText(text) || len(text) > 512 || strings.Contains(text, f.Scope) {
		c.JSON(502, gin.H{"error": "vision_unavailable"})
		return
	}
	for _, rec := range f.Routes {
		if strings.Contains(text, rec.Key) || rec.VisionKey != "" && strings.Contains(text, rec.VisionKey) {
			c.JSON(502, gin.H{"error": "vision_unavailable"})
			return
		}
	}
	c.JSON(200, gin.H{"model": candidate.Vision, "elapsed_ms": time.Since(start).Milliseconds(), "text": text})
}
