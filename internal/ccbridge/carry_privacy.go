package ccbridge

import (
	"io"
	"strings"

	"github.com/tidwall/gjson"
)

// The history selection window begins after the previous summary. Privacy
// screening also needs earlier user messages still present in Desktop's input.
// Keep the matcher request-local; an echo rejects the whole call/result group.
func omitPromptEchoes(ms []gjson.Result, groups []historyGroup) []historyGroup {
	if len(groups) == 0 {
		return nil
	}
	var rules []string
	total := 0
	add := func(text string) {
		text, _, _ = strings.Cut(text, "\n[Historical user reference: ")
		if text = strings.TrimSpace(text); text != "" {
			total += len(text)
			rules = append(rules, text, "")
		}
	}
	for _, m := range ms {
		if m.Get("role").String() != "user" {
			continue
		}
		c := m.Get("content")
		if c.IsArray() {
			for _, part := range c.Array() {
				add(part.Get("text").String())
			}
		} else {
			add(c.String())
		}
		if len(rules) > 8192 || total > 2*historyBytes {
			return nil
		}
	}
	if len(rules) == 0 {
		return groups
	}
	matcher := strings.NewReplacer(rules...)
	kept := make([]historyGroup, 0, len(groups))
	for _, g := range groups {
		if !echoInBatch(matcher, g.raw) {
			kept = append(kept, g)
		}
	}
	return kept
}

func echoInBatch(matcher *strings.Replacer, raw string) bool {
	for _, m := range gjson.Parse("[" + raw + "]").Array() {
		if echoInValue(matcher, m.Get("content"), 0) {
			return true
		}
		for _, call := range m.Get("tool_calls").Array() {
			if echoInValue(matcher, call.Get("function.arguments"), 0) {
				return true
			}
		}
	}
	return false
}

// Decode string-valued JSON arguments too, including escaped Unicode.
// Limit recursion and conservatively drop over-nested batches.
func echoInValue(matcher *strings.Replacer, v gjson.Result, depth int) bool {
	if depth > 12 {
		return true
	}
	if v.Type == gjson.String {
		text := v.Str
		if n, _ := matcher.WriteString(io.Discard, text); n != len(text) {
			return true
		}
		if !strings.Contains(text, "\\") || !gjson.Valid(text) {
			return false
		}
		return echoInValue(matcher, gjson.Parse(text), depth+1)
	}
	if !v.IsObject() && !v.IsArray() {
		return false
	}
	match := false
	v.ForEach(func(key, item gjson.Result) bool {
		match = echoInValue(matcher, key, depth+1) || echoInValue(matcher, item, depth+1)
		return !match
	})
	return match
}
