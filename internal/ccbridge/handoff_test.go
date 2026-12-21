package ccbridge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const checkpointText = "## Goal\nCEDAR\n## Constraints\nread only\n## Actions\nTX317 done, TX971 unknown\n## Evidence\nv23\n## Agents\nfinished\n## Next\ncheck receipt"

func TestDesktopHandoffReplay(t *testing.T) {
	for _, mode := range []string{structuredMode, recentMode} {
		t.Run(mode, func(t *testing.T) {
			var prior string
			for n := 0; n < 10; n++ {
				// 每轮换一个 Bridge，验证重启后仍能恢复。只沿用上一个压缩项。
				b := desktopFixture(t, func(body []byte) string {
					if gjson.GetBytes(body, "messages.0.content").String() != handoffPrompt || gjson.GetBytes(body, "tools").Exists() || gjson.GetBytes(body, "max_tokens").Int() != 8192 || strings.Contains(string(body), "encrypted_content") {
						t.Fatal("unsafe request")
					}
					if n > 0 && strings.Count(string(body), "TX971") != 1 {
						t.Fatal("prior checkpoint missing or duplicated")
					}
					data, _ := json.Marshal(checkpointText)
					return strings.Replace(reply, `"OK"`, string(data), 1)
				})
				b.mode = mode
				raw := strings.Replace(streamCompactInput, `"input":[`, `"input":[`+prior, 1)
				w := request(t, b, raw, "owner", "", false, false)
				if w.Code != 200 || strings.Contains(w.Body.String(), "TX317") {
					t.Fatalf("round %d HTTP %d", n, w.Code)
				}
				var item string
				for _, line := range strings.Split(w.Body.String(), "\n") {
					ev := gjson.Parse(strings.TrimPrefix(line, "data: "))
					if ev.Get("type").String() == "response.output_item.done" {
						if item != "" || ev.Get("item.type").String() != "compaction" {
							t.Fatal("unexpected output item")
						}
						item = ev.Get("item").Raw
					}
				}
				if item == "" {
					t.Fatal("missing compaction")
				}
				prior = item + ","
			}
			b := desktopFixture(t, func(body []byte) string {
				text := gjson.GetBytes(body, "messages.0.content").String()
				if !strings.Contains(text, checkpointText) || strings.Contains(text, "result received") != (mode == recentMode) {
					t.Fatal("wrong recovery after disabling mode")
				}
				return reply
			})
			if request(t, b, `{"model":"`+Alias+`","input":[`+prior+`{"role":"user","content":"continue"}]}`, "owner", "", false, false).Code != 200 {
				t.Fatal("replay")
			}
		})
	}
}

func TestDesktopHandoffSafety(t *testing.T) {
	for _, text := range []string{"incomplete", strings.Replace(checkpointText, "read only", " ", 1), checkpointText + "\n## Next\nretry", strings.Replace(checkpointText, "## Goal", "## Next", 1)} {
		b := desktopFixture(t, func([]byte) string {
			data, _ := json.Marshal(text)
			return strings.Replace(reply, `"OK"`, string(data), 1)
		})
		b.mode = structuredMode
		w := request(t, b, streamCompactInput, "owner", "", false, false)
		if w.Code != 502 || strings.Contains(w.Body.String(), "response.completed") {
			t.Fatal("incomplete checkpoint accepted")
		}
	}
	group := `{"tool_calls":[{"id":"a","function":{"name":"private-tag"}},{"id":"b","function":{"name":"apply_patch"}}]},{"role":"tool","tool_call_id":"a","content":"private-result"},{"role":"tool","tool_call_id":"b","content":"aborted"}`
	notes := recentNotes([]byte(`{"messages":[` + strings.Repeat(group+",", 110) + group + `]}`))
	if len(notes) > 2048 || strings.Contains(notes, "private") || !strings.Contains(notes, "other — result received, edit — aborted") || strings.Count(notes, "other") != strings.Count(notes, "edit") {
		t.Fatal("unsafe or split notes")
	}
}
