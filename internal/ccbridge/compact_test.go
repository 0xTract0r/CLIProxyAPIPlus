package ccbridge

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
)

const streamCompactInput = `{"model":"cc-1214-sol","stream":true,"tools":[{"type":"function","name":"example"}],"input":[{"role":"user","content":"history"},{"type":"function_call","name":"example","call_id":"call1","arguments":"{}"},{"type":"function_call_output","call_id":"call1","output":[{"type":"input_text","text":"result"}]},{"type":"compaction_trigger"}]}`

func TestStreamCompactionRoundTrip(t *testing.T) {
	b := fixture(t, func(body []byte) string {
		obj := gjson.ParseBytes(body)
		for _, field := range []string{"stream_options", "tools", "tool_choice", "parallel_tool_calls", "reasoning_effort"} {
			if obj.Get(field).Exists() {
				t.Fatalf("unexpected %s", field)
			}
		}
		if obj.Get("stream").Bool() || strings.Contains(string(body), "compaction_trigger") ||
			obj.Get("messages.3.tool_call_id").String() != "call1" || obj.Get("messages.3.content").String() != "result" {
			t.Fatal("incorrect upstream compact request")
		}
		return strings.Replace(reply, "OK", "preserved context", 1)
	})
	w := request(t, b, streamCompactInput, "owner", "A", false, false)
	stream := w.Body.String()
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/event-stream" ||
		strings.Contains(stream, "preserved context") || strings.Contains(stream, "history") {
		t.Fatalf("bad compaction response %d", w.Code)
	}
	events := strings.Split(strings.TrimSpace(stream), "\n\n")
	want := []string{"response.created", "response.in_progress", "response.output_item.added", "response.output_item.done", "response.completed"}
	if len(events) != len(want) {
		t.Fatal("incorrect event count")
	}
	var item gjson.Result
	for i, frame := range events {
		name, data, ok := strings.Cut(frame, "\ndata: ")
		event := gjson.Parse(data)
		if !ok || name != "event: "+want[i] || event.Get("type").String() != want[i] || event.Get("sequence_number").Int() != int64(i) {
			t.Fatalf("incorrect event %d", i)
		}
		if i == 3 {
			item = event.Get("item")
			if item.Get("type").String() != "compaction" || item.Get("encrypted_content").String() == "" {
				t.Fatal("missing compaction item")
			}
		}
		if i == 4 && (event.Get("response.output.#").Int() != 1 || event.Get("response.output.0").Raw != item.Raw ||
			event.Get("response.usage.total_tokens").Int() != 14 || event.Get("response.status").String() != "completed") {
			t.Fatal("invalid completed response")
		}
	}
	replay := `{"model":"cc-1214-sol","input":[{"role":"user","content":"before"},` + item.Raw + `,{"role":"user","content":"after"}]}`
	next := fixture(t, func(body []byte) string {
		msgs := gjson.GetBytes(body, "messages")
		if strings.Contains(string(body), "encrypted_content") || strings.Contains(string(body), compactPrefix) ||
			msgs.Get("0.content").String() != "before" || msgs.Get("1.content").String() != "[Conversation summary]\npreserved context" || msgs.Get("2.content").String() != "after" {
			t.Fatal("incorrect replay")
		}
		return reply
	})
	if w := request(t, next, replay, "owner", "A", false, false); w.Code != 200 {
		t.Fatalf("replay failed %d", w.Code)
	}
	reject := fixture(t, func([]byte) string { t.Fatal("unexpected upstream call"); return "" })
	check := func(body, who string) {
		t.Helper()
		if w := request(t, reject, body, who, "A", false, false); w.Code != 400 || strings.Contains(w.Body.String(), compactPrefix) {
			t.Fatal("unsafe replay accepted")
		}
	}
	check(strings.Replace(replay, compactPrefix, compactPrefix+"A", 1), "owner")
	check(strings.Replace(replay, item.Get("encrypted_content").String(), "foreign", 1), "owner")
	reject.id = "other"
	check(replay, "owner")
	reject.id = ""
	reject.scope = session.CallerScope("other")
	check(replay, "other")
}

func TestStreamCompactionRejectsInvalidTriggerAndIncompleteSummary(t *testing.T) {
	b := fixture(t, func([]byte) string { t.Fatal("unexpected upstream call"); return "" })
	for _, body := range []string{
		strings.Replace(streamCompactInput, `"stream":true`, `"stream":false`, 1),
		strings.Replace(streamCompactInput, `{"type":"compaction_trigger"}`, `{"type":"compaction_trigger"},{"type":"compaction_trigger"}`, 1),
		strings.Replace(streamCompactInput, `"history"`, `"data:image/png;base64,unsafe"`, 1),
		strings.Replace(streamCompactInput, `"call_id":"call1"`, `"call_id":"unmatched"`, 1),
	} {
		if w := request(t, b, body, "owner", "A", false, false); w.Code != 400 {
			t.Fatalf("accepted invalid compaction request %d", w.Code)
		}
	}
	if w := request(t, b, streamCompactInput, "owner", "A", false, true); w.Code != 400 {
		t.Fatal("legacy endpoint must not stream")
	}
	for _, raw := range []string{
		strings.Replace(reply, "stop", "length", 1),
		strings.Replace(reply, "stop", "content_filter", 1),
		strings.Replace(reply, "OK", " ", 1),
		strings.Replace(reply, "OK", "data:image/png;base64,unsafe", 1),
		strings.Replace(reply, `"choices"`, `"error":{},"choices"`, 1),
	} {
		b := fixture(t, func([]byte) string { return raw })
		if w := request(t, b, streamCompactInput, "owner", "A", false, false); w.Code < 400 || strings.Contains(w.Body.String(), "response.completed") {
			t.Fatal("unsafe summary accepted")
		}
	}
}
