package ccbridge

// On a second or later child assignment Desktop can retain earlier tasks
// before the fresh environment. Only repair that exact signed replay shape.
// Leave every task in chronological order and pass it through agentTask as
// usual. Do not move tools, notifications, ordinary turns, or checkpoints.
func restoreChildBootstrap(root map[string]any) {
	items, _ := root["input"].([]any)
	item := func(i int) map[string]any {
		if i >= len(items) {
			return nil
		}
		m, _ := items[i].(map[string]any)
		return m
	}
	developer := func(i int) bool { m := item(i); return m["type"] == "message" && m["role"] == "developer" }
	var header string
	assignmentAt := func(i int) bool {
		m := item(i)
		parts, _ := m["content"].([]any)
		if m["type"] != "agent_message" || len(parts) != 2 {
			return false
		}
		a, _ := parts[0].(map[string]any)
		b, _ := parts[1].(map[string]any)
		h, _ := a["text"].(string)
		if a["type"] != "input_text" || b["type"] != "encrypted_content" || h == "" {
			return false
		}
		if header == "" {
			header = h
		}
		return header == h
	}
	start := 0
	for developer(start) {
		start++
	}
	if start == 0 || !assignmentAt(start) {
		return
	}
	end := start + 1
	for assignmentAt(end) {
		end++
	}
	env := end
	for developer(env) {
		env++
	}
	if env == end || env >= len(items) || !freshAgentContext(items[end:env+1]) || !assignmentAt(env+1) {
		return
	}
	stop := env + 2
	for assignmentAt(stop) {
		stop++
	}
	checkpoint := item(stop)
	if checkpoint["type"] != "compaction_summary" || checkpoint["verified"] != (openedCheckpoint{}) {
		return
	}
	for i := stop + 1; i < len(items); i++ {
		if item(i)["type"] == "compaction_summary" {
			return
		}
	}
	early := append([]any(nil), items[start:end]...)
	n := copy(items[start:], items[end:env+1])
	copy(items[start+n:], early)
}
