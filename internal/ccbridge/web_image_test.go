package ccbridge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const cssFixture = `<style>.icon{background:url("data:image/svg+xml,%3Csvg width='3' height='2'%3E%3Cpath id='SVG_CANARY'/%3E%3C/svg%3E") center}</style>`

func webResult(kind string, output any) string {
	data, _ := json.Marshal(output)
	args := `"arguments":"{}"`
	if kind == "custom_tool_call" {
		args = `"input":"search"`
	}
	return `{"type":"` + kind + `","name":"read","call_id":"web1",` + args + `},{"type":"` + kind + `_output","call_id":"web1","output":` + string(data) + `}`
}

func TestDesktopWebToolReplay(t *testing.T) {
	type M = map[string]any
	result := "Chunk ID: demo\nOutput:\n" + strings.Repeat("x", 421) + cssFixture + " SEARCH_HIT"
	blocks := []any{M{"type": "input_text", "text": result}}
	encoded, _ := json.Marshal(blocks)
	for _, tc := range []struct {
		name, kind string
		output     any
	}{
		{"shell", "function_call", result},
		{"blocks", "function_call", blocks},
		{"custom", "custom_tool_call", blocks},
		{"encoded blocks", "function_call", string(encoded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := 0
			b := desktopFixture(t, func(body []byte) string {
				hits++
				msgs := gjson.GetBytes(body, "messages")
				text := msgs.Get("1.content").String()
				if msgs.Get("0.tool_calls.0.id").String() != "web1" || msgs.Get("1.tool_call_id").String() != "web1" ||
					hasImageData(string(body)) || strings.Contains(string(body), "SVG_CANARY") || !strings.HasPrefix(text, "Chunk ID: demo") ||
					!strings.HasSuffix(text, `url("[embedded image omitted]") center}</style> SEARCH_HIT`) {
					t.Error("lost text, leaked image or broken pair")
				}
				return mockReply(true, "OK")
			})
			b.model = "off"
			items := webResult(tc.kind, tc.output)
			for _, tail := range []string{"", `,{"role":"user","content":"continue"}`} {
				raw := strings.Replace(compatInput(items+tail), `"input":`, `"stream":true,"input":`, 1)
				w := request(t, b, raw, "owner", historySession, false, false)
				if w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") {
					t.Fatalf("HTTP %d calls %d", w.Code, hits)
				}
			}
			if hits != 2 {
				t.Fatal(hits)
			}
		})
	}
}

func TestDesktopWebToolBoundaries(t *testing.T) {
	png := pngFixture(t, 3)
	b64 := base64.StdEncoding.EncodeToString([]byte("<svg/>"))
	const svg = `data:image/svg+xml,%3Csvg%3E%3C/svg%3E`
	for _, pair := range [][2]string{
		{`url("data:image/svg+xml;base64,` + b64 + `")`, `url("[embedded image omitted]")`},
		{`url(` + svg + `)`, `url([embedded image omitted])`},
		{`URL( 'data:image/svg+xml;charset=utf-8,%3Csvg%20id=%22A%22/%3E' )`, `URL( '[embedded image omitted]' )`},
		{`<img alt="one" src="` + png + `" width="3"> and url('` + svg + `')`, `<img alt="one" src="[embedded image omitted]" width="3"> and url('[embedded image omitted]')`},
		{`<img src='` + svg + `' alt='two'>`, `<img src='[embedded image omitted]' alt='two'>`},
		{`a{mask:url("` + png + `")} b{color:red}`, `a{mask:url("[embedded image omitted]")} b{color:red}`},
		{`url(https://example.invalid/logo.svg)`, `url(https://example.invalid/logo.svg)`},
	} {
		hits := 0
		b := desktopFixture(t, func(body []byte) string {
			hits++
			if gjson.GetBytes(body, "messages.1.content").String() != pair[1] || hasImageData(string(body)) {
				t.Error("unexpected projection")
			}
			return reply
		})
		if w := request(t, b, compatInput(webResult("function_call", pair[0])), "owner", "", false, false); w.Code != 200 || hits != 1 {
			t.Errorf("projection HTTP %d", w.Code)
		}
	}
	deny := func([]byte) string { t.Fatal("unexpected text egress"); return "" }
	b := desktopFixture(t, deny)
	for _, s := range []string{
		`<img-alt src="` + png + `">`,
		`url(data:image/svg+xml,%3Csvg%3E%3Cpath/%3E)`,
		`[{"type":"text","text":"url(` + svg + `)","extra":1}]`,
		svg, cssFixture + " " + svg, `url("` + svg + `") ` + png, `url("` + svg + `"`, `not-url('` + svg + `')`, `url(data:image/svg+xml,%3Csvg%3E)`, `url("data:image/png;base64,AAAA")`, `<img data-src="` + png + `">`, `<img src="` + png + `"`, `{"preview":"url(` + svg + `)"}`} {
		if w := request(t, b, compatInput(webResult("function_call", s)), "owner", "", false, false); w.Code != 400 {
			t.Errorf("ambiguous media HTTP %d", w.Code)
		}
	}
	text, _ := json.Marshal(cssFixture)
	for _, item := range []string{
		`{"role":"user","content":` + string(text) + `}`,
		`{"role":"user","content":[{"type":"input_image","image_url":"` + svg + `"}]}`,
		`{"type":"compaction_summary","summary":` + string(text) + `}`,
		strings.Replace(webResult("function_call", "ok"), `"arguments":"{}"`, `"arguments":`+string(text), 1),
	} {
		if request(t, b, compatInput(item), "owner", "", false, false).Code != 400 {
			t.Error("non-tool context accepted")
		}
	}
	if request(t, fixture(t, deny), compatInput(webResult("function_call", "url("+png+")")), "owner", "", false, false).Code != 400 {
		t.Fatal("foreign route changed")
	}
}

func TestDesktopWebToolMixedAndCompact(t *testing.T) {
	type M = map[string]any
	pic := pngFixture(t, 3)
	items := webResult("function_call", []any{M{"type": "input_text", "text": cssFixture + " keep-me"}, M{"type": "input_image", "image_url": pic}})
	n, vision := 0, 0
	b := historyFixture(t, new(historyStore), func(body []byte) {
		n++
		s := string(body)
		if hasImageData(s) || strings.Contains(s, "SVG_CANARY") || !strings.Contains(s, "keep-me") || !strings.Contains(s, "screenshot-result") {
			t.Error("unsafe or lost compacted history")
		}
	})
	b.vision = func(_ context.Context, src, prompt string) (string, error) {
		vision++
		if src != pic || strings.Contains(prompt, "keep-me") {
			t.Error("vision scope")
		}
		return "screenshot-result", nil
	}
	prior := checkpoint(t, b, historySession, items)
	if w := request(t, b, compatInput(prior+`,{"role":"user","content":"continue"}`), "owner", historySession, false, false); w.Code != 200 || n != 2 || vision != 1 {
		t.Fatal(w.Code, n, vision)
	}
}

func TestDesktopWebResultFields(t *testing.T) {
	type M = map[string]any
	encoded := func(v any) string { data, _ := json.Marshal(v); return string(data) }
	png := pngFixture(t, 4)
	for _, src := range []string{"data:image/svg+xml,%3Csvg/%3E", "data:image/svg+xml;base64,PHN2Zy8+", png} {
		text := "url(" + src + ")"
		block := M{"type": "input_text", "text": text}
		for _, result := range []any{
			M{"text": text, "exit_code": 1},
			M{"type": "input_text", "text": text, "exit_code": 1},
			[]any{M{"type": "input_text", "text": text, "extra": true}},
			[]any{block, M{"type": "input_text", "text": "failure", "status": 1}},
			[]any{block, M{"type": "input_image", "image_url": png, "error": "failed"}},
		} {
			for _, payload := range []any{result, encoded(result)} {
				hits := 0
				b := desktopFixture(t, func([]byte) string { hits++; return reply })
				w := request(t, b, compatInput(webResult("function_call", payload)), "owner", "", false, false)
				if w.Code != 400 || hits != 0 {
					t.Errorf("lossy projection HTTP %d, hits %d", w.Code, hits)
				}
			}
		}
		calls, vision := 0, 0
		b := desktopFixture(t, func(body []byte) string {
			calls++
			out := gjson.GetBytes(body, "messages.1.content").String()
			if !strings.Contains(out, "[embedded image omitted]") || !strings.Contains(out, "observation-ok") || hasImageData(out) {
				t.Error("invalid mixed result")
			}
			return reply
		})
		b.vision = func(_ context.Context, data, _ string) (string, error) {
			vision++
			if data != png {
				t.Error("wrong image")
			}
			return "observation-ok", nil
		}
		result := []any{block, M{"type": "input_image", "image_url": png, "detail": "auto"}}
		w := request(t, b, compatInput(webResult("function_call", encoded(result))), "owner", "", false, false)
		if w.Code != 200 || calls != 1 || vision != 1 {
			t.Fatal(w.Code, calls, vision)
		}
	}
}
