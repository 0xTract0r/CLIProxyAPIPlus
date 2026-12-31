package ccbridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Resolve a draft without persisting it or sending a saved key to a new URL.
func (r *Route) probeTarget(p routeChange) (textTarget, int) {
	r.lock.Lock()
	defer r.lock.Unlock()
	f, err := loadRoutes(r.path)
	if err != nil || p.Revision != f.Revision {
		return textTarget{}, 409
	}
	if p.Fields == nil || p.VisionKeyBox != "" || !validBaseURL(p.Fields.BaseURL) || !routeModel.MatchString(p.Fields.Upstream) || strings.EqualFold(p.Fields.Upstream, "auto") {
		return textTarget{}, 400
	}
	t := textTarget{base: p.Fields.BaseURL, model: p.Fields.Upstream}
	found := p.ID == ""
	for _, item := range f.Routes {
		if item.ID == p.ID {
			found = true
			if item.BaseURL == t.base {
				t.key = item.Key
			}
		}
	}
	if !found {
		return textTarget{}, 400
	}
	if p.KeyBox != "" {
		key, ok := r.lock.unwrap(p.KeyBox, strings.Join([]string{p.Revision, p.Action, p.ID, t.base}, "\n"))
		if !ok {
			return textTarget{}, 400
		}
		t.key = key
	}
	if strings.Contains(strings.ToLower(t.base+t.model), "cck_") || !genericKey.MatchString(t.key) || strings.Contains(t.base+t.model, t.key) || strings.Contains(t.base+t.model, f.Scope) {
		return textTarget{}, 400
	}
	for _, item := range f.Routes {
		if (t.key == item.Key && t.base != item.BaseURL) || t.key == item.VisionKey || strings.Contains(t.base+t.model, item.Key) || (item.VisionKey != "" && strings.Contains(t.base+t.model, item.VisionKey)) {
			return textTarget{}, 400
		}
	}
	return t, 0
}

func (r *Route) testText(c *gin.Context, p routeChange) {
	target, status := r.probeTarget(p)
	if status != 0 {
		c.Status(status)
		return
	}
	start := time.Now()
	if err := probeCompletion(c.Request.Context(), providerClient(target.base), target); err != nil {
		reason, ok := err.(visionFailure)
		if !ok {
			reason = visionFailure("vision_connection")
		}
		c.JSON(502, gin.H{"error": strings.Replace(string(reason), "vision_", "text_", 1)})
		return
	}
	c.JSON(200, gin.H{"ok": true, "elapsed_ms": time.Since(start).Milliseconds()})
}

func probeCompletion(ctx context.Context, client *http.Client, t textTarget) error {
	var random [4]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	challenge := hex.EncodeToString(random[:])
	body, _ := json.Marshal(gin.H{"model": t.model, "stream": false, "max_tokens": 256, "messages": []gin.H{{"role": "user", "content": "Reply only with " + challenge}}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base+completions, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+t.key)
	res, err := client.Do(req)
	if err != nil {
		return visionRequestFailure(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return visionHTTPFailure(res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil || len(raw) > 65536 || !gjson.ValidBytes(raw) || gjson.GetBytes(raw, "error").IsObject() || gjson.GetBytes(raw, "choices.0.finish_reason").String() != "stop" || strings.TrimSpace(gjson.GetBytes(raw, "choices.0.message.content").String()) != challenge {
		return visionFailure("vision_response")
	}
	return nil
}
