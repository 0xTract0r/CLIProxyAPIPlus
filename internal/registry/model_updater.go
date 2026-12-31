package registry

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	modelsFetchTimeout    = 30 * time.Second
	modelsRefreshInterval = 3 * time.Hour
)

var modelsURLs = []string{
	"https://raw.githubusercontent.com/router-for-me/models/refs/heads/main/models.json",
	"https://models.router-for.me/models.json",
}

//go:embed models/models.json
var embeddedModelsJSON []byte

type modelStore struct {
	mu   sync.RWMutex
	data *staticModelsJSON
}

var modelsCatalogStore = &modelStore{}

var updaterOnce sync.Once

var modelsFetchConfig = struct {
	mu       sync.RWMutex
	proxyURL string
}{}

// ModelRefreshCallback is invoked when startup or periodic model refresh detects changes.
// changedProviders contains the provider names whose model definitions changed.
type ModelRefreshCallback func(changedProviders []string)

var (
	refreshCallbackMu     sync.Mutex
	refreshCallback       ModelRefreshCallback
	pendingRefreshChanges []string
)

// SetModelRefreshCallback registers a callback that is invoked when startup or
// periodic model refresh detects changes. Only one callback is supported;
// subsequent calls replace the previous callback.
func SetModelRefreshCallback(cb ModelRefreshCallback) {
	refreshCallbackMu.Lock()
	refreshCallback = cb
	var pending []string
	if cb != nil && len(pendingRefreshChanges) > 0 {
		pending = append([]string(nil), pendingRefreshChanges...)
		pendingRefreshChanges = nil
	}
	refreshCallbackMu.Unlock()

	if cb != nil && len(pending) > 0 {
		cb(pending)
	}
}

func init() {
	// Load embedded data as fallback on startup.
	if err := loadModelsFromBytes(embeddedModelsJSON, "embed"); err != nil {
		log.Warnf("registry: failed to parse embedded models.json (embedded catalog may be incomplete or invalid; continuing startup and will rely on remote model refresh): %v", err)
	}
}

// SetModelsFetchProxy configures the proxy used by remote models catalog refreshes.
// An empty value inherits environment proxy behavior; "direct"/"none" disables proxies.
func SetModelsFetchProxy(proxyURL string) {
	modelsFetchConfig.mu.Lock()
	modelsFetchConfig.proxyURL = strings.TrimSpace(proxyURL)
	modelsFetchConfig.mu.Unlock()
}

var modelCatalog = catalogUpdater{
	filename: "models.json",
	label:    "model refresh",
	restore:  loadModelsFromBytes,
	refresh:  tryRefreshModels,
}

// StartModelsUpdater restores the last validated catalog before auth registration.
func StartModelsUpdater(ctx context.Context, cacheDir string) {
	updaterOnce.Do(func() {
		modelCatalog.start(ctx, cacheDir)
	})
}

func tryRefreshModels(ctx context.Context, label string) []byte {
	oldData := getModels()
	parsed, url := fetchModelsFromRemote(ctx)
	if parsed == nil {
		log.Warnf("%s: fetch failed from all URLs, keeping current data", label)
		return nil
	}

	// Persist the effective snapshot, including sections retained from earlier
	// refreshes. Never replace it with a partial response from a mirror.
	if err := validateModelsCatalog(parsed, true); err != nil {
		log.Warnf("%s: refusing incomplete merged catalog: %v", label, err)
		return nil
	}
	snapshot, err := json.Marshal(parsed)
	if err != nil {
		log.Warnf("%s: encoding snapshot failed: %v", label, err)
		return nil
	}
	changed := detectChangedProviders(oldData, parsed)
	modelsCatalogStore.mu.Lock()
	modelsCatalogStore.data = parsed
	modelsCatalogStore.mu.Unlock()

	if len(changed) == 0 {
		log.Infof("%s completed from %s, no changes detected", label, url)
	} else {
		log.Infof("%s completed from %s, changes detected for providers: %v", label, url, changed)
		notifyModelRefresh(changed)
	}
	return snapshot
}

// fetchModelsFromRemote tries all remote URLs and returns the parsed model catalog
// along with the URL it was fetched from. Returns (nil, "") if all fetches fail.
func fetchModelsFromRemote(ctx context.Context) (*staticModelsJSON, string) {
	client := newModelsFetchClient()
	for _, url := range modelsURLs {
		reqCtx, cancel := context.WithTimeout(ctx, modelsFetchTimeout)
		req, err := http.NewRequestWithContext(reqCtx, "GET", url, nil)
		if err != nil {
			cancel()
			log.Debugf("models fetch request creation failed for %s: %v", url, err)
			continue
		}

		resp, err := client.Do(req)
		if err != nil {
			cancel()
			logCatalogFailure(url, err)
			continue
		}

		if resp.StatusCode != 200 {
			resp.Body.Close()
			cancel()
			log.Infof("models fetch returned %d from %s", resp.StatusCode, url)
			continue
		}

		data, err := readCatalog(resp.Body)
		resp.Body.Close()
		cancel()

		if err != nil {
			logCatalogFailure(url, err)
			continue
		}

		parsed, err := decodeModelsCatalog(data, getModels(), false)
		if err != nil {
			log.Warnf("models validate failed from %s: %v", url, err)
			continue
		}
		return parsed, url
	}
	return nil, ""
}

func newModelsFetchClient() *http.Client {
	client := &http.Client{Timeout: modelsFetchTimeout}

	modelsFetchConfig.mu.RLock()
	proxyURL := modelsFetchConfig.proxyURL
	modelsFetchConfig.mu.RUnlock()

	transport, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
	if errBuild != nil {
		log.Warnf("models updater: failed to configure proxy %q: %v", proxyURL, errBuild)
		return client
	}
	if transport != nil {
		client.Transport = transport
	}
	return client
}

func mergeMissingModelSections(data, fallback *staticModelsJSON) *staticModelsJSON {
	if data == nil {
		return fallback
	}
	if fallback == nil {
		return data
	}

	merged := *data
	if len(merged.Claude) == 0 {
		merged.Claude = cloneModelInfos(fallback.Claude)
	}
	if len(merged.Gemini) == 0 {
		merged.Gemini = cloneModelInfos(fallback.Gemini)
	}
	if len(merged.Vertex) == 0 {
		merged.Vertex = cloneModelInfos(fallback.Vertex)
	}
	if len(merged.GeminiCLI) == 0 {
		merged.GeminiCLI = cloneModelInfos(fallback.GeminiCLI)
	}
	if len(merged.AIStudio) == 0 {
		merged.AIStudio = cloneModelInfos(fallback.AIStudio)
	}
	if len(merged.CodexFree) == 0 {
		merged.CodexFree = cloneModelInfos(fallback.CodexFree)
	}
	if len(merged.CodexTeam) == 0 {
		merged.CodexTeam = cloneModelInfos(fallback.CodexTeam)
	}
	if len(merged.CodexPlus) == 0 {
		merged.CodexPlus = cloneModelInfos(fallback.CodexPlus)
	}
	if len(merged.CodexPro) == 0 {
		merged.CodexPro = cloneModelInfos(fallback.CodexPro)
	}
	if len(merged.Kimi) == 0 {
		merged.Kimi = cloneModelInfos(fallback.Kimi)
	}
	if len(merged.Antigravity) == 0 {
		merged.Antigravity = cloneModelInfos(fallback.Antigravity)
	}
	if len(merged.XAI) == 0 {
		merged.XAI = cloneModelInfos(fallback.XAI)
	}
	return &merged
}

// detectChangedProviders compares two model catalogs and returns provider names
// whose model definitions differ. Codex tiers (free/team/plus/pro) are grouped
// under a single "codex" provider.
func detectChangedProviders(oldData, newData *staticModelsJSON) []string {
	if oldData == nil || newData == nil {
		return nil
	}

	type section struct {
		provider string
		oldList  []*ModelInfo
		newList  []*ModelInfo
	}

	sections := []section{
		{"claude", oldData.Claude, newData.Claude},
		{"gemini", oldData.Gemini, newData.Gemini},
		{"vertex", oldData.Vertex, newData.Vertex},
		{"aistudio", oldData.AIStudio, newData.AIStudio},
		{"codex", oldData.CodexFree, newData.CodexFree},
		{"codex", oldData.CodexTeam, newData.CodexTeam},
		{"codex", oldData.CodexPlus, newData.CodexPlus},
		{"codex", oldData.CodexPro, newData.CodexPro},
		{"kimi", oldData.Kimi, newData.Kimi},
		{"antigravity", oldData.Antigravity, newData.Antigravity},
		{"xai", oldData.XAI, newData.XAI},
	}

	seen := make(map[string]bool, len(sections))
	var changed []string
	for _, s := range sections {
		if seen[s.provider] {
			continue
		}
		if modelSectionChanged(s.oldList, s.newList) {
			changed = append(changed, s.provider)
			seen[s.provider] = true
		}
	}
	return changed
}

// modelSectionChanged reports whether two model slices differ.
func modelSectionChanged(a, b []*ModelInfo) bool {
	if len(a) != len(b) {
		return true
	}
	if len(a) == 0 {
		return false
	}
	aj, err1 := json.Marshal(a)
	bj, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return true
	}
	return string(aj) != string(bj)
}

func notifyModelRefresh(changedProviders []string) {
	if len(changedProviders) == 0 {
		return
	}

	refreshCallbackMu.Lock()
	cb := refreshCallback
	if cb == nil {
		pendingRefreshChanges = mergeProviderNames(pendingRefreshChanges, changedProviders)
		refreshCallbackMu.Unlock()
		return
	}
	refreshCallbackMu.Unlock()
	cb(changedProviders)
}

func mergeProviderNames(existing, incoming []string) []string {
	if len(incoming) == 0 {
		return existing
	}
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	merged := make([]string, 0, len(existing)+len(incoming))
	for _, provider := range existing {
		name := strings.ToLower(strings.TrimSpace(provider))
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		merged = append(merged, name)
	}
	for _, provider := range incoming {
		name := strings.ToLower(strings.TrimSpace(provider))
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		merged = append(merged, name)
	}
	return merged
}

func decodeModelsCatalog(data []byte, fallback *staticModelsJSON, complete bool) (*staticModelsJSON, error) {
	var parsed staticModelsJSON
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("decode models catalog: %w", err)
	}
	// Reject empty or unrelated JSON before filling gaps from the current store.
	if err := validateModelsCatalog(&parsed, complete); err != nil {
		return nil, fmt.Errorf("validate models catalog: %w", err)
	}
	merged := mergeMissingModelSections(&parsed, fallback)
	applyCodexCatalogCompatibility(merged)
	return merged, nil
}

func loadModelsFromBytes(data []byte, source string) error {
	parsed, err := decodeModelsCatalog(data, nil, source == "cache")
	if err != nil {
		return fmt.Errorf("%s: %w", source, err)
	}
	modelsCatalogStore.mu.Lock()
	modelsCatalogStore.data = parsed
	modelsCatalogStore.mu.Unlock()
	return nil
}

func getModels() *staticModelsJSON {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.data
}

func validateModelsCatalog(data *staticModelsJSON, complete bool) error {
	if data == nil {
		return fmt.Errorf("catalog is nil")
	}

	requiredSections := []struct {
		name   string
		models []*ModelInfo
	}{
		{name: "claude", models: data.Claude},
		{name: "gemini", models: data.Gemini},
		{name: "gemini-cli", models: data.GeminiCLI},
		{name: "vertex", models: data.Vertex},
		{name: "aistudio", models: data.AIStudio},
		{name: "codex-free", models: data.CodexFree},
		{name: "codex-team", models: data.CodexTeam},
		{name: "codex-plus", models: data.CodexPlus},
		{name: "codex-pro", models: data.CodexPro},
		{name: "kimi", models: data.Kimi},
		{name: "antigravity", models: data.Antigravity},
		{name: "xai", models: data.XAI},
	}

	count := 0
	for _, section := range requiredSections {
		if complete && len(section.models) == 0 {
			return fmt.Errorf("incomplete model snapshot: missing %s", section.name)
		}
		count += len(section.models)
		if err := validateModelSection(section.name, section.models); err != nil {
			return err
		}
	}
	if count == 0 {
		return fmt.Errorf("catalog has no recognized models")
	}
	return nil
}

func validateModelSection(section string, models []*ModelInfo) error {
	seen := make(map[string]struct{}, len(models))
	for i, model := range models {
		if model == nil {
			return fmt.Errorf("%s[%d] is null", section, i)
		}
		modelID := strings.TrimSpace(model.ID)
		if modelID == "" {
			return fmt.Errorf("%s[%d] has empty id", section, i)
		}
		if _, exists := seen[modelID]; exists {
			return fmt.Errorf("%s contains duplicate model id %q", section, modelID)
		}
		seen[modelID] = struct{}{}
	}
	return nil
}
