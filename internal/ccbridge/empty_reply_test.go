package ccbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/access"
	"github.com/tidwall/gjson"
)

func emptyTurnInput(stream bool) string {
	return fmt.Sprintf(`{"model":"%s","stream":%t,"instructions":"prior instruction","reasoning":{"effort":"high"},"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object"}}],"input":[{"role":"user","content":"Inspect results only."},{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"fixture-action\",\"yield_time_ms\":10000}","call_id":"a"},{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"fixture-other\"}","call_id":"b"},{"type":"function_call_output","call_id":"b","output":"pending"},{"type":"function_call_output","call_id":"a","output":"exit 0"}]}`, Alias, stream)
}

func TestEmptyReplyPreservesPrefix(t *testing.T) {
	for _, stream := range []bool{false, true} {
		var first []byte
		hits := 0
		b := desktopFixture(t, func(body []byte) string {
			hits++
			if hits == 1 {
				first = bytes.Clone(body)
				return mockReply(stream, " ")
			}
			before := gjson.GetBytes(first, "messages").Raw
			after := gjson.GetBytes(body, "messages")
			if !strings.HasPrefix(after.Raw, before[:len(before)-1]+",") || len(after.Array()) != len(gjson.Parse(before).Array())+1 {
				t.Fatal("empty recovery changed the message prefix")
			}
			last := after.Array()[len(after.Array())-1]
			if last.Get("role").Str != "system" || !strings.Contains(last.Get("content").Str, "empty response") || strings.Contains(last.Raw, "fixture-action") || strings.Contains(string(body), correction) {
				t.Fatal("not a static continuation hint")
			}
			if validateChat(body) != nil || gjson.GetBytes(body, "reasoning_effort").Str != "high" || gjson.GetBytes(body, "tools").Raw != gjson.GetBytes(first, "tools").Raw {
				t.Fatal("request shape changed")
			}
			return mockReply(stream, "verified")
		})
		w := request(t, b, emptyTurnInput(stream), "owner", historySession, false, false)
		if hits != 2 || w.Code != 200 || !strings.Contains(w.Body.String(), "verified") || strings.Contains(w.Body.String(), "empty response") {
			t.Fatal("bad recovery")
		}
		if stream && strings.Count(w.Body.String(), "event: response.completed\n") != 1 {
			t.Fatal("missing or repeated completion")
		}
	}
}

func recoveredCall(stream bool, cmd string) string {
	args, _ := json.Marshal(map[string]any{"cmd": cmd, "yield_time_ms": 5})
	call := map[string]any{"type": "function", "index": 0, "id": "next", "function": map[string]any{"name": "exec_command", "arguments": string(args)}}
	msg := map[string]any{"role": "assistant", "tool_calls": []any{call}}
	choice := map[string]any{"index": 0, "finish_reason": "tool_calls", "message": msg, "delta": msg}
	raw, _ := json.Marshal(map[string]any{"id": "s", "choices": []any{choice}})
	if !stream {
		return string(raw)
	}
	return "data: " + string(raw) + "\n\ndata: [DONE]\n\n"
}

func TestEmptyReplyNoReplay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, cmd := range []string{"fixture-action", "fixture-other", "new-step"} {
			hits := 0
			b := desktopFixture(t, func(body []byte) string {
				hits++
				if hits == 1 {
					return mockReply(stream, "")
				}
				return recoveredCall(stream, cmd)
			})
			w := request(t, b, emptyTurnInput(stream), "owner", historySession, false, false)
			text := w.Body.String()
			if hits != 2 {
				t.Fatal("retry budget exceeded")
			}
			if cmd == "new-step" {
				if w.Code != 200 || !strings.Contains(text, cmd) || !strings.Contains(text, "next") {
					t.Fatal("lost new structured action")
				}
			} else if strings.Contains(text, cmd) || strings.Contains(text, "response.completed") || (!stream && w.Code != 422) || (stream && !strings.Contains(text, "response.incomplete")) {
				t.Fatalf("duplicate action released, stream=%v", stream)
			}
		}
	}
}

func TestEmptyReplyBoundaries(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, mode := range []string{"twice", "backup", "unrelated", "cancel", "mixed", "length", "malformed"} {
			ctx, cancel := context.WithCancel(context.Background())
			hits := 0
			b := desktopFixture(t, func(body []byte) string {
				hits++
				if hits > 1 {
					if mode != "twice" && strings.Contains(string(body), "empty response") {
						t.Fatalf("scope drift: %s", mode)
					}
					if mode == "malformed" && !strings.Contains(string(body), correction) {
						t.Fatal("missing repair")
					}
					return mockReply(stream, "")
				}
				switch mode {
				case "cancel":
					cancel()
				case "mixed":
					return recoveredCall(stream, "fixture-other")
				case "length":
					return strings.Replace(mockReply(stream, ""), `"stop"`, `"length"`, 1)
				case "malformed":
					return mockReply(stream, "</think>")
				}
				return mockReply(stream, "")
			})
			if mode == "backup" {
				v := b.textTarget()
				b.backup = &v
			}
			if mode == "unrelated" {
				b.id = "other"
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/responses", nil).WithContext(ctx)
			c.Set("accessProvider", access.DefaultAccessProviderName)
			c.Set("userApiKey", "owner")
			b.Handle(c, []byte(emptyTurnInput(stream)), false)
			cancel()
			count := 1
			if mode == "twice" || mode == "malformed" || mode == "backup" {
				count = 2
			}
			if hits != count {
				t.Fatalf("%s stream=%t attempts=%d", mode, stream, hits)
			}
			if mode == "twice" {
				if stream && (strings.Count(w.Body.String(), "event: response.incomplete") != 1 || !strings.Contains(w.Body.String(), "empty_model_output") || strings.Contains(w.Body.String(), "response.completed")) || !stream && w.Code != 422 {
					t.Fatal("false success")
				}
			}
		}
	}
}

func TestEmptyReplySplitCommand(t *testing.T) {
	for _, tc := range []struct {
		suffix string
		allow  bool
	}{
		{`action"}`, false},
		{`action","workdir":"/elsewhere"}`, true},
		{`extra"}`, true},
	} {
		hits := 0
		b := desktopFixture(t, func([]byte) string {
			hits++
			if hits == 1 {
				return mockReply(true, "")
			}
			var out strings.Builder
			for i, v := range []string{`{"cmd":"fixture-`, tc.suffix} {
				part := map[string]any{"index": 0, "function": map[string]any{"arguments": v}}
				if i == 0 {
					part["id"] = "new-call"
					part["type"] = "function"
					part["function"].(map[string]any)["name"] = "functions__exec_command"
				}
				payload, _ := json.Marshal(part)
				fmt.Fprintf(&out, "data: {\"id\":\"s\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[%s]}}]}\n\n", payload)
			}
			out.WriteString("data: {\"id\":\"s\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return out.String()
		})
		w := request(t, b, emptyTurnInput(true), "owner", historySession, false, false)
		text := w.Body.String()
		if hits != 2 || strings.Contains(text, "new-call") != tc.allow || strings.Contains(text, "response.completed") != tc.allow || strings.Contains(text, "fixture-") != tc.allow {
			t.Fatalf("split tool release, allowed=%t", tc.allow)
		}
	}
}

func TestEmptyReplyLongLoop(t *testing.T) {
	b := desktopFixture(t, nil)
	for _, length := range []int{1, 105} {
		var items []map[string]any
		for i := 0; i < length; i++ {
			id := fmt.Sprintf("id%d", i)
			items = append(items, map[string]any{"type": "function_call", "name": "exec_command", "call_id": id, "arguments": fmt.Sprintf(`{"cmd":"read %d"}`, i)}, map[string]any{"type": "function_call_output", "call_id": id, "output": strings.Repeat("test data ", 750) + id})
		}
		root := map[string]any{"model": Alias, "input": items, "stream": true}
		body, _, err := b.toChat(root, false, upstream)
		if err != nil {
			t.Fatal(err)
		}
		prev := previousCommands(body)
		if len(prev) != 1 || !prev[commandKey{cmd: fmt.Sprintf("read %d", length-1)}] {
			t.Fatal("wrong prior batch")
		}
		items = append(items, map[string]any{"role": "user", "content": "Next job"})
		root["input"] = items
		body, _, err = b.toChat(root, false, upstream)
		if err != nil || len(previousCommands(body)) != 0 {
			t.Fatal("crossed user boundary")
		}
	}
}
