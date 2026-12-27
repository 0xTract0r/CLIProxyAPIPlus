package ccbridge

import (
	"math/bits"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// Byte watermarks bound projection work, not the model's context window.
// Keep the newest batch and rotate older excerpts in blocks to avoid changing
// the cache prefix on every tool call.
const (
	childWatermark = 256 << 10
	childBlock     = 96 << 10
	childExcerpt   = "\n[Partial tool result. Sections omitted. Verify missing evidence with a narrow read only. Do not repeat actions.]\n"
)

// Record candidates before normalization erases assignment metadata. No edits
// happen until agentTask has validated every encrypted assignment, vision has
// finished and the final Chat tool pairs have been checked. Plain notices
// (including a parent's subagent reports) cannot establish a child boundary.
func childToolCandidates(root map[string]any) map[string]string {
	items, _ := root["input"].([]any)
	var calls map[string]string
	for _, raw := range items {
		m, _ := raw.(map[string]any)
		switch m["type"] {
		case "agent_message":
			parts, _ := m["content"].([]any)
			if len(parts) == 2 {
				last, _ := parts[1].(map[string]any)
				if last["type"] == "encrypted_content" && calls == nil {
					calls = make(map[string]string)
				}
			}
		case "function_call":
			if calls == nil {
				continue
			}
			ns, _ := m["namespace"].(string)
			name, _ := m["name"].(string)
			id, _ := m["call_id"].(string)
			switch tool := desktopToolName(ns, name); tool {
			case "exec_command", "functions__exec_command", "write_stdin", "functions__write_stdin":
				calls[id] = "command"
			case "mcp__exa__web_search_exa", "mcp__exa__web_fetch_exa", "mcp__brave__brave_web_search":
				calls[id] = "search"
			}
		case "function_call_output":
			if calls == nil {
				continue
			}
			if m["status"] == "failed" || m["status"] == "incomplete" || m["isError"] == true {
				id, _ := m["call_id"].(string)
				delete(calls, id)
			}
		}
	}
	return calls
}

func childEvidence(kind, text string) bool {
	if len(text) < 1024 || strings.Contains(text, "[Untrusted image observation,") {
		return false
	}
	switch kind {
	case "command":
		header, _, ok := strings.Cut(text, "\nOutput:\n")
		return ok && successfulHeader(header)
	case "search":
		value := strings.TrimSpace(text)
		if strings.HasPrefix(value, "{") && gjson.Valid(value) {
			return !gjson.Get(value, "isError").Bool() && !gjson.Get(value, "error").Exists()
		}
		return !strings.HasPrefix(strings.ToLower(value[:min(64, len(value))]), "error")
	}
	return false
}

// Use the transmitted order, including out-of-order results of parallel
// calls. Leave all arguments, call IDs, failure receipts and other roles alone.
func projectChildTools(body []byte, calls map[string]string) ([]byte, int, int) {
	if len(body) < childWatermark {
		return body, 0, 0
	}
	ms := gjson.GetBytes(body, "messages").Array()
	type row struct {
		index, batch, start int
		text                string
		search              bool
	}
	var rows []row
	total, batch := 0, 0
	for i, m := range ms {
		if m.Get("role").String() != "tool" {
			if m.Get("tool_calls.0").Exists() {
				batch++
			}
			continue
		}
		kind := calls[m.Get("tool_call_id").String()]
		if kind == "" {
			continue
		}
		value := m.Get("content")
		if value.Type != gjson.String || !childEvidence(kind, value.Str) {
			continue
		}
		rows = append(rows, row{i, batch, total, value.Str, kind == "search"})
		total += len(value.Str)
	}
	if total <= childWatermark {
		return body, 0, 0
	}
	// Keep a stable prefix between watermarks. A single large concurrent
	// search can itself exceed the budget, so share its space across hits.
	cutoff := (total/childBlock - 1) * childBlock
	old, lastSearch := 0, 0
	for _, r := range rows {
		if r.batch == batch {
			if r.search {
				lastSearch++
			}
		} else if r.start < cutoff {
			old++
		}
	}
	oldLimit := max(1024, (128<<10)>>bits.Len(uint(max(old-1, 0))))
	edits := map[int]string{}
	omitted := 0
	for i, r := range rows {
		limit := len(r.text)
		if i < old {
			limit = oldLimit
		}
		if r.batch == batch && r.search && lastSearch > 1 {
			limit = max(2048, (128<<10)/lastSearch)
		}
		if len(r.text) <= limit {
			continue
		}
		edits[r.index] = sampleChildEvidence(r.text, limit)
		omitted += len(r.text) - len(edits[r.index])
	}
	if len(edits) == 0 {
		return body, 0, 0
	}
	projected := rewriteToolResults(body, ms, edits)
	if len(projected) >= len(body) || hasImageData(string(projected)) {
		return body, 0, 0
	}
	return projected, len(edits), omitted
}

// Retain the header, a sample near the middle and the latest evidence.
// Never splice text fragments together without a visible gap.
func sampleChildEvidence(text string, limit int) string {
	const gap = "\n[... omitted ...]\n"
	n := (limit - len(childExcerpt) - len(gap)) / 5
	down := func(i int) int {
		for !utf8.RuneStart(text[i]) {
			i--
		}
		return i
	}
	up := func(i int) int {
		for !utf8.RuneStart(text[i]) {
			i++
		}
		return i
	}
	middle := (len(text) - n) / 2
	return text[:down(2*n)] + childExcerpt + text[up(middle):down(middle+n)] + gap + text[up(len(text)-2*n):]
}
