package registry

import (
	"slices"
	"testing"
)

func TestPrivateVisionCatalog(t *testing.T) {
	cat := []byte(`{"models":[{"slug":"gpt-5.6-sol","input_modalities":["text","image"]},{"slug":"gpt-6-astra","input_modalities":["text"]},{"slug":"gpt-5.4-mini","visibility":"hide","input_modalities":["image"]},{"slug":"gpt-6.3-astra","input_modalities":["image"]}]}`)
	ms := []*ModelInfo{{ID: "gpt-5.6-sol"}, {ID: "gpt-6-astra"}, {ID: "gpt-5.4-mini"}, {ID: "gpt-6-luna", SupportedInputModalities: []string{"IMAGE"}}, {ID: "gpt-6.1-terra"}, {ID: "gpt-image-2", SupportedInputModalities: []string{"image"}}, {ID: "foo/gpt-6.2-sol"}, {ID: "gpt-6.2-sol(high)"}, {ID: "gpt-6-sol", Type: OpenAIImageModelType, SupportedInputModalities: []string{"IMAGE"}}}
	if got := privateVisionModels(ms, cat); !slices.Equal(got, []string{"gpt-6.2-sol", "gpt-6.1-sol", "gpt-5.6-sol", "gpt-6-luna"}) {
		t.Fatalf("unexpected candidates: %v", got)
	}
	if PrivateVisionAllowed("gpt-98-sol") || PrivateVisionAllowed("gpt-6.2-sol(high)") || PrivateVisionName("gpt-image-2") {
		t.Fatal("untrusted candidate")
	}
}
