package ccbridge

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

func TestChildExcerptLabelledReceipts(t *testing.T) {
	for _, n := range []int{1024, 2048, 8192} {
		block := strings.Repeat("合成结果 row\n", 2000)
		data := "start" + block + "REFERENCE sample=QZ4\n" + block + "MIDDLE" + block + "错误：fixture failure\n" + block + "end"
		text := sampleChildEvidence(data, n)
		if !utf8.ValidString(text) || len(text) > n || !strings.HasPrefix(text, "start") || !strings.HasSuffix(text, "end") {
			t.Fatal("budget or edges", n, len(text))
		}
		for _, needle := range []string{"REFERENCE sample=QZ4", "MIDDLE", "错误：fixture failure"} {
			if strings.Count(text, needle) != 1 {
				t.Fatal("lost evidence", n, needle)
			}
		}
	}
}
func TestDesktopDeliveryAdvice(t *testing.T) {
	for _, mode := range []string{"primary", "backup", "other"} {
		b := desktopFixture(t, func(data []byte) string {
			desc := gjson.GetBytes(data, "tools.0.function.description").Str
			if strings.Contains(desc, deliveryNote) != (mode == "primary") || !strings.HasPrefix(desc, "original") || gjson.GetBytes(data, "tools.1.function.description").Str != "other" || gjson.GetBytes(data, "messages.2.content").Str != "started" {
				t.Error("changed receipts or wrong tool scope", mode)
			}
			return reply
		})
		if mode == "backup" {
			v := b.textTarget()
			b.backup = &v
		}
		if mode == "other" {
			b.id = "other"
		}
		raw := `{"model":"cc-1214-sol","tools":[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","description":"original","parameters":{"type":"object"}}]},{"type":"function","name":"read","description":"other","parameters":{"type":"object"}}],"input":[` + environment + "," + spawn + "," + spawnOutput + `]}`
		if w := request(t, b, raw, "owner", historySession, false, false); w.Code != 200 {
			t.Fatal(mode, w.Code)
		}
	}
}
func TestMalformedRetryPrefix(t *testing.T) {
	var prefix string
	b := desktopFixture(t, func(data []byte) string {
		messages := gjson.GetBytes(data, "messages")
		if prefix == "" {
			prefix = strings.TrimSuffix(messages.Raw, "]")
			return mockReply(true, "</think>")
		}
		if !strings.HasPrefix(messages.Raw, prefix+",") || messages.Array()[len(messages.Array())-1].Get("content").Str != correction {
			t.Fatal("changed prefix")
		}
		return mockReply(true, "verified")
	})
	if w := request(t, b, emptyTurnInput(true), "owner", historySession, false, false); w.Code != 200 || !strings.Contains(w.Body.String(), "verified") {
		t.Fatal("missing recovery")
	}
}
