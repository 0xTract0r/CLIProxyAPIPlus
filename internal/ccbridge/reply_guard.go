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
	errOutputLimit  = errors.New("model output limit reached; verify partial results and request a smaller step")
	errEmptyReply   = errors.New("empty model output; verify previous steps before continuing")
	errInvalidReply = errors.New("invalid model output; verify previous steps before continuing")
)

const omittedReply = "[Malformed assistant text omitted. It is not an execution receipt. Verify previous results before repeating any action.]"
const correction = "The previous generation used invalid output formatting and was withheld. Answer the original request using the available evidence. Do not repeat completed actions. Use only structured tool_calls for any permitted tool use. Never put private reasoning or tool markup in visible text. For a requested code or patch example, use a fenced code block."

// Inspect only assistant prose. Never reinterpret prose as an operation.
// Keep partial delimiters across deltas, but release ordinary text promptly.
type replyScan struct {
	visible, invalid bool
	strict           bool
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
			if s.strict {
				// A delimiter may follow prose, start at a chunk boundary,
				// or be missing the opening angle bracket entirely.
				if c == '<' && s.match(text, text, "<analysis>", "</analysis>", "<think>", "</think>", "<final>", "</final>", "<lemma>", "</lemma>") {
					return
				}
				if (c == '|' || c == "｜"[0]) && s.match(text, text, "｜DSML｜", "|DSML|") {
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
	if s.strict {
		switch partial {
		case "</think", "</analysis", "<final", "</final", "<lemma", "</lemma":
			s.invalid = true
		}
	}
	if strings.HasPrefix(partial, "<analysis") || strings.HasPrefix(partial, "<think") || strings.HasPrefix(partial, "*** begin pat") || strings.Contains(partial, "dsml") {
		s.invalid = true
	}
}

func omitMalformedHistory(root map[string]any, strict bool) {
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
		s := replyScan{strict: strict}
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

// Only an empty, clean stop may use this suffix. Keep the validated transcript
// byte-for-byte, including completed tool batches, instead of changing the
// system prefix cached for the turn. Never add a synthetic user authorization.
const emptyContinuation = "Recovery after an empty response. This is not a new request or authorization. Resume the latest valid task from the existing results. Do not repeat completed actions or retry actions with uncertain outcomes. If done, give the verified result. If blocked, state what is missing. Otherwise use only an authorized, necessary new structured tool call. Never emit an empty answer."

// The recovery generation must not resubmit an immediately preceding command.
// Match the command independent of polling and output limits. Different steps
// and write_stdin polls remain available. This is not general idempotency.
func previousCommands(body []byte) map[commandKey]bool {
	messages := gjson.GetBytes(body, "messages").Array()
	i := len(messages) - 1
	for i >= 0 && messages[i].Get("role").Str == "tool" {
		i--
	}
	if i < 0 || i == len(messages)-1 || messages[i].Get("role").Str != "assistant" {
		return nil
	}
	var commands map[commandKey]bool
	for _, call := range messages[i].Get("tool_calls").Array() {
		cmd := commandIdentity(call.Get("function.name").Str, call.Get("function.arguments").Str)
		if cmd.cmd != "" {
			if commands == nil {
				commands = make(map[commandKey]bool)
			}
			commands[cmd] = true
		}
	}
	return commands
}

type commandKey struct{ cmd, workdir string }

func commandIdentity(name, args string) commandKey {
	switch name {
	case "exec_command", "functions__exec_command":
		return commandKey{strings.TrimSpace(gjson.Get(args, "cmd").Str), gjson.Get(args, "workdir").Str}
	}
	return commandKey{}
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
	previousCommands     map[commandKey]bool
	cursor               *replyCursor
	scan                 replyScan
	tool, stop           bool
	calls                map[int64]*replyCall
	callBytes            int
	toolFinish, rejected bool
	held                 [][]byte
	size                 int
}

type replyCall struct {
	id, name string
	args     strings.Builder
}

// Validate the merged arguments, not individual streaming fragments.
// The converter finalizes tools when it receives the finish_reason frame.
func (g *replyGuard) collectCalls(calls []gjson.Result, stream bool) {
	if g.calls == nil {
		g.calls = make(map[int64]*replyCall)
	}
	for i, part := range calls {
		idx := int64(i)
		if stream {
			index := part.Get("index")
			if index.Exists() && (index.Type != gjson.Number || index.Float() != float64(index.Int())) {
				g.rejected = true
				return
			}
			idx = index.Int()
		}
		g.callBytes += len(part.Raw)
		if !part.IsObject() || idx < 0 || g.callBytes > 16<<20 {
			g.rejected = true
			return
		}
		c := g.calls[idx]
		if c == nil {
			c = &replyCall{}
			g.calls[idx] = c
		}
		if id := part.Get("id").String(); id != "" {
			if c.id != "" && c.id != id {
				g.rejected = true
			}
			c.id = id
		}
		if name := part.Get("function.name").String(); name != "" {
			if c.name != "" && c.name != name {
				g.rejected = true
			}
			c.name = name
		}
		c.args.WriteString(part.Get("function.arguments").String())
	}
}

func (g *replyGuard) observe(data []byte, field string) {
	// The converter groups fragments by choice and tool index and ignores
	// non-Chat frames. Only validate fragments it will actually consume.
	root := gjson.ParseBytes(data)
	obj := root.Get("object").String()
	list := root.Get("choices")
	if !list.IsArray() || (field == "delta" && obj != "" && obj != "chat.completion.chunk") {
		g.rejected = true
		return
	}
	choices := list.Array()
	if len(choices) == 0 {
		return // Late usage is allowed after a terminal choice.
	}
	choice := choices[0]
	index := choice.Get("index")
	if len(choices) != 1 || !choice.IsObject() || (index.Exists() && index.Raw != "0") || g.stop || g.toolFinish {
		g.rejected = true
		return
	}
	msg := choice.Get(field)
	calls := msg.Get("tool_calls")
	if calls.Type != gjson.Null && !calls.IsArray() {
		g.rejected = true
		return
	}
	if parts := calls.Array(); len(parts) > 0 {
		g.tool = true
		g.collectCalls(parts, field == "delta")
	}
	if msg.Get("function_call").IsObject() || msg.Get("refusal").String() != "" {
		g.rejected = true
	}
	switch choice.Get("finish_reason").String() {
	case "":
	case "stop":
		g.stop = true
	case "tool_calls":
		g.tool = true
		g.toolFinish = true
	default:
		g.rejected = true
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

// A transport terminator alone is not a successful model response.
func (g *replyGuard) terminal() error {
	g.scan.finish()
	if g.rejected || (!g.stop && !g.toolFinish) || (g.toolFinish && len(g.calls) == 0) {
		return errInvalidReply
	}
	seen := make(map[string]bool, len(g.calls))
	for _, c := range g.calls {
		args := c.args.String()
		if strings.TrimSpace(c.id) == "" || seen[c.id] || strings.TrimSpace(c.name) == "" || !gjson.Valid(args) || !gjson.Parse(args).IsObject() {
			return errInvalidReply
		}
		if g.previousCommands != nil && g.previousCommands[commandIdentity(c.name, args)] {
			return errInvalidReply
		}
		seen[c.id] = true
	}
	if g.scan.invalid || (len(g.calls) == 0 && !g.scan.visible && strings.TrimSpace(g.scan.pending) == "") {
		if !g.tool && g.stop {
			if g.scan.strict && !g.scan.invalid {
				return errEmptyReply
			}
			return errRetryReply
		}
		return errInvalidReply
	}
	return nil
}

// Delay only the opening and an unfinished delimiter. A rejected attempt
// still drains usage and checks for tool calls, without sending client events.
func (g *replyGuard) forward(line []byte, done bool, send func([]byte) error) error {
	if done {
		if err := g.terminal(); err != nil {
			return err
		}
	} else {
		g.observe(line, "delta")
		if g.scan.invalid || g.rejected {
			return nil
		}
		// Some Chat providers include [] on ordinary text chunks. It is
		// not a tool boundary and must not close an unfinished text item.
		if calls := gjson.GetBytes(line, "choices.0.delta.tool_calls"); calls.IsArray() && len(calls.Array()) == 0 {
			var err error
			line, err = sjson.DeleteBytes(line, "choices.0.delta.tool_calls")
			if err != nil {
				return errUpstream
			}
		}
	}
	// Until the merged command is checked, even partial arguments must not
	// reach Desktop. Ordinary streams still hold only the finalization frame.
	if !done && g.tool && (g.stop || g.toolFinish || g.previousCommands != nil) {
		if g.size+len(line) > 16<<20 || len(g.held) >= 4096 {
			return errInvalidReply
		}
		g.held = append(g.held, bytes.Clone(line))
		g.size += len(line)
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
