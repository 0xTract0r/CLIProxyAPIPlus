package ccbridge

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPrivateImageOrderBudgetAndIsolation(t *testing.T) {
	b := desktopFixture(t, func([]byte) string { t.Fatal("unexpected upstream"); return "" })
	a, z, c := pngFixture(t, 3), pngFixture(t, 5), pngFixture(t, 7)
	var calls, active, peak atomic.Int32
	started := make(chan struct{})
	b.vision = func(ctx context.Context, img, question string) (string, error) {
		calls.Add(1)
		n := active.Add(1)
		defer active.Add(-1)
		if n > 2 || !strings.Contains(question, "compact notes") || strings.Contains(question, "SECRET") {
			t.Error("wrong concurrency or inspection mode")
		}
		if n == 2 && peak.CompareAndSwap(0, 2) {
			close(started)
		}
		select {
		case <-started:
		case <-time.After(time.Second):
			return "", errVision
		}
		if img == a {
			time.Sleep(10 * time.Millisecond)
			return "first", nil
		}
		if img == z {
			return "second", nil
		}
		return "third", nil
	}
	makeRoot := func(q string, images ...string) map[string]any {
		blocks := []any{map[string]any{"type": "input_text", "text": q}}
		for _, im := range images {
			blocks = append(blocks, map[string]any{"type": "input_image", "image_url": im})
		}
		return map[string]any{"input": []any{map[string]any{"role": "user", "content": blocks}}}
	}
	for range 2 {
		root := makeRoot("SECRET error", a, z, c, a)
		if err := b.sanitize(t.Context(), root, "session", false); err != nil {
			t.Fatal(err)
		}
		parts := root["input"].([]any)[0].(map[string]any)["content"].([]any)
		for i, want := range []string{"first", "second", "third", "first"} {
			block := parts[i+1].(map[string]any)
			if block["type"] != "input_text" || len(block) != 2 || !strings.Contains(block["text"].(string), want) {
				t.Fatal("wrong order or image escaped")
			}
		}
	}
	if calls.Load() != 3 || peak.Load() != 2 {
		t.Fatal("cache or concurrency")
	}
	b.vision = func(_ context.Context, im, q string) (string, error) {
		if !strings.Contains(q, "bounding boxes") || strings.Contains(q, "SECRET") {
			t.Error("wrong detail")
		}
		calls.Add(1)
		return "boxes", nil
	}
	if b.sanitize(t.Context(), makeRoot("SECRET 点击坐标", a), "session", false) != nil || calls.Load() != 4 {
		t.Fatal("brief entry reused for detailed query")
	}
	if b.sanitize(t.Context(), makeRoot("SECRET", a), "session", true) != nil || calls.Load() != 5 {
		t.Fatal("refresh ignored")
	}
	b.vision = func(context.Context, string, string) (string, error) { return "", errVision }
	if b.sanitize(t.Context(), makeRoot("error", a, z), "other", false) != errVision {
		t.Fatal("failure did not block")
	}
}
