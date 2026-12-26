package convtitle

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

// ClaudeThreadID mirrors the usage queue: one inbound Claude Code session
// header, lower-cased, so monitor events and titles share one ID.
func ClaudeThreadID(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	values := c.Request.Header.Values("X-Claude-Code-Session-Id")
	if len(values) != 1 {
		return ""
	}
	id := "claude:" + strings.ToLower(strings.TrimSpace(values[0]))
	if !ValidThread(id) {
		return ""
	}
	return id
}

// CodexThreadID mirrors the usage queue: the session resolved from explicit
// headers must be a Codex thread UUID. Content-derived affinity keys,
// accounts, models and API keys never qualify.
func CodexThreadID(c *gin.Context, body []byte) string {
	if c == nil || c.Request == nil {
		return ""
	}
	id := auth.ExtractSessionID(c.Request.Header, body, nil)
	if !strings.HasPrefix(id, "codex:") || !ValidThread(id) {
		return ""
	}
	return id
}

// authenticated requires a principal set by the default access provider.
func authenticated(c *gin.Context) bool {
	if c == nil || c.GetString("userApiKey") == "" {
		return false
	}
	provider := c.GetString("accessProvider")
	return provider == "" || provider == access.DefaultAccessProviderName
}

// Capture prepares an offer for an inbound request. The returned function must
// be called once the request finished; it only offers on success. Nothing is
// retained when the feature is disabled or the request has no reliable ID.
func Capture(c *gin.Context, endpoint string, body []byte) func(success bool) {
	s := Default()
	if !s.Enabled() || !authenticated(c) || len(body) == 0 {
		return nil
	}
	var id string
	var proto Protocol
	switch endpoint {
	case "POST /v1/messages":
		id, proto = ClaudeThreadID(c), ProtocolClaude
	case "POST /v1/responses", "GET /v1/responses":
		id, proto = CodexThreadID(c, body), ProtocolResponses
	case "POST /v1/chat/completions":
		id, proto = CodexThreadID(c, body), ProtocolChat
	default:
		return nil
	}
	if id == "" || gjson.GetBytes(body, "model").String() == Model {
		// Never name the title model's own traffic.
		return nil
	}
	// Snapshot and registration happen together so a turn captured before a
	// disable/enable switch, or overtaken by a newer turn, can never settle.
	text, ignore := excerptForTurn(proto, body)
	if ignore {
		return nil
	}
	return s.begin(id, text)
}

// CaptureCodex is used by private routes that already resolved a validated
// Codex thread ID and handle their own Responses body. It must be called before
// execution with the original client body; the returned function settles the
// turn and must be called on every exit path.
func CaptureCodex(c *gin.Context, id string, body []byte) func(success bool) {
	s := Default()
	if !ValidThread(id) || !strings.HasPrefix(id, "codex:") || !s.Enabled() || !authenticated(c) || len(body) == 0 {
		return nil
	}
	return s.begin(id, Excerpt(ProtocolResponses, body))
}
