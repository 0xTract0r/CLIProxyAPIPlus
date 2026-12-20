package ccbridge

import (
	"bytes"
	"io"
	"net/http"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/tidwall/gjson"
)

type replayReader struct {
	io.Reader
	io.Closer
}

// OmitLog runs before the error-only spool as well as full request logging.
// Keep the original stream available to the existing authentication/handlers.
func OmitLog(r *http.Request) bool {
	if r.Method != "POST" || r.Body == nil {
		return false
	}
	switch r.URL.Path {
	case "/v1/responses", "/v1/responses/compact", "/backend-api/codex/responses", "/backend-api/codex/responses/compact", "/v1/chat/completions", "/v1/messages", "/v1/completions":
	default:
		return false
	}
	var prefix bytes.Buffer
	original := r.Body
	defer func() { r.Body = replayReader{io.MultiReader(bytes.NewReader(prefix.Bytes()), original), original} }()
	reader := io.TeeReader(io.LimitReader(original, maxBody+1), &prefix)
	encoding := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	if encoding == "zstd" {
		z, err := zstd.NewReader(reader, zstd.WithDecoderMaxMemory(64<<20), zstd.WithDecoderConcurrency(1))
		if err != nil {
			return true
		}
		defer z.Close()
		reader = z
	} else if encoding != "" && encoding != "identity" {
		return true
	}
	// Most requests put model first. Bound lookahead on untrusted input and
	// opt out of persistence if the model cannot be identified safely.
	buf := make([]byte, 4096)
	n, err := io.ReadFull(reader, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return true
	}
	m := gjson.GetBytes(buf[:n], "model")
	if m.Type == gjson.String && strings.HasSuffix(m.Raw, "\"") {
		return Reserved(m.String())
	}
	if n < len(buf) {
		return Reserved(m.String())
	}
	tail, err := io.ReadAll(io.LimitReader(reader, maxBody+1-int64(n)))
	if err != nil || n+len(tail) > maxBody {
		return true
	}
	m = gjson.GetBytes(append(buf, tail...), "model")
	return Reserved(m.String())
}
