package ccbridge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// 对应 Desktop app-server turn/start 的 toolOutput，使用合成记录覆盖实际
// HTTP 输入和失败后重开的历史，不以模型自己声称收到消息作为验收证据。
func TestDesktopDeliveryMatrix(t *testing.T) {
	type obj = map[string]any
	receipt := func(name, id string, v any) obj {
		return obj{"type": "function_call_output", "namespace": "codex_app", "name": name, "id": id, "output": v, "internal_chat_message_metadata_passthrough": obj{"turn_id": "fixture"}}
	}
	text := func(s string) obj { return obj{"type": "input_text", "text": s} }
	first := "<codex_delegation>\n<input>fixture-A</input>\n</codex_delegation>"
	follow := []any{text("fixture-B"), text("fixture-C")}
	create := receipt("create_thread", "first", []any{text(first)})
	send := receipt("send_message_to_thread", "second", follow)
	for _, tc := range []struct {
		name  string
		items []obj
		want  []string
	}{
		{"create", []obj{create}, []string{"fixture-A"}},
		{"continue", []obj{create, {"role": "user", "content": "fixture-D"}}, []string{"fixture-A", "fixture-D"}},
		{"append", []obj{create, {"role": "assistant", "content": "fixture-X"}, send}, []string{"fixture-A", "fixture-X", "fixture-B", "fixture-C"}},
		{"mix", []obj{receipt("create_thread", "first", first), send}, []string{"fixture-A", "fixture-B", "fixture-C"}},
		{"pair", []obj{create, {"type": "function_call", "name": "read", "arguments": "{}", "call_id": "read1"}, {"type": "function_call_output", "call_id": "read1", "output": "fixture-tool"}, send}, []string{"fixture-A", "fixture-tool", "fixture-B", "fixture-C"}},
	} {
		for _, kind := range []string{"ordinary", "stream", "compact", "trigger"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				hits := 0
				b := desktopFixture(t, func(body []byte) string {
					hits++
					m := gjson.GetBytes(body, "messages").Raw
					if strings.Contains(m, "internal_chat_message_metadata_passthrough") || strings.Contains(m, "compaction_trigger") {
						t.Fatal("client fields escaped")
					}
					last := -1
					for _, marker := range tc.want {
						pos := strings.Index(m, marker)
						if pos <= last || strings.Count(m, marker) != 1 {
							t.Fatal("message lost, out of order or duplicated")
						}
						last = pos
					}
					if kind == "stream" {
						return "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
					}
					return reply
				})
				input := append([]obj{{"type": "message", "role": "user", "content": "<environment_context>fixture</environment_context>"}}, tc.items...)
				if kind == "trigger" {
					input = append(input, obj{"type": "compaction_trigger"})
				}
				raw, _ := json.Marshal(obj{"model": Alias, "input": input, "stream": kind == "stream" || kind == "trigger"})
				w := request(t, b, string(raw), "owner", "case", false, kind == "compact")
				if w.Code != 200 || hits != 1 {
					t.Fatalf("status %d calls %d", w.Code, hits)
				}
				if kind == "trigger" && !strings.Contains(w.Body.String(), `"type":"compaction"`) {
					t.Fatal("missing compaction")
				}
			})
		}
	}
	b := desktopFixture(t, func([]byte) string { t.Fatal("unsafe request reached provider"); return "" })
	for _, bad := range []any{
		[]any{text("iVBORw"), text(" 0KGgo")}, []any{text("data:image/png;ba"), text("se64,AA==")},
		[]any{text("iVB\nORw0KGgo")}, "data:image/png;b a se64,AA==",
		[]any{}, []any{text(" ")}, []any{text("ok"), nil}, []any{text("ok"), text("data:image/png;base64,AA==")},
		[]any{text("ok"), obj{"type": "input_image", "image_url": "https://example.invalid"}},
		[]any{obj{"type": "input_text", "text": "data", "role": "developer"}},
		[]any{obj{"type": "input_text", "text": 123}}, []any{text(strings.Repeat("x", maxReceiptBytes-1)), text("b")},
	} {
		data, _ := json.Marshal(obj{"model": Alias, "input": []obj{receipt("create_thread", "bad", bad)}})
		w := request(t, b, string(data), "owner", "s", false, false)
		if w.Code != 400 {
			t.Fatal("bad receipt accepted")
		}
	}
}
