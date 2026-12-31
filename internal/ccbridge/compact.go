package ccbridge

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	compactPrefix   = "ccbridge.v1."
	maxSummaryBytes = 256 << 10
)

// Only an envelope opened here can authorize the compacted replay shape.
// A client-supplied compaction_summary cannot manufacture this Go value.
type openedCheckpoint struct{}

// Desktop appends a streaming compaction trigger. Legacy /compact is non-streaming.
// Open the summary before applying media, normalization and pairing checks.
func (b *Bridge) prepareCompaction(root map[string]any, compact bool) (bool, error) {
	stream := root["stream"] == true
	if compact && stream {
		return false, errFormat
	}
	items, _ := root["input"].([]any)
	for i, raw := range items {
		item, _ := raw.(map[string]any)
		switch item["type"] {
		case "compaction_trigger":
			if (!compact && !stream) || i == 0 || i != len(items)-1 || len(item) != 1 {
				return false, errFormat
			}
			root["input"] = items[:i]
			return true, nil
		case "compaction":
			for key := range item {
				if key != "id" && key != "type" && key != "encrypted_content" {
					return false, errFormat
				}
			}
			value, _ := item["encrypted_content"].(string)
			summary, err := b.openSummary(value)
			if err != nil {
				return false, err
			}
			restored := map[string]any{"type": "compaction_summary", "summary": summary}
			if b.replayImages() {
				restored["verified"] = openedCheckpoint{}
			}
			items[i] = restored
		}
	}
	return compact, nil
}

// Aliases and restarts do not invalidate this stateless summary.
// Rotate the key, caller, provider or route to invalidate earlier summaries.
func (b *Bridge) summaryCipher() (cipher.AEAD, error) {
	info := compactPrefix + "\x00" + b.scope + "\x00" + b.id + "\x00" + b.baseURL()
	key, err := hkdf.Key(sha256.New, []byte(b.key), nil, info, 32)
	if err != nil {
		return nil, errUpstream
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errUpstream
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (b *Bridge) openSummary(value string) (string, error) {
	encoded, ok := strings.CutPrefix(value, compactPrefix)
	if !ok || strings.ContainsAny(encoded, "\r\n") {
		return "", errFormat
	}
	aead, err := b.summaryCipher()
	if err != nil {
		return "", err
	}
	if len(encoded) > base64.RawURLEncoding.EncodedLen(maxSummaryBytes+aead.Overhead()) {
		return "", errLimit
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return "", errFormat
	}
	text, err := aead.Open(nil, nil, sealed, nil)
	if err != nil || len(text) == 0 {
		return "", errFormat
	}
	return string(text), nil
}

func (b *Bridge) streamCompaction(w gin.ResponseWriter, model string, start time.Time, text string, tokens gin.H, history historyRequest, tail []historyGroup) error {
	if len(text) > maxSummaryBytes {
		return errLimit
	}
	aead, err := b.summaryCipher()
	if err != nil {
		return err
	}
	sealed := aead.Seal(nil, nil, []byte(text), nil)
	item := gin.H{"type": "compaction", "id": "cmp_" + uuid.NewString(),
		"encrypted_content": compactPrefix + base64.RawURLEncoding.EncodeToString(sealed)}
	if len(tail) > 0 {
		summary := item["encrypted_content"].(string)
		if history.primary != nil {
			if id, selected := history.carryID(aead, summary, tail); id != "" {
				item["id"] = id
				history.store.put(history.key(summary+"\x00"+id), selected)
			}
		} else {
			history.store.put(history.key(summary), tail)
		}
	}
	created := gin.H{"id": "resp_" + uuid.NewString(), "object": "response", "model": model,
		"created_at": start.Unix(), "status": "in_progress", "output": []gin.H{}}
	completed := maps.Clone(created)
	completed["status"], completed["completed_at"] = "completed", time.Now().Unix()
	completed["output"], completed["usage"] = []gin.H{item}, tokens
	events := []gin.H{
		{"type": "response.created", "response": created},
		{"type": "response.in_progress", "response": created},
		{"type": "response.output_item.added", "output_index": 0, "item": item},
		{"type": "response.output_item.done", "output_index": 0, "item": item},
		{"type": "response.completed", "response": completed},
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	for i, event := range events {
		event["sequence_number"] = i
		payload, err := json.Marshal(event)
		if err != nil {
			return errUpstream
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], payload); err != nil {
			return errUpstream
		}
		w.Flush()
	}
	return nil
}
