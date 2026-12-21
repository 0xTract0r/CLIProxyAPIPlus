package registry

import (
	"regexp"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
)

// This is a storage constraint, not permission to dispatch. A temporary
// outage or catalog downgrade must not invalidate the private routes file.
var privateGPTName = regexp.MustCompile(`^gpt-[0-9]{1,2}(?:\.[0-9]{1,2})?-(?:sol|luna|astra|terra|mini|chat-thinking)$`)

func PrivateVisionName(id string) bool { return privateGPTName.MatchString(id) }

func PrivateVisionModels() []string {
	return privateVisionModels(GetGlobalRegistry().GetAvailableModelsByProvider("codex"), GetCodexClientModelsJSON())
}

// Preserve the two original transport-tested models on older catalogs.
// For additional models require native Codex availability and a positive
// image capability. Never infer vision support from the fallback template.
func privateVisionModels(available []*ModelInfo, catalog []byte) []string {
	ids := []string{"gpt-6.2-sol", "gpt-6.1-sol"}
	native := map[string]bool{}
	gjson.GetBytes(catalog, "models").ForEach(func(_, m gjson.Result) bool {
		id := m.Get("slug").String()
		if PrivateVisionName(id) {
			native[id] = m.Get("visibility").String() != "hide" && m.Get(`input_modalities.#(=="image")`).Exists()
		}
		return true
	})
	for _, m := range available {
		if m == nil || !PrivateVisionName(m.ID) || slices.Contains(ids, m.ID) || m.Type == OpenAIImageModelType {
			continue
		}
		capable, known := native[m.ID]
		if known && !capable {
			continue
		}
		if len(m.SupportedInputModalities) > 0 {
			capable = slices.ContainsFunc(m.SupportedInputModalities, func(v string) bool { return strings.EqualFold(v, "image") })
		}
		if capable {
			ids = append(ids, m.ID)
		}
	}
	slices.Sort(ids[2:])
	return ids
}

func PrivateVisionAllowed(id string) bool {
	return PrivateVisionName(id) && slices.Contains(PrivateVisionModels(), id)
}
