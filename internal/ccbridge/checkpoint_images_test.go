package ccbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tidwall/gjson"
)

func TestDesktopCheckpointImageReplay(t *testing.T) {
	const follow = `,{"role":"user","content":"continue"}`
	const refresh = `,{"role":"user","content":"请复查坐标"}`
	const env = `,{"type":"message","role":"developer","content":"local bootstrap"},{"type":"message","role":"user","content":"environment"}`
	picture := func(n int) string {
		return `{"type":"input_image","image_url":"` + pngFixture(t, n) + `"}`
	}
	group := func(offset, n int) string {
		blocks := []string{`{"type":"input_text","text":"keep-this"}`}
		for i := range n {
			blocks = append(blocks, picture(offset+i))
		}
		return `{"type":"message","role":"user","content":[` + strings.Join(blocks, ",") + `]}`
	}
	var uploads []string
	for i := 1; i <= 13; i++ {
		uploads = append(uploads, group(i, 1))
	}
	retained := strings.Join(uploads, ",")
	store := new(historyStore)
	cp := checkpoint(t, historyFixture(t, store, nil), historySession, `{"role":"user","content":"synthetic history"}`)
	old := retained + env + "," + cp
	for _, tc := range []struct {
		name, items    string
		missing, calls int
	}{
		{"handoff", old, 13, 0},
		{"retry", old + follow, 13, 0},
		{"short", uploads[0] + "," + cp + follow, 1, 0},
		{"new image", old + "," + group(14, 1), 13, 1},
		{"full fresh batch", old + "," + group(14, 12), 13, 12},
		{"explicit recheck", old + refresh, 12, 1},
		{"stale precision", retained + refresh + "," + cp, 13, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var vision atomic.Int32
			hits := 0
			b := desktopFixture(t, func(data []byte) string {
				hits++
				if hasImageData(string(data)) || !strings.Contains(string(data), "CEDAR") || strings.Contains(string(data), compactPrefix) || strings.Count(string(data), "Observation unavailable") != tc.missing || !strings.Contains(string(data), "keep-this") {
					t.Error("unsafe or missing replay")
				}
				return mockReply(true, "OK")
			})
			b.vision = func(_ context.Context, src, prompt string) (string, error) {
				vision.Add(1)
				if tc.name == "explicit recheck" && (src != pngFixture(t, 13) || strings.Contains(prompt, "compact notes")) {
					t.Error("wrong follow-up group")
				}
				return "new observation", nil
			}
			raw := strings.Replace(compatInput(tc.items), `"input":`, `"stream":true,"input":`, 1)
			w := request(t, b, raw, "owner", historySession, false, false)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") || hits != 1 || int(vision.Load()) != tc.calls {
				t.Fatalf("HTTP %d chat %d vision %d", w.Code, hits, vision.Load())
			}
		})
	}
	t.Run("recompact", func(t *testing.T) {
		b := historyFixture(t, store, nil)
		for range 3 {
			cp = checkpoint(t, b, historySession, retained+","+cp+follow)
		}
		if request(t, b, compatInput(retained+","+cp+follow), "owner", historySession, false, false).Code != 200 {
			t.Fatal("could not resume")
		}
	})
	t.Run("warm session", func(t *testing.T) {
		var count atomic.Int32
		b := desktopFixture(t, func(data []byte) string {
			ms := gjson.GetBytes(data, "messages").Array()
			for i := range 13 {
				if !strings.Contains(ms[i].Raw, fmt.Sprintf("note-%02d", i+1)) {
					t.Fatal("incorrect cached ordering", i)
				}
			}
			return reply
		})
		b.vision = func(_ context.Context, src, prompt string) (string, error) {
			return fmt.Sprintf("note-%02d", count.Add(1)), nil
		}
		for _, one := range uploads {
			root, err := decodeRoot([]byte(compatInput(one)), Alias)
			if err != nil || b.sanitize(t.Context(), root, historySession, false) != nil {
				t.Fatal("warm cache")
			}
		}
		if request(t, b, compatInput(old+follow), "owner", historySession, false, false).Code != 200 || count.Load() != 13 {
			t.Fatal("unexpected inspection")
		}
		root, err := decodeRoot([]byte(compatInput(old+follow)), Alias)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = b.prepareCompaction(root, false); err != nil {
			t.Fatal(err)
		}
		if err = b.sanitize(t.Context(), root, "different", false); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(root)
		if strings.Contains(string(raw), "note-") || strings.Count(string(raw), "Observation unavailable") != 13 || count.Load() != 13 {
			t.Fatal("cross-session cache")
		}
	})
	t.Run("limits", func(t *testing.T) {
		b := desktopFixture(t, func([]byte) string { t.Fatal("unexpected upstream"); return "" })
		for name, inputs := range map[string]string{
			"unverified":    retained + `,{"type":"compaction_summary","summary":"manual","verified":{}}`,
			"no checkpoint": retained,
			"single group":  group(1, 13) + "," + cp,
			"new batch":     old + "," + group(14, 13),
			"new split":     old + "," + retained,
			"refresh":       old,
			"history cap":   strings.Repeat(uploads[0]+",", maxReplayPictures+1) + cp,
		} {
			if w := request(t, b, compatInput(inputs), "owner", "", name == "refresh", false); w.Code != 413 {
				t.Errorf("%s HTTP %d", name, w.Code)
			}
		}
		for _, inputs := range []string{strings.Replace(old, compactPrefix, "invalid.", 1), strings.Replace(old, pngFixture(t, 13), "https://invalid.example/old", 1)} {
			if w := request(t, b, compatInput(inputs), "owner", "", false, false); w.Code != 400 {
				t.Errorf("malformed HTTP %d", w.Code)
			}
		}
	})
}
