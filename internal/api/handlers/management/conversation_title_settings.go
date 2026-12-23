package management

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/convtitle"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

type titleSettings struct {
	Enabled         bool              `json:"enabled"`
	Primary         convtitle.Target  `json:"primary"`
	Fallback        *convtitle.Target `json:"fallback"`
	FallbackEnabled bool              `json:"fallback_enabled"`
	IntervalMinutes int               `json:"interval_minutes"`
}

type titleProvider struct {
	ID     string   `json:"id"`
	Label  string   `json:"label"`
	Models []string `json:"models"`
}

type titleCatalog []titleProvider

func (p titleCatalog) contains(t convtitle.Target) bool {
	for _, provider := range p {
		if provider.ID == t.Provider {
			return slices.Contains(provider.Models, t.Model)
		}
	}
	return false
}

// Enumerate registered models per eligible credential, not from the merged
// /models catalog. Do not expose URLs, account identifiers or key material.
func (h *Handler) titleCatalog(allowFree, globalProxy bool) titleCatalog {
	out := titleCatalog{}
	if h.authManager == nil || h.authManager.HomeEnabled() {
		return out
	}
	models := map[string]map[string]bool{}
	for _, a := range h.authManager.List() {
		provider := convtitle.ProviderForAuth(a)
		if provider == "" || a.Status == auth.StatusDisabled || a.AutoQuarantined || (!globalProxy && strings.TrimSpace(a.ProxyURL) == "") {
			continue
		}
		if provider == "codex" && !allowFree && strings.EqualFold(strings.TrimSpace(a.Attributes["plan_type"]), "free") {
			continue
		}
		for _, m := range registry.GetGlobalRegistry().GetModelsForClient(a.ID) {
			if m == nil || !(convtitle.Target{Provider: provider, Model: m.ID}).Valid() {
				continue
			}
			if models[provider] == nil {
				models[provider] = map[string]bool{}
			}
			models[provider][m.ID] = true
		}
	}
	labels := map[string]string{"codex": "Codex", "claude": "Claude", "gemini": "Google Gemini", "gemini-cli": "Google Gemini CLI"}
	for id, items := range models {
		label := labels[id]
		if label == "" {
			label = strings.TrimPrefix(id, "openai:") + " (OpenAI compatible)"
		}
		p := titleProvider{ID: id, Label: label}
		for m := range items {
			p.Models = append(p.Models, m)
		}
		slices.Sort(p.Models)
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b titleProvider) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func currentTitles(cfg *config.Config) titleSettings {
	p := convtitle.FromConfig(cfg.ConversationTitleRouting)
	s := titleSettings{Enabled: cfg.ConversationTitles && p.Valid(), Primary: p.Primary, FallbackEnabled: p.FallbackEnabled, IntervalMinutes: p.IntervalMinutes}
	if p.Fallback != (convtitle.Target{}) {
		s.Fallback = &p.Fallback
	}
	return s
}

func (s titleSettings) routing() config.TitleRouting {
	c := config.TitleRouting{Primary: config.TitleTarget(s.Primary), FallbackEnabled: s.FallbackEnabled, IntervalMinutes: s.IntervalMinutes}
	if s.Fallback != nil {
		c.Fallback = config.TitleTarget(*s.Fallback)
	}
	return c
}

func (s titleSettings) valid(catalog titleCatalog, old titleSettings) bool {
	if s.IntervalMinutes < 30 || s.IntervalMinutes > 1440 || !s.Primary.Valid() {
		return false
	}
	// Keep an expired primary editable so an operator can add a working fallback.
	if !catalog.contains(s.Primary) && (s.Primary != old.Primary || (s.Enabled && !s.FallbackEnabled && !old.Enabled)) {
		return false
	}
	if s.Fallback == nil {
		return !s.FallbackEnabled
	}
	if !s.Fallback.Valid() || *s.Fallback == s.Primary {
		return false
	}
	return catalog.contains(*s.Fallback) || (!s.FallbackEnabled && old.Fallback != nil && *old.Fallback == *s.Fallback)
}

func readTitleJSON(c *gin.Context, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(v) != nil || dec.Decode(new(any)) != io.EOF {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid title settings"})
		return false
	}
	return true
}

func sendTitleSettings(c *gin.Context, policy titleSettings, providers titleCatalog) {
	c.JSON(http.StatusOK, struct {
		titleSettings
		Providers titleCatalog `json:"providers"`
	}{policy, providers})
}

func (h *Handler) GetConversationTitleSettings(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	h.mu.Lock()
	cfg := currentTitles(h.cfg)
	free, proxy := h.cfg.ConversationTitlesAllowFree, strings.TrimSpace(h.cfg.ProxyURL) != ""
	h.mu.Unlock()
	sendTitleSettings(c, cfg, h.titleCatalog(free, proxy))
}

func (h *Handler) PutConversationTitleSettings(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var input titleSettings
	if !readTitleJSON(c, &input) {
		return
	}
	h.mu.Lock()
	catalog := h.titleCatalog(h.cfg.ConversationTitlesAllowFree, strings.TrimSpace(h.cfg.ProxyURL) != "")
	if !input.valid(catalog, currentTitles(h.cfg)) {
		h.mu.Unlock()
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported title policy"})
		return
	}
	// Persist a clone. A failed write must never switch a live route.
	next := h.cfg.CloneForRuntime()
	next.ConversationTitles = input.Enabled
	next.ConversationTitleRouting = input.routing()
	if err := config.SaveConfigPreserveComments(h.configFilePath, next); err != nil {
		h.mu.Unlock()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "cannot persist title settings"})
		return
	}
	h.cfg = next
	snapshot := h.reloadSnapshotConfigLocked()
	convtitle.Default().ApplyConfig(next)
	h.mu.Unlock()
	h.reloadConfigAfterManagementSave(c.Request.Context(), snapshot)
	sendTitleSettings(c, input, catalog)
}

func (h *Handler) TestConversationTitleSettings(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var target convtitle.Target
	if !readTitleJSON(c, &target) {
		return
	}
	h.mu.Lock()
	free, proxy := h.cfg.ConversationTitlesAllowFree, strings.TrimSpace(h.cfg.ProxyURL) != ""
	h.mu.Unlock()
	ok := target.Valid() && h.titleCatalog(free, proxy).contains(target) && convtitle.Default().Probe(c.Request.Context(), target)
	c.JSON(http.StatusOK, gin.H{"ok": ok})
}
