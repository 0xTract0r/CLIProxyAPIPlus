package ccbridge

import (
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/convtitle"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

const (
	codexVision     = "codex"
	claudeVision    = "claude"
	customOpenAI    = "custom-openai"
	customAnthropic = "custom-anthropic"
	channelPrefix   = "channel:"
)

type visionSource struct {
	ID              string   `json:"id"`
	Label           string   `json:"label"`
	Models          []string `json:"models"`
	DirectAvailable bool     `json:"direct_available,omitempty"`
	EgressMissing   bool     `json:"egress_missing,omitempty"`
	ManualModel     bool     `json:"manual_model,omitempty"`
	Unverified      []string `json:"unverified_models,omitempty"`
	target          string
}

func (s *routeFields) visionDefaults() {
	if s.VisionSource == "" {
		s.VisionSource = codexVision
	}
	if s.VisionMode == "" {
		s.VisionMode = "auto"
	}
}

func (s routeFields) visionPublic() string {
	return strings.Join([]string{s.VisionSource, s.Vision, s.VisionBaseURL}, "\n")
}

func (s routeFields) customVision() bool {
	return s.VisionSource == customOpenAI || s.VisionSource == customAnthropic
}

func (s routeFields) directVision() bool {
	return s.VisionDirect != nil && *s.VisionDirect && strings.HasPrefix(s.VisionSource, channelPrefix)
}

// Storage validation must not depend on temporary provider availability.
func (s routeFields) validVision() bool {
	s.visionDefaults()
	if s.VisionDirect != nil && *s.VisionDirect && !s.directVision() {
		return false
	}
	if s.VisionMode != "auto" && s.VisionMode != "quick" && s.VisionMode != "detail" {
		return false
	}
	if s.Vision == "off" {
		return s.VisionSource == codexVision && s.VisionBaseURL == ""
	}
	if !routeModel.MatchString(s.Vision) || strings.EqualFold(s.Vision, "auto") {
		return false
	}
	if s.customVision() {
		return validBaseURL(s.VisionBaseURL)
	}
	if s.VisionBaseURL != "" {
		return false
	}
	switch s.VisionSource {
	case codexVision:
		return registry.PrivateVisionName(s.Vision)
	case claudeVision:
		return strings.HasPrefix(s.Vision, "claude-")
	default:
		name, ok := strings.CutPrefix(s.VisionSource, channelPrefix)
		return ok && routeAlias.MatchString(name) && name == strings.ToLower(name)
	}
}

func (r routeRecord) validVisionSecrets() bool {
	if r.customVision() {
		return genericKey.MatchString(r.VisionKey) && r.VisionKey != r.Key && r.VisionTarget == ""
	}
	if strings.HasPrefix(r.VisionSource, channelPrefix) {
		return r.VisionKey == "" && validBaseURL(r.VisionTarget)
	}
	return r.VisionKey == "" && r.VisionTarget == ""
}

func visionImageModel(m *registry.ModelInfo, native bool) bool {
	if m == nil || m.Type == registry.OpenAIImageModelType || !routeModel.MatchString(m.ID) {
		return false
	}
	if native && !strings.HasPrefix(m.ID, "claude-") {
		return false
	}
	if len(m.SupportedInputModalities) != 0 {
		return slices.ContainsFunc(m.SupportedInputModalities, func(v string) bool { return strings.EqualFold(v, "image") })
	}
	// Compatibility models frequently omit input modalities. The editor
	// labels these as unverified. Native Claude still needs a known ID.
	if !native {
		return true
	}
	return slices.ContainsFunc(registry.GetClaudeModels(), func(model *registry.ModelInfo) bool {
		return model != nil && model.ID == m.ID && (strings.HasPrefix(m.ID, "claude-haiku-") || strings.HasPrefix(m.ID, "claude-sonnet-") || strings.HasPrefix(m.ID, "claude-opus-"))
	})
}

func managedVisionSource(a *auth.Auth) (string, string) {
	if a == nil || a.Disabled {
		return "", ""
	}
	base := strings.TrimRight(strings.TrimSpace(a.Attributes["base_url"]), "/")
	if a.Provider == claudeVision && a.Attributes["compat_name"] == "" && (base == "" || base == "https://api.anthropic.com") {
		return claudeVision, ""
	}
	name, ok := strings.CutPrefix(convtitle.ProviderForAuth(a), "openai:")
	if !ok || !routeAlias.MatchString(name) || !validBaseURL(base) {
		return "", ""
	}
	return channelPrefix + name, base
}

// Resolve each channel from its own client registrations. Never infer the
// provider from a shared model name, or select between ambiguous targets.
func (r *Route) visionSources() []visionSource {
	sources := []visionSource{
		{ID: codexVision, Label: "Codex", Models: registry.PrivateVisionModels()},
		{ID: claudeVision, Label: "Claude", Models: []string{}},
	}
	channels := map[string]*visionSource{claudeVision: &sources[1]}
	for _, a := range r.manager.List() {
		id, target := managedVisionSource(a)
		if id == "" {
			continue
		}
		manual := false
		if id != claudeVision {
			var enabled bool
			manual, enabled = r.manager.PrivateVisionChannel(a)
			if !enabled {
				continue
			}
		}
		src := channels[id]
		if src == nil {
			src = &visionSource{ID: id, Label: strings.TrimPrefix(id, channelPrefix), Models: []string{}, EgressMissing: true, ManualModel: manual, target: target}
			channels[id] = src
		}
		if target != src.target {
			src.target = ""
			continue
		}
		if id != claudeVision && !r.manager.PrivateVisionEgressMissing(a) {
			src.EgressMissing = false
		}
		if manual {
			continue
		}
		for _, model := range registry.GetGlobalRegistry().GetModelsForClient(a.ID) {
			if visionImageModel(model, id == claudeVision) && !slices.Contains(src.Models, model.ID) {
				src.Models = append(src.Models, model.ID)
				if id != claudeVision && len(model.SupportedInputModalities) == 0 {
					src.Unverified = append(src.Unverified, model.ID)
				}
			}
		}
	}
	slices.Sort(sources[1].Models)
	for _, src := range channels {
		if src.target != "" && (src.ManualModel || len(src.Models) > 0) {
			src.DirectAvailable = src.EgressMissing
			slices.Sort(src.Unverified)
			slices.Sort(src.Models)
			sources = append(sources, *src)
		}
	}
	slices.SortFunc(sources[2:], func(a, b visionSource) int { return strings.Compare(a.ID, b.ID) })
	return append(sources, visionSource{ID: customOpenAI, Label: "OpenAI Chat Completions", Models: []string{}}, visionSource{ID: customAnthropic, Label: "Anthropic Messages", Models: []string{}})
}

// Shared between save and test. Validation is local and runs under the route
// lock. Only the private copy of the candidate receives unwrapped secrets.
func (r *Route) prepareVision(f *routeFile, item *routeRecord, p routeChange) error {
	s := p.Fields
	if s == nil {
		return errSettings
	}
	item.visionDefaults()
	s.VisionKeySet = nil
	if s.VisionSource == "" && p.Action == "update" {
		// Older panels only know Codex and off. Their fallback selection
		// must not silently replace a configured third-party service.
		if s.VisionBaseURL != "" || p.VisionKeyBox != "" {
			return errSettings
		}
		if item.VisionSource != codexVision || s.Vision == "" {
			s.VisionSource, s.Vision, s.VisionBaseURL = item.VisionSource, item.Vision, item.VisionBaseURL
		}
	}
	if s.VisionMode == "" {
		s.VisionMode = item.VisionMode
	}
	s.visionDefaults()
	if !s.validVision() || strings.Contains(s.visionPublic(), f.Scope) || strings.Contains(strings.ToLower(s.visionPublic()), "cck_") {
		return errSettings
	}
	sameTarget := item.VisionSource == s.VisionSource && item.VisionBaseURL == s.VisionBaseURL
	// Old editors omit this field when toggling a saved route. Never
	// transfer consent across channels, or to an implicit sample request.
	if sameTarget && p.Action == "update" && s.VisionDirect == nil && item.directVision() {
		s.VisionDirect = new(true)
	}
	newDirect := s.directVision() && !(sameTarget && item.directVision())
	if s.customVision() {
		if p.VisionKeyBox != "" {
			label := strings.Join([]string{p.Revision, p.Action, p.ID, "vision", s.VisionSource, s.VisionBaseURL}, "\n")
			key, ok := r.lock.unwrap(p.VisionKeyBox, label)
			if !ok {
				return errKey
			}
			item.VisionKey = key
		} else if !sameTarget || item.VisionKey == "" {
			return errKey
		}
		item.VisionTarget = ""
	} else {
		if p.VisionKeyBox != "" {
			return errKey
		}
		item.VisionKey = ""
		if s.Vision == "off" {
			item.VisionTarget = ""
		} else if p.Action == "test_vision" || !sameTarget || s.Vision != item.Vision || strings.HasPrefix(s.VisionSource, channelPrefix) {
			found := false
			for _, src := range r.visionSources() {
				if src.ID == s.VisionSource && (src.ManualModel || slices.Contains(src.Models, s.Vision)) {
					if newDirect && !src.DirectAvailable {
						return errSettings
					}
					// Require unbinding before a same-name channel can change its origin.
					if sameTarget && item.VisionTarget != "" && src.target != item.VisionTarget {
						return errSettings
					}
					item.VisionTarget, found = src.target, true
					break
				}
			}
			// Unrelated updates may preserve an offline channel but not grant new access.
			if !found && (p.Action == "test_vision" || !sameTarget || s.Vision != item.Vision || newDirect) {
				return errSettings
			}
		}
	}
	if item.VisionKey != "" && (strings.Contains(s.visionPublic(), item.VisionKey) || item.VisionKey == f.Scope) {
		return errKey
	}
	for _, old := range f.Routes {
		if strings.Contains(s.visionPublic(), old.Key) || (old.VisionKey != "" && strings.Contains(s.visionPublic(), old.VisionKey)) {
			return errSettings
		}
		if item.VisionKey != "" && (item.VisionKey == old.Key || item.VisionKey == old.VisionKey && (s.VisionSource != old.VisionSource || s.VisionBaseURL != old.VisionBaseURL)) {
			return errKey
		}
	}
	return nil
}
