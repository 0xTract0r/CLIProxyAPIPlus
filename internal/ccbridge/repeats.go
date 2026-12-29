package ccbridge

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const repeatNote = "[Repeated output omitted. This command returned exactly the same output as the preceding run.]"

// Fold only the middle of a consecutive run of identical completed commands.
// Keep the first and newest result verbatim, and keep every call and receipt.
// Operate on the final projection so a cache miss cannot orphan a reference.
func foldRepeatedResults(body []byte, compact bool) []byte {
	if len(body) < 3*2048 {
		return body
	}
	ms := gjson.GetBytes(body, "messages").Array()
	// Do not keep rewriting the growing prefix on ordinary tool turns.
	limit := len(ms)
	if !compact {
		limit = historyBoundary(ms)
		if limit < 6 {
			return body
		}
	}
	var lastCommand, lastOutput, lastHeader string
	var edits map[int]string
	run, lastIndex := 0, -1
	for i := 1; i < limit; i++ {
		m := ms[i]
		if m.Get("role").String() != "tool" {
			continue
		}
		fn := ms[i-1].Get("tool_calls").Array()
		if len(fn) != 1 || ms[i-1].Get("role").String() != "assistant" || fn[0].Get("id").String() != m.Get("tool_call_id").String() {
			run = 0
			continue
		}
		name := fn[0].Get("function.name").String()
		args := fn[0].Get("function.arguments").String()
		value := m.Get("content")
		if (name != "exec_command" && name != "functions__exec_command") || args == "" || value.Type != gjson.String || len(value.Str) < 2048 {
			run = 0
			continue
		}
		header, output, ok := strings.Cut(value.Str, "\nOutput:\n")
		if !ok || len(output) < 2048 || !successfulHeader(header) {
			run = 0
			continue
		}
		cmd := name + "\x00" + args
		if run == 0 || i != lastIndex+2 || cmd != lastCommand || output != lastOutput {
			run = 1
		} else {
			run++
			if run >= 3 {
				if edits == nil {
					edits = make(map[int]string)
				}
				edits[i-2] = lastHeader + "\nOutput:\n" + repeatNote
			}
		}
		lastCommand, lastOutput, lastHeader = cmd, output, header
		lastIndex = i
	}
	if len(edits) == 0 {
		return body
	}
	return rewriteToolResults(body, ms, edits)
}

func rewriteToolResults(body []byte, ms []gjson.Result, edits map[int]string) []byte {
	var result strings.Builder
	result.WriteByte('[')
	for i, m := range ms {
		if i > 0 {
			result.WriteByte(',')
		}
		raw := m.Raw
		if replacement, ok := edits[i]; ok {
			var err error
			raw, err = sjson.Set(raw, "content", replacement)
			if err != nil {
				return body
			}
		}
		result.WriteString(raw)
	}
	result.WriteByte(']')
	folded, err := sjson.SetRawBytes(body, "messages", []byte(result.String()))
	if err != nil || validateChat(folded) != nil {
		return body
	}
	return folded
}

func successfulHeader(header string) bool {
	if len(header) > 256 {
		return false
	}
	lines := strings.Split(header, "\n")
	if len(lines) > 0 && strings.HasPrefix(lines[0], "Chunk ID: ") {
		lines = lines[1:]
	}
	if len(lines) > 0 && strings.HasPrefix(lines[0], "Wall time: ") {
		lines = lines[1:]
	}
	if len(lines) == 2 && strings.HasPrefix(lines[1], "Original token count: ") {
		lines = lines[:1]
	}
	return len(lines) == 1 && lines[0] == "Process exited with code 0"
}
