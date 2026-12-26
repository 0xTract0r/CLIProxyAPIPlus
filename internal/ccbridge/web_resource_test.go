package ccbridge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const iconTestURL = `data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24'%3E%3Cpath id='SVG_CANARY'/%3E%3C/svg%3E`

func TestDesktopWebResourceMatrix(t *testing.T) {
	const simple = "data:image/svg+xml,%3Csvg%20id=%22SVG_CANARY%22/%3E"
	svg64 := "data:image/svg+xml;base64,PHN2Zy8+"
	png := pngFixture(t, 3)
	for name, text := range map[string]string{
		"icon":      `<link rel="icon" type="image/svg+xml" href="` + iconTestURL + `" />`,
		"shortcut":  "<LINK\nHREF='" + simple + "' sizes='32x32' REL=\"shortcut ICON\">",
		"touch":     `<link href="` + png + `" rel="apple-touch-icon">`,
		"mask":      `<link rel="mask-icon" href="` + svg64 + `" color="steelblue">`,
		"social":    `<meta property="og:image" content="` + iconTestURL + `">`,
		"card":      `<meta content='` + simple + `' name="twitter:image">`,
		"poster":    `<video controls poster="` + iconTestURL + `"></video>`,
		"preload":   `<link href="` + iconTestURL + `" as="image" rel="preload">`,
		"svg-image": `<image xlink:href="` + png + `" />`,
		"markdown":  `![sample](` + simple + `)`,
		"network":   `{"method":"Network.responseReceived","params":{"response":{"url":"` + simple + `","status":204}}}`,
		"mixed":     `<link rel='icon' href='` + simple + `'>` + cssFixture + `<img src="` + png + `">`,
	} {
		t.Run(name, func(t *testing.T) {
			content := "Output:\nBEGIN " + text + " END"
			if name == "network" {
				content = text
			}
			blocks := []any{map[string]any{"type": "input_text", "text": content}}
			encoded, _ := json.Marshal(blocks)
			for _, kind := range []string{"function_call", "custom_tool_call"} {
				for _, output := range []any{content, blocks, string(encoded)} {
					hits := 0
					b := desktopFixture(t, func(data []byte) string {
						hits++
						got := gjson.GetBytes(data, "messages.1.content").String()
						if !strings.Contains(got, "omitted]") || hasImageData(string(data)) || containsMedia(string(data)) || strings.Contains(string(data), "SVG_CANARY") || gjson.GetBytes(data, "messages.1.tool_call_id").Str != "web1" || (name != "network" && (!strings.HasPrefix(got, "Output:\nBEGIN") || !strings.HasSuffix(got, " END"))) {
							t.Fatal("lost text, pair or image isolation")
						}
						return reply
					})
					b.model = "off"
					w := request(t, b, compatInput(webResult(kind, output)+`,{"role":"user","content":"next"}`), "owner", historySession, false, false)
					if w.Code != 200 || hits != 1 {
						t.Fatalf("http %d calls %d", w.Code, hits)
					}
				}
			}
		})
	}
}

func TestDesktopWebResourceReject(t *testing.T) {
	const icon = `<link rel="icon" href="` + iconTestURL + `">`
	deny := func([]byte) string { t.Fatal("unexpected egress"); return "" }
	b := desktopFixture(t, deny)
	for _, bad := range []string{
		strings.Replace(icon, "rel=", "data-rel=", 1), strings.Replace(icon, "href=", "data-href=", 1),
		strings.Replace(icon, "icon", "not-icon", 1), strings.Replace(icon, "link", "link-button", 1),
		strings.Replace(icon, "rel=", `rel="other" rel=`, 1), strings.Replace(icon, "href=", `href="other" href=`, 1),
		strings.TrimSuffix(icon, ">"), strings.Replace(icon, "/%3E%3C/svg%3E", "", 1),
		strings.Replace(icon, "rel=", `title=' rel="icon"' data-rel=`, 1),
		strings.Replace(icon, "link", "a", 1), icon + " " + iconTestURL,
		`<meta name="description" content="` + iconTestURL + `">`,
		`<link rel="preload" as="script" href="` + iconTestURL + `">`,
		`<link rel="icon" href="data:image/png;base64,AAAA">`,
		`[{"type":"input_text","text":"duplicate","text":"<link rel='icon' href='data:image/svg+xml,%3Csvg/%3E'>"}]`,
	} {
		if w := request(t, b, compatInput(webResult("function_call", bad)), "owner", historySession, false, false); w.Code != 400 {
			t.Fatal("ambiguous resource was accepted")
		}
	}
	escaped, _ := json.Marshal(icon)
	for _, item := range []string{`{"role":"user","content":` + string(escaped) + `}`, `{"type":"compaction_summary","summary":` + string(escaped) + `}`, strings.Replace(webResult("function_call", "ok"), `"arguments":"{}"`, `"arguments":`+string(escaped), 1)} {
		if request(t, b, compatInput(item), "owner", historySession, false, false).Code != 400 {
			t.Fatal("unsafe input scope")
		}
	}
	other := desktopFixture(t, deny)
	other.id = "other"
	if request(t, other, compatInput(webResult("function_call", strings.Replace(icon, iconTestURL, pngFixture(t, 3), 1))), "owner", historySession, false, false).Code != 400 {
		t.Fatal("other route")
	}
}
