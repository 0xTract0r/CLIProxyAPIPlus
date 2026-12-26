package ccbridge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const shellLog = "Chunk ID: cd2ef3\nWall time: 0.132 seconds\nProcess exited with code 0\nOriginal token count: 103549\nOutput:\n"
const clipMarker = "…93549 tokens truncated…"
const clipRest = `","TEST_CODE_17",["keep this","END"]]</script>`

func clippedPage() string {
	return shellLog + `before <img src="data:image/jpeg;base64,/9j/BEFORE` + strings.Repeat("A", 19720) + clipMarker + "XYZ" + clipRest
}

func TestDesktopClippedPage(t *testing.T) {
	text := clippedPage()
	for _, format := range []string{"jpeg", "png", "webp"} {
		header := map[string]string{"jpeg": "jpeg;base64,/9j/", "png": "png;base64,iVBORw0KGgo", "webp": "webp;base64,UklGR"}[format]
		page := strings.Replace(text, "jpeg;base64,/9j/", header, 1)
		blocks := []any{map[string]any{"type": "input_text", "text": page}}
		encoded, _ := json.Marshal(blocks)
		for _, out := range []any{page, blocks, string(encoded), strings.Replace(page, "keep this", "keep > this", 1)} {
			expectedTail := clipRest
			if value, ok := out.(string); ok && strings.Contains(value, "keep > this") {
				expectedTail = strings.Replace(clipRest, "keep this", "keep > this", 1)
			}
			items := strings.Replace(webResult("function_call", out), `"name":"read"`, `"name":"exec_command"`, 1)
			calls := 0
			b := desktopFixture(t, func(data []byte) string {
				calls++
				msg := gjson.GetBytes(data, "messages.1")
				cleaned := msg.Get("content").Str
				if msg.Get("tool_call_id").Str != "web1" || !strings.HasPrefix(cleaned, shellLog+"before ") || !strings.Contains(cleaned, "[truncated embedded image omitted]") || !strings.HasSuffix(cleaned, expectedTail) ||
					strings.Contains(string(data), "BEFORE") || strings.Contains(string(data), "XYZ") || strings.Contains(string(data), "data:image") || hasImageData(string(data)) || validateChat(data) != nil {
					t.Fatal("leaked fragment, lost text or invalid pairing")
				}
				return reply
			})
			b.model = "off"
			for _, tail := range []string{"", `,{"role":"user","content":"continue"}`} {
				w := request(t, b, compatInput(items+tail), "owner", historySession, false, false)
				if w.Code != 200 {
					t.Fatalf("%s status %d, calls %d", format, w.Code, calls)
				}
			}
			if calls != 2 {
				t.Fatal(calls)
			}
		}
	}
}

func TestDesktopClippedPageReject(t *testing.T) {
	text := clippedPage()
	deny := func([]byte) string { t.Error("untrusted fragment reached upstream"); return "" }
	b := desktopFixture(t, deny)
	for name, bad := range map[string]string{
		"unrelated close":      strings.Replace(strings.TrimPrefix(text, shellLog), "keep this", "keep > this", 1),
		"prior fake attribute": strings.Replace(strings.Replace(text, " src=", " data-src=", 1), "keep this", "keep > this", 1),
		"missing header":       strings.TrimPrefix(text, shellLog),
		"truncated header":     strings.Replace(text, "Original token count: ", "", 1),
		"zero marker":          strings.Replace(text, clipMarker, "…0 tokens truncated…", 1),
		"double":               text + clipMarker,
		"no src":               strings.Replace(text, " src=", " data-src=", 1),
		"wrong signature":      strings.Replace(text, "/9j/", "nope", 1),
		"too short":            strings.Replace(text, strings.Repeat("A", 19720), "", 1),
		"tail missing":         strings.Replace(text, "XYZ", "", 1),
		"broken tail":          strings.Replace(text, "XYZ", "X\nYZ", 1),
		"missing boundary":     strings.TrimSuffix(text, clipRest),
		"bare":                 strings.Replace(text, `<img src="`, "", 1),
		"second image":         text + " " + pngFixture(t, 3),
		"extra field":          text + " data:image/svg+xml,%3Csvg/%3E",
	} {
		t.Run(name, func(t *testing.T) {
			if w := request(t, b, compatInput(webResult("function_call", bad)), "owner", historySession, false, false); w.Code != 400 {
				t.Fatal("ambiguous output accepted", w.Code)
			}
		})
	}
	raw, _ := json.Marshal(text)
	for _, items := range []string{`{"role":"user","content":` + string(raw) + `}`, `{"type":"input_image","image_url":` + string(raw) + `}`, strings.Replace(webResult("function_call", "ok"), `"arguments":"{}"`, `"arguments":`+string(raw), 1)} {
		if request(t, b, compatInput(items), "owner", historySession, false, false).Code != 400 {
			t.Fatal("outside tool output")
		}
	}
	if request(t, fixture(t, deny), compatInput(webResult("function_call", text)), "owner", historySession, false, false).Code != 400 {
		t.Fatal("other route")
	}
}

func TestDesktopCutClosedAndCompacted(t *testing.T) {
	text := shellLog + `before <img alt="size" src="data:image/jpeg;base64,/9j/HELLO` + clipMarker + `ABCD" width="19"> after`
	if got := cleanDesktopCut(text); got != shellLog+`before <img alt="size" src="[truncated embedded image omitted]" width="19"> after` {
		t.Fatal("closed src regression")
	}
	n := 0
	b := historyFixture(t, new(historyStore), func(data []byte) {
		n++
		if hasImageData(string(data)) || containsMedia(string(data)) || strings.Contains(string(data), "BEFORE") || strings.Contains(string(data), "XYZ") {
			t.Fatal("image reached replay")
		}
		if n == 1 && (!strings.Contains(string(data), "TEST_CODE_17") || gjson.GetBytes(data, "messages.#(tool_call_id==\"web1\").role").Str != "tool") {
			t.Fatal("lost receipt")
		}
	})
	prior := checkpoint(t, b, historySession, webResult("function_call", clippedPage()))
	w := request(t, b, compatInput(prior+`,{"role":"user","content":"continue"}`), "owner", historySession, false, false)
	if w.Code != 200 || n != 2 {
		t.Fatal("compact continuation", w.Code, n)
	}
}
