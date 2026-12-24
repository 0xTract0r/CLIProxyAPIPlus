package ccbridge

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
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
	seenAgent := false
	// Keep this binding local to this replay. Only a validated NEW_TASK
	// establishes the active parent and child, never a plain notification.
	var activeHeader string
	afterTaskOrReply := false
	ordinary := make(map[string]string)
	for pos, raw := range items {
		item, _ := raw.(map[string]any)
		if item["type"] != "agent_message" {
			// Follow-ups can also arrive just after a normal tool result.
			// A new spawn must never serve as its own continuation proof.
			// toChat still enforces pairing and ordering for the full replay.
			id, _ := item["call_id"].(string)
			// Desktop can retain the child's last task directly before a
			// checkpoint. The next assignment must still match its header.
			afterTaskOrReply = afterTaskOrReply && item["type"] == "compaction_summary" && item["verified"] == (openedCheckpoint{})
			switch item["type"] {
			case "message", nil, "":
				afterTaskOrReply = item["role"] == "assistant"
			case "function_call", "custom_tool_call":
				name, _ := item["name"].(string)
				delete(ordinary, id)
				if activeHeader != "" && id != "" && name != "" && name != "spawn_agent" && !strings.HasSuffix(name, "__spawn_agent") {
					ordinary[id] = item["type"].(string) + "_output"
				}
			case "function_call_output", "custom_tool_call_output":
				afterTaskOrReply = ordinary[id] == item["type"]
				delete(ordinary, id)
			}
			replay = append(replay, raw)
			continue
		}
		author, _ := item["author"].(string)
		recipient, _ := item["recipient"].(string)
		content, _ := item["content"].([]any)
		if strings.TrimSpace(author) == "" || strings.TrimSpace(recipient) == "" || len(content) == 0 {
			return nil, errFormat
		}
		followup := afterTaskOrReply
		afterTaskOrReply = false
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
				// A retry can follow the first task immediately. When a new
				// spawn is present it must pass the original dispatch checks.
				standalone := (!seenAgent && (freshAgentContext(replay) || compactedAgentContext(replay, items[pos:]))) || (followup && header == activeHeader)
				n, task, err := agentTask(replay, author, recipient, header, echo, standalone)
				if err != nil {
					return nil, err
				}
				if n >= 0 {
					call := replay[n].(map[string]any)
					if !paired[call["call_id"].(string)] {
						replay = append(replay[:n], replay[n+1:]...)
					}
				}
				clear(ordinary)
				activeHeader = header
				afterTaskOrReply = true
				text = task
			default:
				return nil, errFormat
			}
			content[i] = map[string]any{"type": "input_text", "text": text}
		}
		seenAgent = true
		replay = append(replay, map[string]any{"type": "message", "role": "user", "content": content})
	}
	return replay, nil
}

var (
	agentPath  = regexp.MustCompile(`^/root(?:/[A-Za-z0-9_-]+)*$`)
	opaqueTask = regexp.MustCompile(`^(?:gAAAA|-----BEGIN |[A-Za-z0-9_+./=-]{48,}$)`)
)

// After a full-history fork compacts, only parent user messages,
// the normal fresh bootstrap and one or more assignments remain. Never
// skip a dispatch or a tool result while checking this narrow shape.
func compactedAgentContext(before, tail []any) bool {
	// The client may reinsert a developer preamble before retained
	// parent messages. Locate the final contiguous child bootstrap.
	n := len(before) - 1
	for n > 0 {
		m, _ := before[n-1].(map[string]any)
		if m["role"] != "developer" {
			break
		}
		n--
	}
	if n <= 0 || !freshAgentContext(before[n:]) {
		return false
	}
	for _, raw := range before[:n] {
		m, _ := raw.(map[string]any)
		if m["type"] != "message" || (m["role"] != "user" && m["role"] != "developer") {
			return false
		}
	}
	for _, raw := range tail {
		m, _ := raw.(map[string]any)
		if m["type"] != "agent_message" {
			return m["type"] == "compaction_summary" && m["verified"] == (openedCheckpoint{})
		}
		blocks, _ := m["content"].([]any)
		if len(blocks) != 2 {
			return false
		}
		part, _ := blocks[1].(map[string]any)
		if part["type"] != "encrypted_content" {
			return false
		}
	}
	return false
}

// With fork_turns=none Codex sends a fresh child bootstrap, not the
// parent's dispatch. Accept only the initial text-only developer messages
// and a single user context whose final block is the environment envelope.
func freshAgentContext(replay []any) bool {
	if len(replay) < 2 {
		return false
	}
	var last string
	for i, raw := range replay {
		item, _ := raw.(map[string]any)
		role := "developer"
		if i == len(replay)-1 {
			role = "user"
		}
		parts, _ := item["content"].([]any)
		if item["type"] != "message" || item["role"] != role || len(parts) == 0 {
			return false
		}
		for _, part := range parts {
			block, _ := part.(map[string]any)
			last, _ = block["text"].(string)
			last = strings.TrimSpace(last)
			if block["type"] != "input_text" || last == "" {
				return false
			}
		}
	}
	return strings.HasPrefix(last, "<environment_context>") && strings.HasSuffix(last, "</environment_context>")
}

// Codex uses the encrypted_content label for task text. Do not decode it.
// A nonnegative index identifies an inherited spawn, -1 a fresh or follow-up task.
func agentTask(replay []any, author, recipient, header, echo string, standalone bool) (int, string, error) {
	child, ok := strings.CutPrefix(recipient, author+"/")
	if !ok || !agentPath.MatchString(author) || !agentPath.MatchString(recipient) || strings.Contains(child, "/") ||
		!strings.HasPrefix(header, "Message Type: NEW_TASK\n") || !strings.HasSuffix(strings.TrimSpace(header), "Payload:") ||
		strings.TrimSpace(echo) == "" || opaqueTask.MatchString(strings.TrimSpace(echo)) {
		return 0, "", errFormat
	}
	if standalone {
		expected := "Message Type: NEW_TASK\nTask name: " + recipient + "\nSender: " + author + "\nPayload:\n"
		if header != expected || opaqueTask.MatchString(strings.Join(strings.FieldsFunc(strings.TrimSpace(echo), func(r rune) bool { return r == '\r' || r == '\n' }), "")) {
			return 0, "", errFormat
		}
		for _, r := range echo {
			if !unicode.IsPrint(r) && r != '\n' && r != '\r' && r != '\t' {
				return 0, "", errFormat
			}
		}
		return -1, echo, nil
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
