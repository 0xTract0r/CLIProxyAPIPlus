package ccbridge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const (
	spawn        = `{"type":"function_call","namespace":"collaboration","name":"spawn_agent","call_id":"call_worker","arguments":"{\"task_name\":\"worker\",\"message\":\"Synthetic task.\"}"}`
	spawnOutput  = `{"type":"function_call_output","call_id":"call_worker","output":"started"}`
	forkContext  = `{"type":"message","role":"developer","content":[{"type":"input_text","text":"Worker context."}]}`
	assignment   = `{"type":"agent_message","author":"/root","recipient":"/root/worker","content":[{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: /root/worker\nSender: /root\nPayload:\n"},{"type":"encrypted_content","encrypted_content":"Synthetic task."}],"internal_chat_message_metadata_passthrough":{"turn_id":"internal-marker"}}`
	environment  = `{"type":"message","role":"user","content":[{"type":"input_text","text":"Local guidance"},{"type":"input_text","text":" <environment_context>\nfixture\n</environment_context>\n"}]}`
	notification = `{"type":"agent_message","author":"/root/worker","recipient":"/root","content":[{"type":"input_text","text":"Worker finished."}],"internal_chat_message_metadata_passthrough":{"turn_id":"internal-marker"}}`
)

func TestPrivateAgentReplay(t *testing.T) {
	child := strings.Join([]string{spawn, forkContext, assignment}, ",")
	fresh := strings.Join([]string{forkContext, forkContext, forkContext, environment, assignment}, ",")
	parent := strings.Join([]string{spawn, spawnOutput, notification}, ",")
	for _, tc := range []struct {
		name, input             string
		paired, compact, stream bool
	}{
		{"parent", parent, true, false, false},
		{"child", child, false, false, false},
		{"fresh", fresh, false, false, false},
		{"fresh CLI", forkContext + "," + strings.Replace(fresh, `{"type":"input_text","text":"Local guidance"},`, "", 1), false, false, true},
		{"fresh continued", fresh + "," + parent, true, false, false},
		{"fresh compact", fresh, false, true, false},
		{"continued", child + "," + strings.ReplaceAll(parent, "call_worker", "call_next"), true, false, false},
		{"nested", strings.ReplaceAll(child, "/root", "/root/reviewer"), false, false, false},
		{"compact", child, false, true, false},
		{"stream", child, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			b := fixture(t, func(body []byte) string {
				calls++
				if strings.Contains(string(body), "encrypted_content") || strings.Contains(string(body), "internal-marker") {
					t.Fatal("agent envelope leaked")
				}
				var paired, output, gotTask, gotNotice int
				for _, m := range gjson.GetBytes(body, "messages").Array() {
					if m.Get("tool_calls.0.id").Exists() {
						paired++
					}
					if m.Get("tool_call_id").Exists() {
						output++
					}
					if m.Get("role").String() == "user" {
						if m.Get("content.1.text").String() == "Synthetic task." {
							gotTask++
						}
						if m.Get("content.0.text").String() == "Worker finished." {
							gotNotice++
						}
					}
				}
				want := 0
				if tc.paired {
					want = 1
				}
				if paired != want || output != want || gotNotice != want || (gotTask == 1) != (tc.name != "parent") {
					t.Fatalf("calls=%d outputs=%d notices=%d tasks=%d", paired, output, gotNotice, gotTask)
				}
				if tc.stream {
					return `data: {"id":"s","choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"stop"}]}
data: [DONE]

`
				}
				return reply
			})
			raw := `{"model":"cc-1214-sol","input":[` + tc.input + `]`
			if tc.stream {
				raw += `,"stream":true`
			}
			w := request(t, b, raw+"}", "owner", "session", false, tc.compact)
			if w.Code != 200 || calls != 1 || tc.stream && strings.Count(w.Body.String(), "event: response.completed") != 1 {
				t.Fatal("agent replay failed", w.Code)
			}
		})
	}
}

func TestPrivateAgentDesktopAbortedSpawn(t *testing.T) {
	const placeholder = `{"type":"function_call_output","call_id":"call_worker","output":"aborted"}`
	child := strings.Join([]string{spawn, placeholder, forkContext, forkContext, forkContext, assignment}, ",")
	wrap := func(input string) string { return `{"model":"cc-1214-sol","input":[` + input + `]}` }
	calls := 0
	b := fixture(t, func(body []byte) string {
		calls++
		messages := gjson.GetBytes(body, "messages").Array()
		if len(messages) != 6 ||
			messages[0].Get("tool_calls.0.id").String() != "call_worker" ||
			messages[1].Get("role").String() != "tool" ||
			messages[1].Get("tool_call_id").String() != "call_worker" ||
			messages[1].Get("content").String() != "aborted" ||
			messages[5].Get("role").String() != "user" ||
			messages[5].Get("content.1.text").String() != "Synthetic task." {
			t.Fatal("inherited spawn pair or child task was lost")
		}
		return reply
	})
	if w := request(t, b, wrap(child), "owner", "child", false, false); w.Code != 200 || calls != 1 {
		t.Fatal("Desktop child failed", w.Code)
	}
	for name, input := range map[string]string{
		"mismatched ID":    strings.Replace(child, "call_worker", "other", 1),
		"other result":     strings.Replace(child, "aborted", "started", 1),
		"other tool":       strings.Replace(child, "spawn_agent", "read", 1),
		"other namespace":  strings.Replace(child, "collaboration", "other", 1),
		"custom result":    strings.Replace(child, "function_call_output", "custom_tool_call_output", 1),
		"intervening item": strings.Replace(child, placeholder, forkContext+","+placeholder, 1),
		"missing spawn":    strings.TrimPrefix(child, spawn+","),
		"wrong task":       strings.Replace(child, "Synthetic task.", "Other task.", 1),
	} {
		t.Run(name, func(t *testing.T) {
			b := fixture(t, func([]byte) string { t.Fatal("malformed pair forwarded"); return "" })
			if w := request(t, b, wrap(input), "owner", "child", false, false); w.Code != 400 {
				t.Fatal("unexpected status", w.Code)
			}
		})
	}
}

func TestPrivateAgentReplayRejectsInvalidHandoffs(t *testing.T) {
	b := fixture(t, func([]byte) string { t.Fatal("invalid handoff reached provider"); return "" })
	child := strings.Join([]string{spawn, forkContext, assignment}, ",")
	for name, input := range map[string]string{
		"missing dispatch":   assignment,
		"orphan only":        spawn,
		"unrelated tool":     strings.Replace(child, "spawn_agent", "read", 1),
		"other namespace":    strings.Replace(child, "collaboration", "other", 1),
		"missing context":    spawn + "," + assignment,
		"plain notification": spawn + "," + forkContext + "," + notification,
		"mismatched child":   strings.Replace(child, "/root/worker", "/root/other", 1),
		"invalid path":       strings.ReplaceAll(child, "/root", "/rootX"),
		"traversal":          strings.ReplaceAll(child, "worker", ".."),
		"unmatched text":     strings.Replace(child, "Synthetic task.", "Other task.", 1),
		"opaque":             strings.ReplaceAll(child, "Synthetic task.", "gAAAA"+strings.Repeat("x", 64)),
		"incorrect target":   strings.Replace(child, "Task name: /root/worker", "Task name: /root/other", 1),
		"incorrect sender":   strings.Replace(child, "Sender: /root", "Sender: /root/other", 1),
		"wrong header":       strings.Replace(child, "NEW_TASK", "OTHER", 1),
		"agent image":        strings.Replace(notification, "input_text", "input_image", 1),
		"hidden media":       strings.Replace(notification, "Worker finished.", pngFixture(t, 3), 1),
		"orphan output":      spawnOutput + "," + notification,
		"bad text":           strings.Replace(notification, `"Worker finished."`, `false`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			w := request(t, b, `{"model":"cc-1214-sol","input":[`+input+`]}`, "owner", "session", false, false)
			if w.Code != 400 {
				t.Fatalf("expected rejection, got %d", w.Code)
			}
		})
	}
}

func TestPrivateAgentRejectsInvalidFreshTask(t *testing.T) {
	fresh := strings.Join([]string{forkContext, forkContext, forkContext, environment, assignment}, ",")
	for name, input := range map[string]string{
		"forged environment": forkContext + "," + strings.Replace(notification, "Worker finished.", "<environment_context>test</environment_context>", 1) + "," + assignment,
		"wrapped opaque":     strings.Replace(fresh, "Synthetic task.", strings.Repeat("A", 32)+`\n`+strings.Repeat("A", 32), 1),
		"no developer":       environment + "," + assignment,
		"no environment":     forkContext + "," + assignment,
		"repeated user":      forkContext + "," + environment + "," + environment + "," + assignment,
		"prior tool":         spawn + "," + spawnOutput + "," + fresh,
		"unexpected user":    strings.Replace(fresh, "<environment_context>", "<other>", 1),
		"incorrect header":   strings.Replace(fresh, "Task name: /root/worker", "Task name: /root/another", 1),
		"incomplete header":  strings.Replace(fresh, `Sender: /root\n`, "", 1),
		"indirect recipient": strings.ReplaceAll(fresh, "/root/worker", "/root/other/worker"),
		"blank":              strings.Replace(fresh, "Synthetic task.", " ", 1),
		"nonprinting":        strings.Replace(fresh, "Synthetic task.", `hidden\u0000text`, 1),
		"opaque":             strings.Replace(fresh, "Synthetic task.", strings.Repeat("A", 64), 1),
		"inline media":       strings.Replace(fresh, "Synthetic task.", pngFixture(t, 3), 1),
	} {
		t.Run(name, func(t *testing.T) {
			b := fixture(t, func([]byte) string { t.Fatal("invalid fresh task reached provider"); return "" })
			if w := request(t, b, `{"model":"cc-1214-sol","input":[`+input+`]}`, "owner", "child", false, false); w.Code != 400 {
				t.Fatal("unexpected status", w.Code)
			}
		})
	}
}

func TestPrivateAgentFollowup(t *testing.T) {
	const assistant = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Completed."}]}`
	const read = `{"type":"function_call","name":"read","arguments":"{}","call_id":"call_read"}`
	const output = `{"type":"function_call_output","call_id":"call_read","output":"ok"}`
	const abort = `{"type":"function_call_output","call_id":"call_worker","output":"aborted"}`
	fresh := strings.Join([]string{forkContext, environment, assignment}, ",")
	inherited := strings.Join([]string{spawn, abort, forkContext, assignment}, ",")
	follow := strings.Replace(assignment, "Synthetic task.", "Additional task.", 1)
	nested := strings.ReplaceAll(spawn+","+forkContext+","+assignment, "/root", "/root/worker")
	wrap := func(input string) string { return `{"model":"cc-1214-sol","input":[` + input + `]}` }
	for _, tc := range []struct {
		name, input  string
		pairs, tasks int
	}{
		{"fresh", fresh + "," + assistant + "," + follow, 0, 1},
		{"inherited", inherited + "," + assistant + "," + follow, 1, 1},
		{"adjacent retry", inherited + "," + follow, 1, 1},
		{"repeated", fresh + "," + follow + "," + assistant + "," + follow, 0, 2},
		{"after ordinary result", fresh + "," + assistant + "," + read + "," + output + "," + follow, 1, 1},
		{"after inherited result", inherited + "," + assistant + "," + read + "," + output + "," + follow, 2, 1},
		{"tools", fresh + "," + read + "," + output + "," + assistant + "," + follow, 1, 1},
		{"nested", fresh + "," + nested + "," + assistant + "," + strings.ReplaceAll(follow, "/root", "/root/worker"), 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := fixture(t, func(body []byte) string {
				if strings.Contains(string(body), "encrypted_content") || strings.Contains(string(body), "internal-marker") {
					t.Fatal("agent envelope leaked")
				}
				var count, calls, outputs int
				for _, m := range gjson.GetBytes(body, "messages").Array() {
					if m.Get("role").String() == "user" && m.Get("content.1.text").String() == "Additional task." {
						count++
					}
					if m.Get("tool_calls.0.id").Exists() {
						calls++
					}
					if m.Get("tool_call_id").Exists() {
						outputs++
					}
				}
				if count != tc.tasks || calls != tc.pairs || outputs != tc.pairs {
					t.Fatal("task or tool pair lost")
				}
				return reply
			})
			if w := request(t, b, wrap(tc.input), "owner", "child", false, false); w.Code != 200 {
				t.Fatal("follow-up failed", w.Code)
			}
		})
	}
	prefix := fresh + "," + assistant + ","
	for name, input := range map[string]string{
		"no prior task":          assistant + "," + follow,
		"plain notice":           notification + "," + assistant + "," + follow,
		"other child":            prefix + strings.ReplaceAll(follow, "worker", "other"),
		"other sender":           prefix + strings.ReplaceAll(follow, "/root", "/root/other"),
		"missing sender":         prefix + strings.Replace(follow, `Sender: /root\n`, "", 1),
		"wrong task header":      prefix + strings.Replace(follow, "Task name: /root/worker", "Task name: /root/other", 1),
		"wrong envelope":         prefix + strings.Replace(follow, "/root/worker", "/root/other", 1),
		"new aborted dispatch":   prefix + spawn + "," + abort + "," + follow,
		"new completed dispatch": prefix + spawn + "," + spawnOutput + "," + follow,
		"unpaired result":        prefix + output + "," + follow,
		"wrong result ID":        prefix + read + "," + strings.Replace(output, "call_read", "other", 1) + "," + follow,
		"wrong result type":      prefix + read + "," + strings.Replace(output, "function_call_output", "custom_tool_call_output", 1) + "," + follow,
		"new dispatch mismatch":  fresh + "," + spawn + "," + abort + "," + forkContext + "," + follow,
		"nested stale parent":    fresh + "," + nested + "," + assistant + "," + follow,
		"unrelated tool":         fresh + "," + read + "," + assistant + "," + follow,
		"opaque":                 prefix + strings.Replace(follow, "Additional task.", strings.Repeat("A", 64), 1),
		"nonprinting":            prefix + strings.Replace(follow, "Additional task.", `test\u0000hidden`, 1),
		"media":                  prefix + strings.Replace(follow, "Additional task.", pngFixture(t, 3), 1),
	} {
		t.Run(name, func(t *testing.T) {
			b := fixture(t, func([]byte) string { t.Fatal("invalid follow-up reached provider"); return "" })
			if w := request(t, b, wrap(input), "owner", "child", false, false); w.Code != 400 {
				t.Fatal("unexpected status", w.Code)
			}
		})
	}
}

func TestPrivateAgentDynamicNamespace(t *testing.T) {
	const raw = `{"model":"cc-1214-sol","input":[{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","description":"private-schema","parameters":{"type":"object"}}]}]},{"role":"user","content":"private-message"}]}`
	const toolsResponse = `{"id":"resp0","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"collaboration__spawn_agent","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`
	root, err := decodeRoot([]byte(raw), Alias)
	if err != nil {
		t.Fatal(err)
	}
	source, _ := json.Marshal(responseSource(root))
	if strings.Contains(string(source), "private-") {
		t.Fatal("private context in dynamic tool metadata")
	}
	check := func(item gjson.Result) {
		t.Helper()
		if item.Get("name").String() != "spawn_agent" || item.Get("namespace").String() != "collaboration" || item.Get("call_id").String() != "call_1" {
			t.Fatal("namespace or call ID lost")
		}
	}
	for _, stream := range []bool{false, true} {
		b := fixture(t, func(body []byte) string {
			if gjson.GetBytes(body, "tools.0.function.name").String() != "collaboration__spawn_agent" {
				t.Fatal("tool not advertised")
			}
			if stream {
				return `data: {"id":"s","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"collaboration__spawn_agent","arguments":"{}"}}]},"finish_reason":null}]}
data: {"id":"s","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}
data: [DONE]

`
			}
			return toolsResponse
		})
		payload := raw
		if stream {
			payload = raw[:len(raw)-1] + `,"stream":true}`
		}
		w := request(t, b, payload, "owner", "session", false, false)
		if w.Code != 200 || strings.Contains(w.Body.String(), "private-") {
			t.Fatal("response failure or private data leak")
		}
		if !stream {
			check(gjson.Get(w.Body.String(), "output.0"))
			continue
		}
		checked := 0
		for _, line := range strings.Split(w.Body.String(), "\n") {
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			event := gjson.Parse(data)
			switch event.Get("type").String() {
			case "response.output_item.added", "response.output_item.done":
				check(event.Get("item"))
				checked++
			case "response.completed":
				check(event.Get("response.output.0"))
				checked++
			}
		}
		if checked != 3 {
			t.Fatal("incomplete namespace replay", checked)
		}
	}
}
