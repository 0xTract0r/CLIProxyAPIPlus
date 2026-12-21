package ccbridge

import (
	"bytes"
	"errors"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var (
	errRetryReply   = errors.New("malformed assistant output before delivery")
	errInvalidReply = errors.New("invalid model output; verify previous steps before continuing")
)

const omittedReply = "[Malformed assistant text omitted. It is not an execution receipt. Verify previous results before repeating any action.]"
const correction = "The previous generation used invalid output formatting and was withheld. Answer the original request using the available evidence. Do not repeat completed actions. Use only structured tool_calls for any permitted tool use. Never put private reasoning or tool markup in visible text. For a requested code or patch example, use a fenced code block."

// Inspect only assistant prose. Never reinterpret prose as an operation.
// Keep partial delimiters across deltas, but release ordinary text promptly.
type replyScan struct {
	visible, invalid bool
	pending          string
	inLine, escaped  bool
	fence            byte
	width, inline    int
}

// Match only protocol delimiters, never the text of tool arguments.
// Return early on partial matches so the caller can hold the affected frames.
func (s *replyScan) match(whole, candidate string, markers ...string) bool {
	for _, marker := range markers {
		n := min(len(candidate), len(marker))
		if !strings.EqualFold(candidate[:n], marker[:n]) {
			continue
		}
		if n == len(marker) || len(whole) > 256 {
			s.invalid = true
		} else {
			s.pending = whole
		}
		return true
	}
	return false
}

func (s *replyScan) feed(text string) {
	if text == "" || s.invalid {
		return
	}
	text = s.pending + text
	s.pending = ""
	for len(text) > 0 {
		if !s.inLine {
			text = strings.TrimLeft(text, " \t\r\ufeff")
			if text == "" {
				return
			}
		}
		c := text[0]
		if c == '\n' {
			s.inLine, s.escaped, s.inline = false, false, 0
			text = text[1:]
			continue
		}
		if !s.escaped && (c == '`' || (!s.inLine && c == '~')) {
			n := 1
			for n < len(text) && text[n] == c {
				n++
			}
			if n == len(text) && n < 256 {
				s.pending = text
				return
			}
			switch {
			case s.fence != 0:
				if !s.inLine && c == s.fence && n >= s.width {
					s.fence = 0
				}
			case !s.inLine && n >= 3:
				s.fence = c
				s.width = n
			case c == '`' && s.inline == 0:
				s.inline = n
			case c == '`' && s.inline == n:
				s.inline = 0
			}
			s.inLine, s.visible = true, true
			text = text[n:]
			continue
		}
		if s.fence == 0 && s.inline == 0 {
			if !s.inLine && (c == '@' || c == '*' || c == '<') {
				if text == "@" {
					s.pending = text
					return
				}
				candidate := text
				if strings.HasPrefix(text, "@@") {
					candidate = strings.TrimLeft(text[2:], " \t\r\n")
				}
				if s.match(text, candidate, "<analysis>", "<think>", "*** begin patch") {
					return
				}
			}
			if c == '<' && s.match(text, text, "<｜DSML｜", "</｜DSML｜", "<|DSML|", "</|DSML|") {
				return
			}
		}
		s.escaped = c == '\\' && !s.escaped
		s.inLine, s.visible = true, true
		text = text[1:]
	}
}

func (s *replyScan) finish() {
	partial := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(s.pending, "@@")))
	if strings.HasPrefix(partial, "<analysis") || strings.HasPrefix(partial, "<think") || strings.HasPrefix(partial, "*** begin pat") || strings.Contains(partial, "dsml") {
		s.invalid = true
	}
}

func omitMalformedHistory(root map[string]any) {
	input, _ := root["input"].([]any)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["role"] != "assistant" {
			continue
		}
		switch item["type"] {
		case nil, "", "message":
		default:
			continue
		}
		var s replyScan
		switch content := item["content"].(type) {
		case string:
			s.feed(content)
		case []any:
			for _, rawPart := range content {
				p, _ := rawPart.(map[string]any)
				if text, ok := p["text"].(string); ok {
					s.feed(text)
				}
			}
		}
		s.finish()
		if s.invalid {
			item["content"] = omittedReply
			delete(item, "reasoning_content")
		}
	}
}

func correctedRequest(body []byte) ([]byte, error) {
	ms := gjson.GetBytes(body, "messages")
	first := ms.Get("0")
	if first.Get("role").String() == "system" && first.Get("content").Type == gjson.String {
		return sjson.SetBytes(body, "messages.0.content", first.Get("content").String()+"\n\n"+correction)
	}
	if !ms.IsArray() || !first.Exists() {
		return nil, errInvalidReply
	}
	prefix, err := sjson.Set(`{"role":"system"}`, "content", correction)
	if err != nil {
		return nil, err
	}
	return sjson.SetRawBytes(body, "messages", []byte("["+prefix+","+ms.Raw[1:]))
}

// Don't retry mixed replies, terminal failures, or tool-only deltas.
type replyGuard struct {
	scan       replyScan
	tool, stop bool
	held       [][]byte
	size       int
}

func (g *replyGuard) observe(data []byte, field string) {
	choices := gjson.GetBytes(data, "choices").Array()
	if len(choices) > 1 {
		g.scan.invalid = true
		g.tool = true
		return
	}
	if len(choices) == 0 {
		return
	}
	choice := choices[0]
	msg := choice.Get(field)
	if msg.Get("tool_calls.#").Int() > 0 || msg.Get("function_call").IsObject() || choice.Get("finish_reason").String() == "tool_calls" {
		g.tool = true
	}
	if choice.Get("finish_reason").String() == "stop" {
		g.stop = true
	}
	content := msg.Get("content")
	if content.IsArray() {
		for _, part := range content.Array() {
			g.scan.feed(part.Get("text").String())
		}
	} else if content.Type == gjson.String {
		g.scan.feed(content.String())
	}
}

func (g *replyGuard) failure() error {
	if !g.tool && g.stop {
		return errRetryReply
	}
	return errInvalidReply
}

// Delay only the opening and an unfinished delimiter. A rejected attempt
// still drains usage and checks for tool calls, without sending client events.
func (g *replyGuard) forward(line []byte, done bool, send func([]byte) error) error {
	if !done {
		g.observe(line, "delta")
	} else {
		g.scan.finish()
	}
	if g.scan.invalid {
		if done {
			return g.failure()
		}
		return nil
	}
	if !done && (g.scan.pending != "" || (!g.scan.visible && !g.tool)) {
		if g.size+len(line) > 1<<20 || len(g.held) >= 4096 {
			if g.scan.pending != "" {
				return errInvalidReply
			}
		} else {
			g.held = append(g.held, bytes.Clone(line))
			g.size += len(line)
			return nil
		}
	}
	for _, chunk := range g.held {
		if err := send(chunk); err != nil {
			return err
		}
	}
	g.held = nil
	g.size = 0
	return send(line)
}
