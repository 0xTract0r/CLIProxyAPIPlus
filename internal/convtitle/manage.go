package convtitle

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
)

// Manage serves GET/POST /v0/management/conversation-titles behind the
// existing management middleware. GET is a read-only poll. POST applies
// approvals, skips and acknowledgements. Responses contain IDs, timestamps
// and generated titles only; excerpts are never serialized.
func Manage(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req ExchangeRequest
	if c.Request.Method == http.MethodPost {
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid title exchange"})
			return
		}
	}
	c.JSON(http.StatusOK, Default().Exchange(req))
}
