package ccbridge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestTruncatedImageInToolText(t *testing.T) {
	const start = "prefixZ4"
	const end = "suffixD2"
	const marker = "…12345 tokens truncated…"
	const tag = `<img class="sample" src="data:image/jpeg;base64,/9j/` + start + marker + end + `" width="19">`
	text := "Chunk ID: fixture\nOutput:\nBefore " + tag + " After"
	for _, output := range []any{text, []any{map[string]any{"type": "input_text", "text": text}}} {
		encoded, _ := json.Marshal(output)
		raw := `{"model":"cc-1214-sol","input":[{"type":"function_call","call_id":"abc","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"abc","output":` + string(encoded) + `}]}`
		calls := 0
		b := fixture(t, func(body []byte) string {
			calls++
			got := gjson.GetBytes(body, "messages.1.content").String()
			if got != "Chunk ID: fixture\nOutput:\nBefore [truncated embedded image omitted] After" ||
				gjson.GetBytes(body, "messages.1.tool_call_id").String() != "abc" ||
				strings.Contains(string(body), "prefixZ4") || strings.Contains(string(body), "suffixD2") {
				t.Error("tool text, image removal or pairing invalid")
			}
			return reply
		})
		if w := request(t, b, raw, "owner", "session", false, false); w.Code != 200 || calls != 1 {
			t.Errorf("tool with inline truncated image: status=%d CC calls=%d", w.Code, calls)
		}
	}
}

func TestTruncatedImageGuardStillBlocksMedia(t *testing.T) {
	b := fixture(t, func([]byte) string { t.Fatal("unexpected CC request"); return "" })
	const broken = "data:image/jpeg;base64,/9j/AAAA…4321 tokens truncated…AAAA"
	const fragment = `<img src="` + broken + `">`
	for _, input := range []any{
		map[string]any{"role": "user", "content": fragment},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_image", "image_url": broken}}},
		map[string]any{"type": "function_call_output", "call_id": "c", "output": strings.TrimSuffix(fragment, `">`)},
		map[string]any{"type": "function_call_output", "call_id": "c", "output": fragment + " " + pngFixture(t, 3)},
		map[string]any{"type": "function_call_output", "call_id": "c", "output": `<img src="` + pngFixture(t, 3) + `">`},
		map[string]any{"type": "function_call_output", "call_id": "c", "output": broken},
	} {
		raw, _ := json.Marshal(map[string]any{"model": Alias, "input": []any{input}})
		if w := request(t, b, string(raw), "owner", "", false, false); w.Code != 400 || !strings.Contains(w.Body.String(), errPicture.Error()) {
			t.Error("ambiguous or structured image did not fail closed")
		}
	}
}
