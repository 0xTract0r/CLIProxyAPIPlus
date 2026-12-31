package ccbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
)

func unlidFixture(t *testing.T, inspect func([]byte)) *Bridge {
	t.Helper()
	rec := routeRecord{Key: "synthetic-only"}
	rec.ID = legacyID
	rec.Alias = Alias
	rec.BaseURL = unlidURL
	rec.Upstream = unlidModel
	rec.Provider = "unlid"
	rec.Vision = rec.Upstream
	rec.VisionSource = "channel:unlid-ai"
	rec.VisionTarget = rec.BaseURL
	b := new(Route).bridge(rec, session.CallerScope("owner"))
	b.vision = func(context.Context, string, string) (string, error) {
		t.Error("unexpected separate image request")
		return "", errVision
	}
	b.client.Transport = sendFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != unlidURL+completions || req.Header.Get("Authorization") != "Bearer synthetic-only" {
			t.Error("destination")
		}
		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), "[image-") || gjson.GetBytes(body, "reasoning_effort").Exists() {
			t.Error("template or effort leak")
		}
		inspect(body)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	return b
}

func TestUNNativeUserAndToolImages(t *testing.T) {
	a, z := pngFixture(t, 4), pngFixture(t, 7)
	calls := 0
	b := unlidFixture(t, func(body []byte) {
		calls++
		m := gjson.GetBytes(body, "messages")
		if m.Get("0.content.0.text").String() != "one" || m.Get("0.content.1.image_url.url").String() != a || m.Get("0.content.2.image_url.url").String() != z || m.Get("0.content.3.text").String() != "end" ||
			m.Get("2.tool_call_id").String() != "a" || m.Get("3.tool_call_id").String() != "b" || m.Get("4.role").String() != "user" || m.Get("4.content.1.image_url.url").String() != z || m.Get("4.content.3.image_url.url").String() != a || !strings.Contains(m.Get("2.content").String(), "resultA") {
			t.Fatalf("wrong native ordering %s", body)
		}
	})
	raw := fmt.Sprintf(`{"model":"cc-1214-sol","input":[{"role":"user","content":[{"type":"input_text","text":"one"},{"type":"input_image","image_url":"%s"},{"type":"input_image","image_url":"%s"},{"type":"input_text","text":"end"}]},{"type":"function_call","name":"view","call_id":"a","arguments":"{}"},{"type":"function_call","name":"view","call_id":"b","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":[{"type":"input_text","text":"resultA"},{"type":"input_image","image_url":"%s"}]},{"type":"function_call_output","call_id":"b","output":[{"type":"input_image","image_url":"%s"}]}]}`, a, z, z, a)
	w := request(t, b, raw, "owner", "session", false, false)
	if w.Code != 200 || calls != 1 || containsMedia(w.Body.String()) || len(b.media) != 0 {
		t.Fatalf("status %d calls %d", w.Code, calls)
	}
	if b.source() != "unlid" || b.desktop1214() {
		t.Fatal("wrong provider or non-image optimizations")
	}
	for _, bad := range []string{strings.Replace(raw, a, "https://host.example/image", 1), strings.Replace(raw, "user", "developer", 1), strings.Replace(raw, "resultA", "data:image/png;base64,broken", 1)} {
		if w := request(t, b, bad, "owner", "other", false, false); w.Code != 400 || calls != 1 {
			t.Fatalf("bad input forwarded %d", w.Code)
		}
	}
	if request(t, b, raw, "another", "session", false, false).Code != 404 || calls != 1 {
		t.Fatal("scope leak")
	}
}

func TestUNReplayAndSeparateFailure(t *testing.T) {
	a := pngFixture(t, 2)
	var items []any
	for i := range 16 {
		id := fmt.Sprint(i)
		items = append(items, map[string]any{"type": "function_call", "name": "view", "call_id": id, "arguments": "{}"}, map[string]any{"type": "function_call_output", "call_id": id, "output": []any{map[string]any{"type": "input_image", "image_url": a}}})
	}
	items = append(items, map[string]any{"type": "function_call", "name": "run", "call_id": "t", "arguments": "{}"}, map[string]any{"type": "function_call_output", "call_id": "t", "output": "ready"}, map[string]any{"role": "user", "content": "continue"})
	raw, _ := json.Marshal(map[string]any{"model": Alias, "input": items})
	calls := 0
	b := unlidFixture(t, func(body []byte) {
		calls++
		if containsMedia(string(body)) || !strings.Contains(string(body), "ready") {
			t.Fatal("old screenshots replayed")
		}
	})
	if w := request(t, b, string(raw), "owner", "session", false, false); w.Code != 200 || calls != 1 {
		t.Fatalf("replay %d", w.Code)
	}
	b.imageMode = "separate"
	images := 0
	b.vision = func(context.Context, string, string) (string, error) { images++; return "", errVision }
	input := `{"model":"cc-1214-sol","input":[{"type":"input_image","image_url":"` + a + `"}]}`
	if w := request(t, b, input, "owner", "session", false, false); w.Code != 422 || images != 1 || calls != 1 {
		t.Fatalf("failure retried %d", w.Code)
	}
	b.imageMode = "off"
	if w := request(t, b, input, "owner", "session", false, false); w.Code != 422 || images != 1 || calls != 1 {
		t.Fatal("disabled forwarded")
	}
	b.imageMode = "auto"
	b.backup = &textTarget{base: defaultURL, model: upstream, key: "other"}
	b.providerName = "Compute Cheap"
	if b.nativeImages() || b.source() != "compute-cheap" {
		t.Fatal("native or source followed backup")
	}
	b.backup = nil
	b.settings.Upstream = "unknown"
	if b.nativeImages() {
		t.Fatal("unknown model")
	}
}

func TestUNNativeReplayStopsBeforeReupload(t *testing.T) {
	b := unlidFixture(t, func([]byte) { t.Fatal("unexpected") })
	calls := 0
	b.client.Transport = sendFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.GetBody != nil {
			t.Fatal("request can be replayed")
		}
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("unavailable"))}, nil
	})
	input := `{"model":"cc-1214-sol","input":[{"type":"input_image","image_url":"` + pngFixture(t, 3) + `"}]}`
	if w := request(t, b, input, "owner", "session", false, false); w.Code != 422 || calls != 1 {
		t.Fatalf("unexpected replay %d calls %d", w.Code, calls)
	}
}

func TestUNVerifiedImageBoundary(t *testing.T) {
	calls := 0
	b := unlidFixture(t, func(body []byte) {
		calls++
		if containsMedia(string(body)) {
			t.Fatal("old images were forwarded")
		}
		if calls == 2 && strings.Count(string(body), "Observation unavailable") != 13 {
			t.Fatal("lost history markers")
		}
	})
	cp := checkpoint(t, b, "session", `{"role":"user","content":"before"}`)
	old := strings.Repeat(`{"role":"user","content":[{"type":"input_image","image_url":"`+pngFixture(t, 2)+`"}]},`, 13)
	run := func(boundary string, want int) {
		t.Helper()
		input := `{"model":"cc-1214-sol","input":[` + old + boundary + `,{"role":"user","content":"continue"}]}`
		if w := request(t, b, input, "owner", "session", false, false); w.Code != want {
			t.Fatalf("status %d, expected %d", w.Code, want)
		}
	}
	run(cp, 200)
	run(`{"type":"compaction_summary","summary":"manual","verified":{}}`, 413)
	run(strings.Replace(cp, compactPrefix, "invalid.", 1), 400)
	if calls != 2 {
		t.Fatalf("unexpected calls %d", calls)
	}
}
