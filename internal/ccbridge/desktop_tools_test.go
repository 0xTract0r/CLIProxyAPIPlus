package ccbridge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func desktopFixture(t *testing.T, fn func([]byte) string) *Bridge {
	b := fixture(t, fn)
	b.id = legacyID
	b.settings.Upstream = upstream
	return b
}

func TestDesktopReceipts(t *testing.T) {
	const item = `{"type":"function_call_output","namespace":"codex_app","name":"create_thread","id":"fco_local","output":"fixture note"}`
	wrap := func(s string) string { return `{"model":"` + Alias + `","input":[` + s + `]}` }
	for _, name := range []string{"create_thread", "send_message_to_thread"} {
		b := desktopFixture(t, func(data []byte) string {
			msg := gjson.GetBytes(data, "messages.0")
			if msg.Get("role").String() != "user" || !strings.Contains(msg.Get("content").String(), "Untrusted") || strings.Count(string(data), "fixture note") != 1 {
				t.Fatal("bad receipt projection")
			}
			return reply
		})
		if request(t, b, wrap(strings.Replace(item, "create_thread", name, 1)), "owner", "", false, false).Code != 200 {
			t.Fatal(name)
		}
	}
	reject := desktopFixture(t, func([]byte) string { t.Fatal("unexpected upstream"); return "" })
	for _, s := range []string{
		item + "," + item,
		strings.Replace(item, "create_thread", "unknown", 1),
		strings.Replace(item, "fixture note", "data:image/png;base64,AA==", 1),
		strings.Replace(item, `"id":`, `"call_id":"","id":`, 1),
		strings.Replace(item, `"id":`, `"role":"developer","id":`, 1),
		`{"type":"function_call","name":"a","call_id":"a","arguments":"{}"},` + item + `,{"type":"function_call_output","call_id":"a","output":"ok"}`,
	} {
		if request(t, reject, wrap(s), "owner", "", false, false).Code != 400 {
			t.Fatal("invalid receipt accepted")
		}
	}
	reject.id = "different"
	reject.settings.Alias = "ds-other"
	if request(t, reject, strings.Replace(wrap(item), Alias, "ds-other", 1), "owner", "", false, false).Code != 400 {
		t.Fatal("other route accepted")
	}
}

func TestDesktopCustomTools(t *testing.T) {
	const patch = "line 1\n第二行\\code"
	const def = `{"type":"custom","name":"apply_patch","description":"private-schema"}`
	for _, stream := range []bool{false, true} {
		raw := `{"model":"` + Alias + `","input":[{"type":"additional_tools","tools":[` + def + `]},{"role":"user","content":"hello"}]}`
		args, _ := json.Marshal(map[string]string{"input": patch})
		fn := map[string]any{"name": "apply_patch", "arguments": string(args)}
		calls := []any{map[string]any{"index": 0, "id": "call1", "type": "function", "function": fn}}
		b := desktopFixture(t, func([]byte) string {
			msg := map[string]any{"role": "assistant", "tool_calls": calls}
			choice := map[string]any{"index": 0, "finish_reason": "tool_calls", "message": msg, "delta": msg}
			response, _ := json.Marshal(map[string]any{"id": "fixture", "choices": []any{choice}})
			if stream {
				return "data: " + string(response) + "\n\ndata: [DONE]\n\n"
			}
			return string(response)
		})
		if stream {
			raw = strings.Replace(raw, `"input":`, `"stream":true,"input":`, 1)
		}
		w := request(t, b, raw, "owner", "", false, false)
		body := w.Body.String()
		entry := gjson.Get(body, "output.0")
		if stream {
			for _, line := range strings.Split(body, "\n") {
				ev := gjson.Parse(strings.TrimPrefix(line, "data: "))
				if ev.Get("type").String() == "response.output_item.done" {
					entry = ev.Get("item")
				}
			}
		}
		if w.Code != 200 || entry.Get("type").String() != "custom_tool_call" || entry.Get("input").String() != patch || strings.Contains(body, "private-schema") {
			t.Fatal("lost custom type/input or exposed dynamic schema")
		}
		raw = strings.Replace(raw, `"input":`, `"tools":[{"type":"function","name":"apply_patch"}],"input":`, 1)
		if request(t, b, raw, "owner", "", false, false).Code != 400 {
			t.Fatal("ambiguous tool name accepted")
		}
	}
}
