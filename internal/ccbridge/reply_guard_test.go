package ccbridge

import (
	"context"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/access"
	"net/http/httptest"
	"time"

	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const leakedPatch = "@@\n*** Begin Patch\n*** Add File: example.txt\n+never-execute\n*** End Patch\n</｜DSML｜ invoke>"
const leakedAnalysis = "<analysis>synthetic-private-marker"
const clientRequest = `{"model":"cc-1214-sol","input":"synthetic","tools":[{"type":"custom","name":"apply_patch","description":"patch"}]}`

func mockReply(stream bool, chunks ...string) string {
	if !stream {
		s, _ := json.Marshal(strings.Join(chunks, ""))
		return strings.Replace(reply, `"OK"`, string(s), 1)
	}
	var buf strings.Builder
	buf.WriteString("data: {\"id\":\"a\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
	for _, v := range chunks {
		enc, _ := json.Marshal(v)
		fmt.Fprintf(&buf, "data: {\"id\":\"a\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\n", enc)
	}
	buf.WriteString("data: {\"id\":\"a\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":50,\"total_tokens\":90}}\n\ndata: [DONE]\n\n")
	return buf.String()
}

func replyRequest(stream bool) string {
	return strings.Replace(clientRequest, `"input":`, fmt.Sprintf(`"stream":%t,"input":`, stream), 1)
}

func TestMalformedReplyRecovery(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, bad := range []string{leakedPatch, leakedAnalysis, "<｜DSML｜ invoke name=\"other\">never-execute"} {
			hits := 0
			b := desktopFixture(t, func(body []byte) string {
				hits++
				if hits == 1 {
					runes := []rune(bad)
					return mockReply(stream, string(runes[:1]), string(runes[1:2]), string(runes[2:]))
				}
				if strings.Contains(string(body), "never-execute") || strings.Contains(string(body), "synthetic-private-marker") || !strings.Contains(string(body), "tool_calls") || !strings.Contains(string(body), "synthetic") {
					t.Error("unsafe correction")
				}
				return mockReply(stream, "OK")
			})
			w := request(t, b, replyRequest(stream), "owner", historySession, false, false)
			s := w.Body.String()
			if w.Code != 200 || hits != 2 || !strings.Contains(s, "OK") || strings.Contains(s, "DSML") || strings.Contains(s, "synthetic-private-marker") || strings.Contains(s, "never-execute") || strings.Contains(s, "custom_tool_call") {
				t.Errorf("recovery failed stream=%t, status=%d calls=%d", stream, w.Code, hits)
			}
			if stream && strings.Count(s, "event: response.completed\n") != 1 {
				t.Error("multiple completions")
			}
		}
	}
}

func TestMalformedReplyHistory(t *testing.T) {
	for _, compact := range []bool{false, true} {
		hits := 0
		b := desktopFixture(t, func(data []byte) string {
			hits++
			m := gjson.GetBytes(data, "messages").Raw
			if strings.Contains(m, "never-execute") || strings.Contains(m, "synthetic-private-marker") || strings.Count(m, "kept-marker") != 2 || !strings.Contains(m, "call_7") || !strings.Contains(m, "new-request") {
				t.Error("history projection")
			}
			return reply
		})
		data, _ := json.Marshal(map[string]any{"model": Alias, "input": []any{
			map[string]any{"role": "user", "content": "<analysis>kept-marker"},
			map[string]any{"role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": "<ana"}, map[string]string{"type": "output_text", "text": leakedAnalysis[4:]}}},
			map[string]any{"type": "function_call", "call_id": "call_7", "name": "read", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": "call_7", "output": "<analysis>kept-marker"},
			map[string]any{"role": "assistant", "content": leakedPatch},
			map[string]any{"role": "user", "content": "new-request"},
		}})
		w := request(t, b, string(data), "owner", historySession, false, compact)
		if w.Code != 200 || hits != 1 {
			t.Fatalf("invalid history %d", w.Code)
		}
	}
}

func TestReplyDelimiterSplits(t *testing.T) {
	for _, s := range []string{leakedAnalysis, leakedPatch, "\t\n*** Begin Patch\n*** Update File: file", "<｜DSML｜ invoke name=x>", "</|DSML|function_calls>", "  <think>trace"} {
		for i := range s {
			var scan replyScan
			scan.feed(s[:i])
			scan.feed(s[i:])
			if !scan.invalid {
				t.Errorf("marker split at %d", i)
			}
		}
	}
	for _, s := range []string{"@@ -1,3 +1,3 @@\n-before\n+after", "\x60\x60\x60diff\n" + leakedPatch + "\n\x60\x60\x60", "Use \x60<｜DSML｜ invoke>\x60 as an example.", "**Heading**", "<analysis-work>", "<div>sample</div>", "<", "@example", "ok"} {
		var scan replyScan
		for _, v := range s {
			scan.feed(string(v))
		}
		if scan.invalid {
			t.Error("example rejected")
		}
	}
}

func TestReplyRetryStops(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, mixed := range []bool{true, false} {
			hits := 0
			b := desktopFixture(t, func(body []byte) string {
				hits++
				res := mockReply(stream, leakedPatch)
				if !mixed {
					return res
				}
				if stream {
					frame := "data: " + `{"id":"a","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"read","arguments":"{}"}}]}}]}` + "\n\n"
					return strings.Replace(res, `data: {"id":"a","choices":[{"index":0,"delta":{},`, frame+`data: {"id":"a","choices":[{"index":0,"delta":{},`, 1)
				}
				return strings.Replace(res, `"role":"assistant"`, `"role":"assistant","tool_calls":[{"id":"c","function":{"name":"read","arguments":"{}"}}]`, 1)
			})
			w := request(t, b, replyRequest(stream), "owner", historySession, false, false)
			want := 2
			if mixed {
				want = 1
			}
			failed := w.Code == 422
			if stream {
				failed = w.Code == 200 && strings.Contains(w.Body.String(), "event: response.incomplete") && !strings.Contains(w.Body.String(), "response.completed")
			}
			if hits != want || !failed || strings.Contains(w.Body.String(), "never-execute") || strings.Contains(w.Body.String(), "tool_call") {
				t.Errorf("terminal failure: %d, hits %d", w.Code, hits)
			}
		}
	}
	hits := 0
	b := desktopFixture(t, func([]byte) string { hits++; return mockReply(true, "first", "</", "｜DSM", "L｜ invoke>") })
	w := request(t, b, replyRequest(true), "owner", historySession, false, false)
	s := w.Body.String()
	if hits != 1 || !strings.Contains(s, "first") || strings.Contains(s, "DSM") || strings.Contains(s, "response.completed") || !strings.Contains(s, "invalid_model_output") {
		t.Error("late rejection after visible output")
	}
}

func TestReplyGuardScope(t *testing.T) {
	b := fixture(t, func([]byte) string { return mockReply(true, leakedAnalysis) })
	w := request(t, b, replyRequest(true), "owner", historySession, false, false)
	if !strings.Contains(w.Body.String(), "synthetic-private-marker") {
		t.Fatal("changed other route")
	}
	for _, stream := range []bool{true, false} {
		hits := 0
		b = desktopFixture(t, func([]byte) string {
			hits++
			return mockReply(stream, "Here is an example:\n\x60\x60\x60diff\n", leakedPatch, "\n\x60\x60\x60")
		})
		w = request(t, b, replyRequest(stream), "owner", historySession, false, false)
		if hits != 1 || w.Code != 200 || !strings.Contains(w.Body.String(), "Begin Patch") {
			t.Fatal("fenced example blocked")
		}
	}
}

func TestReplyRecoveryUsageAndCancel(t *testing.T) {
	enabled := redisqueue.Enabled()
	redisqueue.SetEnabled(true)
	defer redisqueue.SetEnabled(enabled)
	updates, unsub := redisqueue.SubscribeUsage()
	defer unsub()
	for _, cancelled := range []bool{false, true} {
		id := uuid.NewString()
		ctx, cancel := context.WithCancel(logging.WithRequestID(context.Background(), id))
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil).WithContext(ctx)
		c.Set("accessProvider", access.DefaultAccessProviderName)
		c.Set("userApiKey", "owner")
		hits := 0
		b := desktopFixture(t, func([]byte) string {
			hits++
			if hits == 1 {
				if cancelled {
					cancel()
				}
				return mockReply(true, leakedAnalysis)
			}
			return mockReply(true, "safe answer")
		})
		b.Handle(c, []byte(replyRequest(true)), false)
		cancel()
		if cancelled {
			if hits != 1 {
				t.Fatal("retry after cancellation")
			}
			continue
		}
		if hits != 2 || w.Code != 200 {
			t.Fatal("expected corrected response")
		}
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		outcomes := map[bool]int{}
		for len(outcomes) < 2 {
			select {
			case <-timer.C:
				t.Fatal("missing usage for one of the attempts")
			case data := <-updates:
				event := gjson.ParseBytes(data)
				if event.Get("request_id").String() != id {
					continue
				}
				if strings.Contains(string(data), "synthetic-private-marker") || event.Get("tokens.total_tokens").Int() != 90 {
					t.Fatal("usage leak or missing counts")
				}
				outcomes[event.Get("failed").Bool()]++
			}
		}
	}
}

func TestMalformedReplyDoesNotRetryToolOrPartialStream(t *testing.T) {
	call := "data: " + `{"id":"a","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"read","arguments":"{}"}}]}}]}` + "\n\n"
	for _, res := range []string{
		call + mockReply(true, leakedAnalysis),
		strings.TrimSuffix(mockReply(true, leakedAnalysis), "data: [DONE]\n\n"),
		strings.Replace(mockReply(true, leakedAnalysis), `"stop"`, `"length"`, 1),
	} {
		hits := 0
		b := desktopFixture(t, func([]byte) string { hits++; return res })
		w := request(t, b, replyRequest(true), "owner", historySession, false, false)
		if hits != 1 || strings.Contains(w.Body.String(), "response.completed") || strings.Contains(w.Body.String(), "synthetic-private-marker") {
			t.Error("partial result treated as success")
		}
	}
}

func TestReplyRetryOnlyRealToolCalls(t *testing.T) {
	for _, stream := range []bool{true, false} {
		hits := 0
		b := desktopFixture(t, func(data []byte) string {
			hits++
			if hits == 1 {
				return mockReply(stream, leakedPatch)
			}
			if !strings.Contains(string(data), "apply_patch") || strings.Contains(string(data), "never-execute") {
				t.Fatal("bad corrected context")
			}
			fn := map[string]any{"name": "apply_patch", "arguments": `{"input":"*** Begin Patch\\n*** End Patch"}`}
			tc := map[string]any{"index": 0, "id": "safe-call", "type": "function", "function": fn}
			msg := map[string]any{"role": "assistant", "tool_calls": []any{tc}}
			choice := map[string]any{"index": 0, "finish_reason": "tool_calls", "message": msg, "delta": msg}
			raw, _ := json.Marshal(map[string]any{"id": "x", "choices": []any{choice}})
			if stream {
				return "data: " + string(raw) + "\n\ndata: [DONE]\n\n"
			}
			return string(raw)
		})
		w := request(t, b, replyRequest(stream), "owner", historySession, false, false)
		result := gjson.Get(w.Body.String(), "output")
		if stream {
			for line := range strings.SplitSeq(w.Body.String(), "\n") {
				v := gjson.Parse(strings.TrimPrefix(line, "data: "))
				if v.Get("type").String() == "response.completed" {
					result = v.Get("response.output")
				}
			}
		}
		if w.Code != 200 || hits != 2 || len(result.Array()) != 1 || result.Get("0.type").String() != "custom_tool_call" || result.Get("0.call_id").String() != "safe-call" {
			t.Fatal("expected only the new structured tool call")
		}
	}
}

func TestReplyLineBoundaries(t *testing.T) {
	for _, tc := range []struct {
		v   string
		bad bool
	}{
		{"Progress report\n" + leakedPatch, true},
		{"Safe line.\r\n  <analysis>bad", true},
		{"text </｜DSML", true},
		{"\x60incomplete inline\n<｜DSML｜ invoke>", true},
		{"escaped \\\x60 and <｜DSML｜ invoke>", true},
		{"\x60\x60\x60go\n\x60\n" + leakedPatch + "\n\x60\x60\x60", false},
		{"~~~text\n<analysis>example\n~~~", false},
		{"x < 42\n@@ -5 +4 @@\n--- ordinary diff", false},
		{"use \x60\x60 \x60<｜DSML｜ invoke> \x60\x60 as an example", false},
	} {
		for n := range tc.v {
			var s replyScan
			s.feed(tc.v[:n])
			s.feed(tc.v[n:])
			s.finish()
			if s.invalid != tc.bad {
				t.Errorf("line length %d split %d wanted %v", len(tc.v), n, tc.bad)
				break
			}
		}
	}
}
