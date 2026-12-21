package ccbridge

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestNetworkImageURLInChromeTool(t *testing.T) {
	img := pngFixture(t, 600)
	events := make([]map[string]any, 48)
	for i := range events {
		events[i] = map[string]any{"method": "Network.responseReceived", "url": "https://example.invalid/log", "status": 200}
	}
	events[36] = map[string]any{"method": "Network.requestWillBeSent", "url": img, "requestMethod": "GET"}
	events[37] = map[string]any{"method": "Network.responseReceived", "url": img, "status": 204}
	raw, _ := json.MarshalIndent(events, "", "  ")
	for _, tc := range []struct {
		format   string
		output   any
		expected int
	}{
		{"blocks", []any{map[string]any{"type": "input_text", "text": "prefix"}, map[string]any{"type": "input_text", "text": "console snapshot"}, map[string]any{"type": "input_text", "text": string(raw)}}, 2},
		{"flat", string(raw), 2},
		{"native", fmt.Sprintf(`{"method":"Network.responseReceived","params":{"response":{"url":%q,"status":204}}}`, img), 1},
	} {
		t.Run(tc.format, func(t *testing.T) {
			hits := 0
			b := desktopFixture(t, func(data []byte) string {
				hits++
				text := gjson.GetBytes(data, "messages.1.content").String()
				if containsMedia(text) || strings.Count(text, "[embedded network image omitted]") != tc.expected || !strings.Contains(text, "204") || gjson.GetBytes(data, "messages.1.tool_call_id").String() != "call1" {
					t.Fatal("network event projection")
				}
				if tc.format == "blocks" && !strings.HasPrefix(text, "prefix\nconsole snapshot\n") {
					t.Fatal("text lost")
				}
				return reply
			})
			encoded, _ := json.Marshal(tc.output)
			req := `{"model":"` + Alias + `","input":[{"type":"function_call","call_id":"call1","name":"js","arguments":"{}"},{"type":"function_call_output","call_id":"call1","output":` + string(encoded) + `}]}`
			w := request(t, b, req, "owner", historySession, false, false)
			if w.Code != 200 || hits != 1 {
				t.Fatalf("HTTP %d calls=%d", w.Code, hits)
			}
		})
	}
}

func TestNetworkImageURLStrictBoundaries(t *testing.T) {
	img := pngFixture(t, 4)
	event := fmt.Sprintf(`{"method":"Network.requestWillBeSent","url":%q,"requestMethod":"GET"}`, img)
	deny := func(data []byte) string { t.Fatal("unexpected egress"); return "" }
	for _, s := range []string{
		strings.Replace(event, "Network.requestWillBeSent", "Other.request", 1),
		strings.Replace(event, "url", "preview", 1),
		strings.Replace(event, img, "data:image/png;base64,AAAA", 1),
		event + " plain text",
		strings.Replace(strings.TrimSuffix(event, "}"), "WillBeSent", `WillBe\u0053ent`, 1) + `,"preview":"data:image/svg+xml,%3Csvg%3E"}`,
		`{"method":"Network.responseReceived","url":"data:image/svg+xml,%3Csvg%3E"}`,
		`[` + event + `,{"method":"Network.responseReceived","url":"data:image/svg+xml,%3Csvg%3E"}]`,
		strings.TrimSuffix(event, "}") + `,"preview":{"url":"Data:Image/svg+xml,%3Csvg%3E"}}`,
		strings.TrimSuffix(event, "}") + `,"preview":"d\u0061ta:image/svg+xml,%3Csvg%3E"}`,
		strings.TrimSuffix(event, "}") + `,"preview":"data:image\/svg+xml,%3Csvg%3E"}`,
		strings.TrimSuffix(event, "}") + fmt.Sprintf(`,"screenshot":%q}`, img),
	} {
		payload, _ := json.Marshal(s)
		body := `{"model":"` + Alias + `","input":[{"type":"function_call","name":"js","arguments":"{}","call_id":"a"},{"type":"function_call_output","call_id":"a","output":[{"type":"input_text","text":` + string(payload) + `}]}]}`
		if request(t, desktopFixture(t, deny), body, "owner", historySession, false, false).Code != 400 {
			t.Fatal("unrecognized media accepted")
		}
	}
	s, _ := json.Marshal(event)
	if request(t, desktopFixture(t, deny), `{"model":"`+Alias+`","input":[{"role":"user","content":`+string(s)+`}]}`, "owner", historySession, false, false).Code != 400 {
		t.Fatal("user message rewritten")
	}
}

func TestNetworkImageHistoryIsolation(t *testing.T) {
	img := pngFixture(t, 6)
	events := fmt.Sprintf(`[{"method":"Network.requestWillBeSent","url":%q,"requestMethod":"GET"}]`, img)
	data, _ := json.Marshal(events)
	items := `{"type":"function_call","name":"js","arguments":"{}","call_id":"cdn"},{"type":"function_call_output","call_id":"cdn","output":[{"type":"input_text","text":` + string(data) + `}]}`
	deny := fixture(t, func([]byte) string { t.Fatal("foreign upstream"); return "" })
	if request(t, deny, `{"model":"`+Alias+`","input":[`+items+`]}`, "owner", historySession, false, false).Code != 400 {
		t.Fatal("foreign route changed")
	}
	store := new(historyStore)
	hits := 0
	b := historyFixture(t, store, func(body []byte) {
		hits++
		if containsMedia(string(body)) || !strings.Contains(string(body), "embedded network image omitted") || !strings.Contains(string(body), "requestMethod") {
			t.Fatal("network image or method mishandled")
		}
	})
	prior := checkpoint(t, b, historySession, items)
	replay := `{"model":"` + Alias + `","input":[` + prior + `,{"role":"user","content":"continue"}]}`
	if request(t, b, replay, "owner", historySession, false, false).Code != 200 || hits != 2 {
		t.Fatal("incorrect history replay")
	}
}
