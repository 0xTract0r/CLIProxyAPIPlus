package ccbridge

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Codex forks before the parent's spawn result is appended. Only remove
// that inherited call, never a completed pair or an unrelated pending tool.
func normalizeAgentReplay(items []any) ([]any, error) {
	paired := make(map[string]bool)
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item["type"] == "function_call_output" || item["type"] == "custom_tool_call_output" {
			id, _ := item["call_id"].(string)
			paired[id] = true
		}
	}
	replay := items[:0]
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item["type"] != "agent_message" {
			replay = append(replay, raw)
			continue
		}
		author, _ := item["author"].(string)
		recipient, _ := item["recipient"].(string)
		content, _ := item["content"].([]any)
		if strings.TrimSpace(author) == "" || strings.TrimSpace(recipient) == "" || len(content) == 0 {
			return nil, errFormat
		}
		for i, part := range content {
			block, _ := part.(map[string]any)
			text, _ := block["text"].(string)
			switch block["type"] {
			case "input_text":
				if strings.TrimSpace(text) == "" {
					return nil, errFormat
				}
			case "encrypted_content":
				if i != 1 || len(content) != 2 {
					return nil, errFormat
				}
				header := content[0].(map[string]any)["text"].(string)
				echo, _ := block["encrypted_content"].(string)
				n, task, err := inheritedSpawn(replay, author, recipient, header, echo)
				if err != nil {
					return nil, err
				}
				call := replay[n].(map[string]any)
				if !paired[call["call_id"].(string)] {
					replay = append(replay[:n], replay[n+1:]...)
				}
				text = task
			default:
				return nil, errFormat
			}
			content[i] = map[string]any{"type": "input_text", "text": text}
		}
		replay = append(replay, map[string]any{"type": "message", "role": "user", "content": content})
	}
	return replay, nil
}

// A NEW_TASK message can echo the visible spawn argument in a field
// labelled encrypted_content. Never decode or forward that field itself.
var (
	agentPath  = regexp.MustCompile(`^/root(?:/[A-Za-z0-9_-]+)*$`)
	opaqueTask = regexp.MustCompile(`^(?:gAAAA|-----BEGIN |[A-Za-z0-9_+./=-]{48,}$)`)
)

func inheritedSpawn(replay []any, author, recipient, header, echo string) (int, string, error) {
	child, ok := strings.CutPrefix(recipient, author+"/")
	if !ok || !agentPath.MatchString(author) || !agentPath.MatchString(recipient) || strings.Contains(child, "/") ||
		!strings.HasPrefix(header, "Message Type: NEW_TASK\n") || !strings.HasSuffix(strings.TrimSpace(header), "Payload:") ||
		strings.TrimSpace(echo) == "" || opaqueTask.MatchString(strings.TrimSpace(echo)) {
		return 0, "", errFormat
	}
	for _, line := range strings.Split(header, "\n") {
		if name, ok := strings.CutPrefix(line, "Task name:"); ok && strings.TrimSpace(name) != recipient {
			return 0, "", errFormat
		}
		if sender, ok := strings.CutPrefix(line, "Sender:"); ok && strings.TrimSpace(sender) != author {
			return 0, "", errFormat
		}
	}
	n := len(replay) - 1
	for n >= 0 {
		item, _ := replay[n].(map[string]any)
		if item["role"] != "developer" || (item["type"] != nil && item["type"] != "" && item["type"] != "message") {
			break
		}
		n--
	}
	if n < 0 || n == len(replay)-1 {
		return 0, "", errFormat
	}
	// Desktop may close the inherited spawn with an "aborted" placeholder
	// before sending the child request. Keep this exact pair in the replay.
	if result, _ := replay[n].(map[string]any); result["type"] == "function_call_output" {
		if n == 0 || result["output"] != "aborted" {
			return 0, "", errFormat
		}
		id, _ := result["call_id"].(string)
		spawn, _ := replay[n-1].(map[string]any)
		if id == "" || spawn["call_id"] != id {
			return 0, "", errFormat
		}
		n--
	}
	call, _ := replay[n].(map[string]any)
	id, _ := call["call_id"].(string)
	args, _ := call["arguments"].(string)
	var task struct {
		Name    string `json:"task_name"`
		Message string `json:"message"`
	}
	if call["type"] != "function_call" || call["name"] != "spawn_agent" || call["namespace"] != "collaboration" ||
		strings.TrimSpace(id) == "" || json.Unmarshal([]byte(args), &task) != nil || task.Name != child || task.Message != echo {
		return 0, "", errFormat
	}
	return n, task.Message, nil
}

// Reverse translation needs dynamic namespace membership, never the
// originating messages, schema, description, or tool arguments.
func responseSource(root map[string]any) map[string]any {
	source := map[string]any{"model": root["model"], "tools": root["tools"]}
	items, _ := root["input"].([]any)
	var extra []any
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item["type"] != "additional_tools" {
			continue
		}
		tools, _ := item["tools"].([]any)
		for _, rawTool := range tools {
			tool, _ := rawTool.(map[string]any)
			name, _ := tool["name"].(string)
			if tool["type"] != "namespace" || name == "" {
				continue
			}
			members, _ := tool["tools"].([]any)
			var functions []any
			for _, rawMember := range members {
				member, _ := rawMember.(map[string]any)
				if member["type"] != "function" {
					continue
				}
				fn, _ := member["name"].(string)
				if fn == "" {
					nested, _ := member["function"].(map[string]any)
					fn, _ = nested["name"].(string)
				}
				if fn != "" {
					functions = append(functions, map[string]any{"type": "function", "name": fn})
				}
			}
			if len(functions) > 0 {
				extra = append(extra, map[string]any{"type": "namespace", "name": name, "tools": functions})
			}
		}
	}
	if len(extra) > 0 {
		source["input"] = []any{map[string]any{"type": "additional_tools", "tools": extra}}
	}
	return source
}
