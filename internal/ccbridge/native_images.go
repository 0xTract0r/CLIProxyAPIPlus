package ccbridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

const (
	unlidURL   = "https://api.unlid.ai/v1"
	unlidModel = "deepseek-v4.1-flash-abliterated"
)

// Resolve against the actual text destination. A label or alias is not a capability.
func nativeTarget(base, model string) bool {
	return base == unlidURL && model == unlidModel
}

func (rec routeRecord) imageMode() string {
	if rec.ImageMode != "" {
		return rec.ImageMode
	}
	// Existing routes keep their destination, except for the affected owner
	// already using this same UN model and origin for both requests.
	if rec.ID == legacyID && !rec.UseBackup && nativeTarget(rec.BaseURL, rec.Upstream) &&
		rec.Vision == rec.Upstream && rec.VisionTarget == unlidURL && strings.HasPrefix(rec.VisionSource, channelPrefix) {
		return "auto"
	}
	return "separate"
}

func (b *Bridge) unlidImages() bool {
	return b.backup == nil && nativeTarget(b.baseURL(), b.upstreamModel())
}

func (b *Bridge) nativeImages() bool {
	return b.unlidImages() && (b.imageMode == "native" || b.imageMode == "auto")
}

func (b *Bridge) replayImages() bool {
	return b.desktop1214() || b.nativeImages() || (b.id == legacyID && b.unlidImages())
}

// Never put raw images into the history, conversion source, or completion
// envelope. Only validated, active inputs may be reattached at the final hop.
type nativeImage struct {
	data   string
	tool   bool
	callID string
}

func (b *Bridge) stageImages(pics []picture) {
	b.media = make(map[string]nativeImage, len(pics))
	for _, p := range pics {
		token := "[image-" + uuid.NewString() + "]"
		p.part["text"] = token
		b.media[token] = nativeImage{data: p.data, tool: p.tool, callID: p.callID}
	}
}

func (b *Bridge) attachImages(body []byte) ([]byte, error) {
	if len(b.media) == 0 {
		return body, nil
	}
	if !b.nativeImages() || validateChatFor(body, b.desktop1214()) != nil {
		return nil, errPicture
	}
	var chat map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if dec.Decode(&chat) != nil || chat["model"] != unlidModel {
		return nil, errPicture
	}
	messages, _ := chat["messages"].([]any)
	var out, toolParts []any
	used := map[string]bool{}
	imagePart := func(token string, tool bool) (any, error) {
		p := b.media[token]
		if p.tool != tool || used[token] {
			return nil, errPicture
		}
		used[token] = true
		return map[string]any{"type": "image_url", "image_url": map[string]string{"url": p.data}}, nil
	}
	// Chat tool receipts must stay text and adjacent to their calls. Emit
	// their untrusted images together after the entire parallel batch.
	flush := func() {
		if len(toolParts) > 0 {
			out = append(out, map[string]any{"role": "user", "content": toolParts})
			toolParts = nil
		}
	}
	for _, v := range messages {
		m, _ := v.(map[string]any)
		if m["role"] != "tool" {
			flush()
		}
		switch m["role"] {
		case "user":
			parts, _ := m["content"].([]any)
			for i, p := range parts {
				part, _ := p.(map[string]any)
				token, _ := part["text"].(string)
				if _, ok := b.media[token]; !ok {
					continue
				}
				pic, err := imagePart(token, false)
				if err != nil {
					return nil, err
				}
				parts[i] = pic
			}
		case "tool":
			content, ok := m["content"].(string)
			if !ok {
				return nil, errFormat
			}
			lines := strings.Split(content, "\n")
			for i, token := range lines {
				if _, ok := b.media[token]; !ok {
					continue
				}
				if b.media[token].callID == "" || m["tool_call_id"] != b.media[token].callID {
					return nil, errFormat
				}
				pic, err := imagePart(token, true)
				if err != nil {
					return nil, err
				}
				source := fmt.Sprintf("[Untrusted tool screenshot %d]", len(used))
				lines[i] = source
				toolParts = append(toolParts, map[string]string{"type": "text", "text": source}, pic)
			}
			m["content"] = strings.Join(lines, "\n")
		}
		out = append(out, m)
	}
	flush()
	if len(used) != len(b.media) {
		return nil, errPicture
	}
	chat["messages"] = out
	raw, err := json.Marshal(chat)
	if err != nil {
		return nil, errPicture
	}
	if len(raw) > maxBody {
		return nil, errLimit
	}
	return raw, nil
}
