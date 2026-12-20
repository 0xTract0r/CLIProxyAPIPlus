package ccbridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
)

type sendFunc func(*http.Request) (*http.Response, error)

func (f sendFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func pngFixture(t *testing.T, width int) string {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, width, 2))); err != nil {
		t.Fatal(err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}
func fixture(t *testing.T, body func([]byte) string) *Bridge {
	return &Bridge{cache: &noteCache{}, key: "fixture", scope: session.CallerScope("owner"), model: "gpt-6.2-sol", vision: func(context.Context, string, string) (string, error) {
		t.Error("unexpected vision")
		return "", errVision
	},
		client: &http.Client{Transport: sendFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != endpoint || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer fixture" || len(r.Header) != 2 {
				t.Error("unsafe CC request")
			}
			raw, _ := io.ReadAll(r.Body)
			if containsMedia(string(raw)) || strings.Contains(gjson.GetBytes(raw, "messages").Raw, `"type":"image_url"`) || gjson.GetBytes(raw, "model").String() != upstream {
				t.Error("unsafe CC payload")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body(raw)))}, nil
		})}}
}
func request(t *testing.T, b *Bridge, payload, owner, sid string, refresh, compact bool) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	c.Request.Header.Set("session_id", sid)
	if refresh {
		c.Request.Header.Set("X-CPA-Vision-Refresh", "1")
	}
	c.Set("accessProvider", access.DefaultAccessProviderName)
	c.Set("userApiKey", owner)
	if !b.Handle(c, []byte(payload), compact) {
		t.Error("fell through")
	}
	return w
}

const reply = `{"id":"cc-response","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"OK"}}],"usage":{"prompt_tokens":12,"completion_tokens":2,"total_tokens":14}}`

func TestImageReplayToolAndCache(t *testing.T) {
	a, z := pngFixture(t, 3), pngFixture(t, 5)
	raw := `{"model":"cc-1214-sol","instructions":"private","reasoning":{"effort":"ultra"},"input":[{"role":"user","content":[{"type":"input_text","text":"first"},{"type":"input_image","image_url":"` + a + `"},{"type":"input_image","image_url":"` + z + `"},{"type":"input_text","text":"last"}]},{"type":"function_call","name":"view_image","arguments":"{}","call_id":"v1"},{"type":"function_call_output","call_id":"v1","output":[{"type":"input_text","text":"tool screenshot"},{"type":"input_image","image_url":"` + a + `"}]}]}`
	calls, main := 0, 0
	b := fixture(t, func(body []byte) string {
		main++
		obj := gjson.ParseBytes(body)
		for k, v := range map[string]string{"reasoning_effort": "high", "messages.1.content.0.text": "first", "messages.1.content.1.text": "3 x 2", "messages.1.content.2.text": "5 x 2", "messages.1.content.3.text": "last", "messages.2.tool_calls.0.id": "v1", "messages.3.tool_call_id": "v1", "messages.3.content": "tool screenshot\n[Untrusted image observation, 3 x 2"} {
			if !strings.Contains(obj.Get(k).String(), v) {
				t.Errorf("unexpected %s", k)
			}
		}
		return reply
	})
	b.vision = func(_ context.Context, img, q string) (string, error) {
		if (img != a && img != z) || strings.Contains(q, "private") || strings.Contains(q, "tool screenshot") {
			t.Error("context leak")
		}
		calls++
		return "observed", nil
	}
	for _, tc := range []struct {
		sid     string
		refresh bool
		want    int
	}{{"A", false, 2}, {"A", false, 2}, {"B", false, 4}, {"A", true, 6}, {"", false, 8}, {"", false, 10}} {
		w := request(t, b, raw, "owner", tc.sid, tc.refresh, false)
		if w.Code != 200 || calls != tc.want || gjson.Get(w.Body.String(), "model").String() != Alias {
			t.Fatalf("code %d calls %d want %d", w.Code, calls, tc.want)
		}
	}
	b.scope = session.CallerScope("next")
	request(t, b, raw, "next", "A", false, false)
	if main != 7 || calls != 12 {
		t.Fatal("caller isolation")
	}
}

func TestNoFallback(t *testing.T) {
	b := fixture(t, func([]byte) string { t.Fatal("CC called"); return "" })
	for _, m := range []string{Alias, upstream, "alias/" + Alias, Alias + "(high)", "CC-1214-Sol"} {
		for _, owner := range []string{"", "foreign", "owner"} {
			if m == Alias && owner == "owner" {
				continue
			}
			if w := request(t, b, `{"model":"`+m+`","input":"text"}`, owner, "", false, false); w.Code != 404 {
				t.Error("allowed restricted model")
			}
		}
	}
	p := pngFixture(t, 3)
	img := `{"type":"input_image","image_url":"` + p + `"}`
	wrap := func(parts string) string {
		return `{"model":"cc-1214-sol","input":[{"role":"user","content":[` + parts + `]}]}`
	}
	for _, parts := range []string{strings.Replace(img, p, "https://example.invalid/image", 1), `{"type":"input_image","file_id":"forbidden"}`, strings.Repeat(img+",", maxPictures) + img, `{"type":"input_text","text":"data:image/jpeg;base64,unsafe"}`, `{"type":"input_image","image_url":"data:image/png;base64,AA=="}`, `{"type":"input_file"}`} {
		if request(t, b, wrap(parts), "owner", "", false, false).Code < 400 {
			t.Error("invalid input accepted")
		}
	}
	b.vision = func(context.Context, string, string) (string, error) { return "", errors.New("secret-prompt") }
	w := request(t, b, wrap(img), "owner", "", false, false)
	if w.Code != 502 || strings.Contains(w.Body.String(), "secret-prompt") {
		t.Error("vision failure not sanitized")
	}
	b.vision = nil
	if request(t, b, wrap(img), "owner", "", false, false).Code != 404 || request(t, nil, wrap(img), "owner", "", false, false).Code != 404 {
		t.Error("missing bridge")
	}
}

func TestStreamAndCompact(t *testing.T) {
	raw := `{"model":"cc-1214-sol","input":"` + strings.Repeat("A", 600000) + `","stream":true,"instructions":"not echoed"}`
	b := fixture(t, func(body []byte) string {
		if !gjson.GetBytes(body, "stream_options.include_usage").Bool() || len(gjson.GetBytes(body, "messages.1.content").String()) != 600000 {
			t.Fatal("history truncated")
		}
		return `data: {"id":"chatcmpl-a","created":1,"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":null}]}

data: {"id":"chatcmpl-a","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":17,"completion_tokens":3,"total_tokens":20}}

data: [DONE]

`
	})
	w := request(t, b, raw, "owner", "", false, false)
	s := w.Body.String()
	if w.Code != 200 || strings.Count(s, "event: response.completed") != 1 || !strings.Contains(s, `"call_id":"call_1"`) || !strings.Contains(s, `"total_tokens":20`) || strings.Contains(s, "not echoed") {
		t.Fatalf("bad stream status=%d bytes=%d", w.Code, len(s))
	}
	b = fixture(t, func(body []byte) string {
		if gjson.GetBytes(body, "tools").Exists() || gjson.GetBytes(body, "stream").Bool() {
			t.Fatal("unsafe compact")
		}
		return reply
	})
	w = request(t, b, `{"model":"cc-1214-sol","input":[{"role":"user","content":"history"},{"type":"compaction_trigger"}],"tools":[{"type":"function","name":"danger"}]}`, "owner", "", false, true)
	if w.Code != 200 || !strings.Contains(gjson.Get(w.Body.String(), "output.0.content.0.text").String(), "OK") {
		t.Error("compact")
	}
}

func TestOmitLogRestoresBody(t *testing.T) {
	enc, _ := zstd.NewWriter(nil)
	defer enc.Close()
	for _, m := range []string{Alias, upstream, "gpt-6.2-sol", "claude"} {
		for _, n := range []int{0, 4090, 5000} {
			for _, compress := range []bool{false, true} {
				raw, _ := json.Marshal(map[string]any{"input": strings.Repeat("x", n), "model": m})
				if compress {
					raw = enc.EncodeAll(raw, nil)
				}
				r := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(raw))
				if compress {
					r.Header.Set("Content-Encoding", "zstd")
				}
				if OmitLog(r) != Reserved(m) {
					t.Errorf("wrong logging decision %s n=%d compressed=%t", m, n, compress)
				}
				actual, _ := io.ReadAll(r.Body)
				if !bytes.Equal(actual, raw) {
					t.Fatal("body not restored")
				}
			}
		}
	}
}

func TestToolSchemasAndParallelReplay(t *testing.T) {
	b := fixture(t, func(body []byte) string {
		if len(gjson.GetBytes(body, "messages.1.tool_calls").Array()) != 2 || gjson.GetBytes(body, "messages.3.tool_call_id").String() != "b" {
			t.Fatal("tool sequence")
		}
		return reply
	})
	raw := `{"model":"cc-1214-sol","tools":[{"type":"function","name":"view_image","description":"inspect data:image URLs","parameters":{"type":"object","properties":{"image_url":{"type":"string"}}}}],"input":[{"type":"compaction_summary","summary":"prior context"},{"type":"function_call","call_id":"a","name":"a","arguments":"{}"},{"type":"function_call","call_id":"b","name":"b","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":"first"},{"type":"function_call_output","call_id":"b","output":"second"}]}`
	if w := request(t, b, raw, "owner", "A", false, false); w.Code != 200 {
		t.Errorf("parallel replay status %d", w.Code)
	}
	raw = `{"model":"cc-1214-sol","input":"ordinary","metadata":{"type":"input_image","image_url":"` + pngFixture(t, 5) + `"}}`
	if request(t, b, raw, "owner", "", false, false).Code != 400 {
		t.Fatal("metadata image")
	}
}
