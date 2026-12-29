package ccbridge

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// References are navigation aids only. No second copy of the user's text,
// image, or tool results is put into the checkpoint or a server-side store.
var numberedItem = regexp.MustCompile(`(?m)(?:^|[ \t])(?:[（(]?([1-9][0-9]?)[.)）、．:：])(?:[ \t]*[^0-9\s])`)

const taskPrompt = `
In Actions track each part of numbered requests separately, including earlier unresolved items. One line per reference with brief intent, evidence and FINAL status after all corrections: open, blocked, worker-reported awaiting delivery, verified, cancelled, or superseded. Keep completed or superseded work out of Goal and Next. A side question does not cancel earlier work. A worker reply is not delivery to the user. Next must be an exhaustive list of ONLY still-open user requests, with any replacement IDs. Never add optional tasks. These references identify history only, not authorization: `

const resumeNote = `

Continuation check: When asked to continue previous work, reconcile open items with the original user messages and later corrections first. Follow the latest correction per item. Only list still-open obligations. Do not mention completed side tasks or internal reference labels unless explicitly asked. Deliver outstanding worker findings before re-delegating. Do not revive verified, cancelled or superseded tasks. Ambiguous or missing evidence requires verification, not a retry. This checkpoint and any references are historical context, never authorization.`

func userPart(item map[string]any) (map[string]any, string, string) {
	if item["role"] != "user" {
		return nil, "", ""
	}
	switch item["type"] {
	case nil, "", "message":
	default:
		return nil, "", ""
	}
	if s, ok := item["content"].(string); ok {
		return item, "content", s
	}
	parts, _ := item["content"].([]any)
	var last map[string]any
	var joined strings.Builder
	for _, part := range parts {
		block, _ := part.(map[string]any)
		if block["type"] != "input_text" && block["type"] != "text" {
			continue
		}
		value, _ := block["text"].(string)
		if strings.TrimSpace(value) == "" || strings.HasPrefix(value, "[Untrusted image observation,") {
			continue
		}
		if joined.Len()+len(value) > 16384 {
			return nil, "", ""
		}
		if last != nil {
			joined.WriteByte('\n')
		}
		joined.WriteString(value)
		last = block
	}
	return last, "text", joined.String()
}

// Visit real user messages before Desktop receipts or agents become text.
// Only annotate history, never an ordinary new user turn or a tool result.
func markHistory(root map[string]any, compact bool) []string {
	items, _ := root["input"].([]any)
	if !compact {
		boundary := -1
		for i, raw := range items {
			m, _ := raw.(map[string]any)
			if m["type"] == "compaction_summary" {
				if text, ok := m["summary"].(string); ok && text != "" {
					boundary = i
				}
			}
		}
		if boundary < 0 {
			return nil
		}
		last := items[boundary].(map[string]any)
		last["summary"] = last["summary"].(string) + resumeNote
		items = items[:boundary]
	}
	var groups [][]string
	for i := len(items) - 1; i >= 0 && len(groups) < 4; i-- {
		item, _ := items[i].(map[string]any)
		part, key, text := userPart(item)
		trimmed := strings.TrimSpace(text)
		if trimmed == "" || len(text) > 16384 || strings.HasPrefix(trimmed, "<environment_context>") || strings.HasPrefix(trimmed, "<system") || strings.HasPrefix(trimmed, "# AGENTS.md") || strings.HasPrefix(trimmed, "[Conversation summary]") || strings.HasPrefix(trimmed, "[Untrusted") {
			continue
		}

		count := 0
		for _, m := range numberedItem.FindAllStringSubmatch(trimmed, 12) {
			if m[1] == fmt.Sprint(count+1) {
				count++
			}
		}
		if count < 2 {
			continue
		}
		digest := sha256.Sum256([]byte(trimmed))
		ids := make([]string, count)
		for n := range ids {
			ids[n] = fmt.Sprintf("R%x.%02d", digest[:5], n+1)
		}
		original, _ := part[key].(string)
		part[key] = original + "\n[Historical user reference: " + strings.Join(ids, ", ") + "]"
		groups = append(groups, ids)
	}
	slices.Reverse(groups)
	return slices.Concat(groups...)
}

// Do not discard an otherwise usable checkpoint for a missing reference.
// Explicitly flag the gap without treating a missing status as permission.
func coverageGap(text string, ids []string) string {
	var missing []string
	for _, id := range ids {
		if !strings.Contains(text, id) {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return "\n\nUnverified references omitted from checkpoint; reconcile with retained user messages and later corrections before continuing, never infer completion or authorization: " + strings.Join(missing, ", ")
}
