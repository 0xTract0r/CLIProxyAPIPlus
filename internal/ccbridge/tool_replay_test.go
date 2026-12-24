package ccbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

func toolReplayFixture(t *testing.T, sizes ...int) string {
	t.Helper()
	var items []any
	n := 0
	for i, count := range sizes {
		id := fmt.Sprint("screen", i)
		items = append(items, map[string]any{"type": "function_call", "name": "view_image", "arguments": "{}", "call_id": id})
		output := []any{map[string]string{"type": "input_text", "text": "receipt " + id}}
		for range count {
			n++
			output = append(output, map[string]string{"type": "input_image", "image_url": pngFixture(t, n)})
		}
		items = append(items, map[string]any{"type": "function_call_output", "call_id": id, "output": output})
	}
	items = append(items, map[string]string{"role": "user", "content": "continue"})
	v, err := json.Marshal(map[string]any{"model": Alias, "input": items})
	if err != nil {
		t.Fatal(err)
	}
	return string(v)
}

func TestDesktopToolImageReplay(t *testing.T) {
	var calls atomic.Int32
	sizes := make([]int, 13)
	for i := range sizes {
		sizes[i] = 1
	}
	full := toolReplayFixture(t, sizes...)
	for _, warm := range []bool{false, true} {
		calls.Store(0)
		forwarded := 0
		b := desktopFixture(t, func(data []byte) string {
			forwarded++
			if containsMedia(string(data)) {
				t.Error("raw media")
			}
			ms := gjson.GetBytes(data, "messages").Array()
			if len(ms) != 27 {
				t.Fatalf("lost items: %d", len(ms))
			}
			for i := range 13 {
				id := fmt.Sprint("screen", i)
				desc := ms[2*i+1].Get("content").String()
				if ms[2*i].Get("tool_calls.0.id").String() != id || ms[2*i+1].Get("tool_call_id").String() != id || !strings.Contains(desc, "receipt "+id) {
					t.Error("pair or surrounding text lost", i)
				}
				if warm || i == 12 {
					if !strings.Contains(desc, fmt.Sprintf("note %d x 2", i+1)) {
						t.Error("missing observation", i)
					}
				} else if !strings.Contains(desc, "Earlier tool screenshot") {
					t.Error("missing warning", i)
				}
			}
			return reply
		})
		b.vision = func(_ context.Context, im, q string) (string, error) {
			calls.Add(1)
			if !strings.Contains(q, "compact notes") {
				t.Error("expected a brief inspection of ordinary tool output")
			}
			return "note " + strings.Split(strings.Split(q, "(")[1], " original")[0], nil
		}
		if warm {
			for n := 1; n <= 12; n++ {
				root, err := decodeRoot([]byte(toolReplayFixture(t, sizes[:n]...)), Alias)
				if err != nil || b.sanitize(t.Context(), root, "s", false) != nil || calls.Load() != int32(n) {
					t.Fatal("expected one new inspection per tool batch", n)
				}
			}
			calls.Store(0)
		}
		w := request(t, b, full, "owner", "s", false, false)
		if w.Code != 200 || calls.Load() != 1 || forwarded != 1 {
			t.Fatalf("warm=%t HTTP %d, vision=%d chat=%d", warm, w.Code, calls.Load(), forwarded)
		}
	}
}

func TestDesktopReplayLimits(t *testing.T) {
	var vision atomic.Int32
	b := desktopFixture(t, func([]byte) string { t.Fatal("unexpected upstream"); return "" })
	b.vision = func(context.Context, string, string) (string, error) { vision.Add(1); return "", errVision }
	long := toolReplayFixture(t, 12, 1)
	multi := toolReplayFixture(t, 13)
	pic := `{"type":"input_image","image_url":"` + pngFixture(t, 1) + `"}`
	user := `{"role":"user","content":[` + strings.Repeat(pic+",", 12) + pic + `]}`
	addUser := func(raw, u string) string { return strings.Replace(raw, `"input":[`, `"input":[`+u+",", 1) }
	// Separate calls made in a single parallel batch must still share the cap.
	var root map[string]any
	if json.Unmarshal([]byte(long), &root) != nil {
		t.Fatal("fixture")
	}
	items := root["input"].([]any)
	items[1], items[2] = items[2], items[1]
	parallel, _ := json.Marshal(root)
	for name, raw := range map[string]string{
		"same tool": multi, "oversized history group": toolReplayFixture(t, 13, 1),
		"user": addUser(long, user), "parallel": string(parallel),
		"mixed":     addUser(toolReplayFixture(t, 1, 12), `{"role":"user","content":[`+pic+`]}`),
		"top-level": addUser(long, strings.Repeat(pic+",", 12)+pic),
		"refresh":   long, "legacy": long,
	} {
		t.Run(name, func(t *testing.T) {
			test := *b
			if name == "legacy" {
				test.id = ""
			}
			w := request(t, &test, raw, "owner", "s", name == "refresh", false)
			if w.Code != 413 || vision.Load() != 0 {
				t.Fatalf("code %d vision %d", w.Code, vision.Load())
			}
		})
	}
	for _, raw := range []string{
		strings.Replace(long, pngFixture(t, 1), "https://invalid.example/old", 1),
		strings.Replace(long, "receipt screen0", "data:image/png;base64,unsafe", 1),
	} {
		if w := request(t, b, raw, "owner", "s", false, false); w.Code != 400 || vision.Load() != 0 {
			t.Fatal("invalid history bypass", w.Code)
		}
	}
	if w := request(t, b, long, "owner", "s", false, false); w.Code != 502 || vision.Load() != 1 {
		t.Fatal("latest error did not block", w.Code)
	}
	b.vision = nil
	if w := request(t, b, long, "owner", "s", false, false); w.Code != 404 {
		t.Fatal("vision missing", w.Code)
	}
}

func TestDesktopToolReplayIsolation(t *testing.T) {
	b := desktopFixture(t, func([]byte) string { t.Fatal("unexpected upstream"); return "" })
	var calls atomic.Int32
	b.vision = func(context.Context, string, string) (string, error) { calls.Add(1); return "local vision result", nil }
	raw := toolReplayFixture(t, 12, 1)
	first := toolReplayFixture(t, 12)
	check := func(bridge *Bridge, txt, session string, missing, want int) {
		t.Helper()
		root, err := decodeRoot([]byte(txt), Alias)
		if err != nil {
			t.Fatal(err)
		}
		calls.Store(0)
		if err = bridge.sanitize(t.Context(), root, session, false); err != nil {
			t.Fatal(err)
		}
		safe, _ := json.Marshal(root)
		if strings.Count(string(safe), "Earlier tool screenshot") != missing || int(calls.Load()) != want || containsMedia(string(safe)) {
			t.Fatalf("missing %d vision %d", strings.Count(string(safe), "Earlier tool screenshot"), calls.Load())
		}
	}
	check(b, first, "s", 0, 12)
	check(b, raw, "s", 0, 1)
	check(b, raw, "s", 0, 0)
	check(b, raw, "another", 12, 1)
	check(b, raw, "", 12, 1)
	other := *b
	other.scope = "other"
	check(&other, raw, "s", 12, 1)
	other = *b
	other.model = "gpt-6.1-sol"
	check(&other, raw, "s", 12, 1)
	b.cache.mu.Lock()
	for key, v := range b.cache.entries {
		v.expires = v.expires.Add(-time.Hour)
		b.cache.entries[key] = v
	}
	b.cache.mu.Unlock()
	check(b, raw, "s", 12, 1)
}

func TestDesktopReplayTextBudget(t *testing.T) {
	b := desktopFixture(t, func([]byte) string { t.Fatal("unexpected upstream"); return "" })
	var calls atomic.Int32
	b.vision = func(context.Context, string, string) (string, error) {
		calls.Add(1)
		return strings.Repeat("x", maxDescription), nil
	}
	pair := gjson.Get(toolReplayFixture(t, 1), "input").Array()
	repeated := func(n int) map[string]any {
		var items []string
		for i := range n {
			items = append(items, strings.ReplaceAll(pair[0].Raw+","+pair[1].Raw, "screen0", fmt.Sprint("s", i)))
		}
		root, err := decodeRoot([]byte(`{"model":"`+Alias+`","input":[`+strings.Join(items, ",")+`]}`), Alias)
		if err != nil {
			t.Fatal(err)
		}
		return root
	}
	if err := b.sanitize(t.Context(), repeated(1), "s", false); err != nil {
		t.Fatal(err)
	}
	root := repeated(maxReplayPictures)
	if err := b.sanitize(t.Context(), root, "s", false); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(root)
	if calls.Load() != 1 || strings.Count(string(data), "Earlier tool screenshot") < maxReplayPictures-23 || containsMedia(string(data)) {
		t.Fatal("unbounded cached expansion")
	}
	if err := b.sanitize(t.Context(), repeated(maxReplayPictures+1), "s", false); err != errLimit || calls.Load() != 1 {
		t.Fatal("replay count guard")
	}
}
