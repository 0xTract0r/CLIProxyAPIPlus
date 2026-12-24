package ccbridge

import (
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const privateRequest = "ccbridge.private-request"

// DecodedBodyHook lets the server delay logging until the authenticated
// handler has decoded its request. No second read or disk spool is needed.
const DecodedBodyHook = "cpa.on-decoded-request"

func OnDecodedBody(c *gin.Context, body []byte) {
	hook, ok := c.Get(DecodedBodyHook)
	if !ok {
		return
	}
	reserved := Reserved(gjson.GetBytes(body, "model").String())
	c.Set(privateRequest, reserved)
	if reserved {
		return
	}
	if observe, ok := hook.(func([]byte)); ok {
		observe(body)
	}
}
