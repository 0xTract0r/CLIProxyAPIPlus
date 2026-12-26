package convtitle

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// Protocol identifies the inbound request schema used to locate the latest
// human message. Only these three shapes are inspected.
type Protocol int

const (
	ProtocolClaude Protocol = iota + 1
	ProtocolResponses
	ProtocolChat
)

const maxExcerptRunes = 160

var (
	sensitiveLine = regexp.MustCompile(`(?i)bearer|authorization|password|passphrase|secret|private[ _-]?key|api[ _-]?key|cookie|token\s*[:=]|credential|auth[-_ ]?key|passwd|ssh-rsa|signing|住址|地址|姓名|手机号|电话|联系人|access[ _-]?key|凭据|密钥|密码|验证码|口令|私钥|身份证|银行卡|\x60|^\s*[<{[]`)
	privateToken  = regexp.MustCompile(`(?i)\S*[@/\\:=]\S*|(?:sk|ghp|github_pat|xox[baprs])[-_][a-z0-9_-]+|[a-z0-9_-]{16,}|[0-9][0-9 .()-]{5,}[0-9]|[a-z0-9-]+(?:\.[a-z0-9-]+){1,}`)
)

// Excerpt returns a short, scrubbed excerpt of the latest human message only.
// System prompts, history, tool content, images and assistant output are
// never read into the result. Any doubt yields an empty string.
func Excerpt(p Protocol, body []byte) string {
	text, _ := excerptForTurn(p, body)
	return text
}

// A background request must not register a turn. An unusable human message,
// by contrast, must withdraw an older candidate on successful completion.
func excerptForTurn(p Protocol, body []byte) (text string, ignore bool) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return "", false
	}
	switch p {
	case ProtocolClaude:
		text = claudeUserText(gjson.GetBytes(body, "messages"))
		// Claude Code sends its return recap as a user turn with the same
		// session ID. Match the client preamble, not generic recap requests.
		if strings.HasPrefix(text, "The user stepped away and is coming back. Recap ") {
			return "", true
		}
	case ProtocolResponses:
		text = responsesUserText(gjson.GetBytes(body, "input"))
	case ProtocolChat:
		text = chatUserText(gjson.GetBytes(body, "messages"))
	default:
		return "", false
	}
	return sanitize(text), false
}

// Claude Code places tool results under the user role. Only pure tool turns
// are skipped; the first real human turn decides and never falls back to an
// older message when it is unusable.
func claudeUserText(messages gjson.Result) string {
	if !messages.IsArray() {
		return ""
	}
	items := messages.Array()
	for i := len(items) - 1; i >= 0; i-- {
		m := items[i]
		if m.Get("role").String() != "user" {
			continue
		}
		content := m.Get("content")
		if content.Type == gjson.String {
			return strings.TrimSpace(content.String())
		}
		parts := content.Array()
		if !content.IsArray() || len(parts) == 0 {
			return ""
		}
		hasTool := false
		for j := len(parts) - 1; j >= 0; j-- {
			part := parts[j]
			kind := part.Get("type").String()
			if kind == "tool_result" {
				hasTool = true
				continue
			}
			if kind != "text" {
				return ""
			}
			t := strings.TrimSpace(part.Get("text").String())
			if strings.HasPrefix(t, "<system-reminder>") && strings.HasSuffix(t, "</system-reminder>") {
				continue
			}
			return t
		}
		if !hasTool {
			return ""
		}
	}
	return ""
}

func responsesUserText(input gjson.Result) string {
	var text string
	switch {
	case input.Type == gjson.String:
		text = input.String()
	case input.IsArray():
		items := input.Array()
		for i := len(items) - 1; i >= 0; i-- {
			item := items[i]
			if item.Get("role").String() != "user" {
				continue
			}
			text = lastPartText(item.Get("content"), "input_text")
			break
		}
	default:
		return ""
	}
	text = strings.TrimSpace(text)
	if _, request, ok := strings.Cut(text, "## My request"); ok {
		text = strings.TrimLeft(strings.TrimPrefix(request, " for Codex"), ": \n\t")
	}
	return text
}

func chatUserText(messages gjson.Result) string {
	if !messages.IsArray() {
		return ""
	}
	items := messages.Array()
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Get("role").String() == "user" {
			return lastPartText(items[i].Get("content"), "text")
		}
	}
	return ""
}

func lastPartText(content gjson.Result, kind string) string {
	if content.Type == gjson.String {
		return content.String()
	}
	if !content.IsArray() {
		return ""
	}
	parts := content.Array()
	for j := len(parts) - 1; j >= 0; j-- {
		if parts[j].Get("type").String() == kind {
			if t := strings.TrimSpace(parts[j].Get("text").String()); t != "" {
				return t
			}
		}
	}
	return ""
}

func sanitize(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || !utf8.ValidString(text) || sensitiveLine.MatchString(text) || strings.ContainsAny(text, "<>{}") {
		return ""
	}
	clean := strings.Join(strings.Fields(privateToken.ReplaceAllString(text, " ")), " ")
	n := utf8.RuneCountInString(clean)
	if n < 4 {
		return ""
	}
	return string([]rune(clean)[:min(maxExcerptRunes, n)])
}
