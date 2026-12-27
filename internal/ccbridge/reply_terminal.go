package ccbridge

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

var errUnavailable = errors.New("upstream unavailable after repeated client requests")
var errInterrupted = errors.New("upstream interrupted; verify previous steps")

// A terminal Responses event stops Desktop from reconnecting to replay a
// failed turn. A generic error frame or HTTP 422 can trigger multiple retries.
type replyCursor struct {
	id  string
	seq int
}

func (p *replyCursor) observe(event []byte) {
	p.seq++
	if p.seq == 1 {
		_, data, _ := bytes.Cut(event, []byte("data: "))
		p.id = gjson.GetBytes(data, "response.id").String()
	}
}

func replyFailure(err error) string {
	switch err {
	case errRetryReply, errInvalidReply:
		return "invalid_model_output"
	case errEmptyReply:
		return "empty_model_output"
	case errUnavailable:
		return "upstream_unavailable"
	case errInterrupted:
		return "upstream_interrupted"
	case errOutputLimit:
		return "max_output_tokens"
	}
	return ""
}

func (p *replyCursor) incomplete(c *gin.Context, cause error) {
	if c.Request.Context().Err() != nil {
		return
	}
	if !c.Writer.Written() {
		c.Header("Content-Type", "text/event-stream")
		c.Header("X-Accel-Buffering", "no")
	}
	response := gin.H{"object": "response", "status": "incomplete", "incomplete_details": gin.H{"reason": replyFailure(cause)}}
	if p.id != "" {
		response["id"] = p.id
	}
	data, _ := json.Marshal(gin.H{"type": "response.incomplete", "sequence_number": p.seq + 1, "response": response})
	_, _ = c.Writer.WriteString("event: response.incomplete\ndata: " + string(data) + "\n\n")
	c.Writer.Flush()
}

// Old checkpoints can predate a delimiter rule. Omit an invalid assistant
// group as a unit, never scanning tool arguments or dropping a receipt alone.
func malformedHistoryGroup(group historyGroup) bool {
	content := gjson.Parse(group.raw).Get("content")
	scan := replyScan{strict: true}
	if content.IsArray() {
		for _, part := range content.Array() {
			scan.feed(part.Get("text").String())
		}
	} else if content.Type == gjson.String {
		scan.feed(content.Str)
	}
	scan.finish()
	return scan.invalid
}
