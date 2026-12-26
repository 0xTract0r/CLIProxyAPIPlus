package ccbridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/gif"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tidwall/gjson"
)

type auditM = map[string]any

func auditJSON(v any) string            { d, _ := json.Marshal(v); return string(d) }
func auditMsg(role, text string) string { return auditJSON(auditM{"role": role, "content": text}) }
func auditCall(id string) string {
	return auditJSON(auditM{"type": "function_call", "name": "view_image", "arguments": "{}", "call_id": id})
}
func auditImg(u string) auditM { return auditM{"type": "input_image", "image_url": u} }
func auditRes(id string, parts ...any) string {
	return auditJSON(auditM{"type": "function_call_output", "call_id": id, "output": parts})
}

// Keep the strict fixture for every case except the known literal strings.
// Check the transmitted bytes against independent canaries in those cases.
func literalFixture(t *testing.T, body func([]byte) string) *Bridge {
	b := fixtureCheckingMedia(t, body, func(s string) bool {
		return strings.Contains(s, "/9j/PAYLOAD") || strings.Contains(s, "iVBORw0KGgoAAA") || strings.Contains(s, "R0lGODlh") || strings.Contains(s, "%3Csvg")
	})
	b.id = legacyID
	b.settings.Upstream = upstream
	return b
}

func TestDesktopMediaMatrix(t *testing.T) {
	// Offline only: all actions are handled by fixture transports.
	audit := func(group, name, form, items string, refresh, compact bool) {
		t.Run(group+"/"+name+"/"+form, func(t *testing.T) {
			var detail, brief, attempts atomic.Int32
			var seen, missing, paired, head, tail int
			makeBridge := desktopFixture
			if group == "plain" || group == "text-position" {
				makeBridge = literalFixture
			}
			b := makeBridge(t, func(d []byte) string {
				attempts.Add(1)
				if (group != "plain" && group != "text-position" && (hasImageData(string(d)) || containsMedia(string(d)))) || strings.Contains(string(d), "SVG_MARKER") || strings.Contains(string(d), "PAYLOADPREFIX") || strings.Contains(string(d), "PAYLOADTAIL") {
					t.Errorf("media check %s/%s/%s", group, name, form)
				}
				if validateChatFor(d, true) != nil {
					t.Errorf("pair validation %s/%s", name, form)
				}
				for _, m := range gjson.GetBytes(d, "messages").Array() {
					if m.Get("role").String() == "tool" {
						paired++
						if (group == "plain" || group == "resource" || group == "truncated") && m.Get("tool_call_id").Str != "web1" {
							t.Error("lost call id")
						}
						if name == "wrapped" && (!strings.Contains(m.Get("content").Str, "FAIL") || gjson.Get(m.Get("content").Str, "exit_code").Int() != 1) {
							t.Error("lost command status")
						}
					}
					raw := m.Get("content").Raw
					seen += strings.Count(raw, "VISIONNOTE")
					missing += strings.Count(raw, "Observation unavailable")
					head += strings.Count(raw, "SAFEHEAD")
					tail += strings.Count(raw, "SAFETAIL")
				}
				if compact {
					c, _ := json.Marshal(checkpointText)
					return strings.Replace(reply, "\"OK\"", string(c), 1)
				}
				return reply
			})
			b.mode = recentMode
			b.history = new(historyStore)
			b.historyLimit = 80000

			b.vision = func(_ context.Context, src, prompt string) (string, error) {
				if strings.Contains(prompt, "SAFEHEAD") {
					t.Error("vision context spill")
				}
				mode := "brief"
				if strings.Contains(prompt, "bounding boxes") {
					detail.Add(1)
					mode = "detail"
				} else {
					brief.Add(1)
				}
				return "VISIONNOTE " + mode, nil
			}
			w := request(t, b, compatInput(items), "owner", historySession, refresh, compact)
			want, quick, full, unavailable := 200, 0, 0, 0
			switch group {
			case "plain", "resource", "truncated":
				if name == "lazy_data_src" || name == "other_font" || name == "json_empty" {
					want = 400
				}
				if w.Code == 200 && (paired != 1 || head == 0 || tail == 0) {
					t.Error("lost surrounding text or receipt")
				}
			case "control":
				if name == "real_image" {
					quick = 1
				} else {
					want = 400
				}
			case "limits":
				var n int
				if _, err := fmt.Sscanf(name, "batch_%d", &n); err != nil {
					t.Fatal(err)
				}
				switch form {
				case "archived":
					quick, unavailable = 1, n
				case "new":
					quick = n
				case "new_with_upload":
					quick = n + 1
				case "force_refresh":
					full = n + 1
				}
				if n > 12 || quick+full > 12 {
					want, quick, full, unavailable = 413, 0, 0, 0
				}
			case "replay":
				switch name {
				case "parallel_recheck", "parallel_after_answer", "one_pair_recheck":
					full = 2
				case "parallel":
					quick = 2
				case "followup_detail":
					full = 1
				case "stale_detail", "stale_detail_tool", "stale_then_continue", "user_answer", "tool_answer", "text_only_followup":
					unavailable = 1
				default:
					quick = 1
				}
			}
			expectedCalls := 0
			if want == 200 {
				expectedCalls = 1
			}
			if w.Code != want || int(attempts.Load()) != expectedCalls || int(brief.Load()) != quick || int(detail.Load()) != full || seen != quick+full || missing != unavailable {
				t.Errorf("HTTP %d want %d; calls/brief/detail/seen/missing %d/%d/%d/%d/%d want %d/%d/%d/%d/%d", w.Code, want, attempts.Load(), brief.Load(), detail.Load(), seen, missing, expectedCalls, quick, full, quick+full, unavailable)
			}
		})
	}
	const svg = "data:image/svg+xml,%3Csvg%20id=%22SVG_MARKER%22/%3E"
	var g bytes.Buffer
	if err := gif.Encode(&g, image.NewRGBA(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	gifData := "data:image/gif;base64," + base64.StdEncoding.EncodeToString(g.Bytes())
	png := pngFixture(t, 2)
	embedded := `<img src="` + png + `">`
	shell := func(x string) string { return shellLog + "SAFEHEAD\n" + x + "\nSAFETAIL" }
	form := func(group, name, value string) {
		block := []auditM{{"type": "input_text", "text": value}}
		for k, v := range map[string]any{"shell": value, "block": block, "serialized": auditJSON(block), "custom": value} {
			kind := "function_call"
			if k == "custom" {
				kind = "custom_tool_call"
			}
			raw := strings.Replace(webResult(kind, v), `"name":"read"`, `"name":"exec_command"`, 1)
			audit(group, name, k, raw, false, false)
			if k == "shell" {
				audit(group, name, "continue", raw+","+auditMsg("user", "continue"), false, false)
				audit(group, name, "compact", raw, false, true)
			}
		}
	}
	for name, value := range map[string]string{
		"plain":                "/tmp/public/reports/index.txt",
		"path_segment":         "/tmp/assets/9j/export.csv",
		"url_segment":          "https://example.invalid/9j/product",
		"marker_literal":       `const prefix = ";base64,";`,
		"short_magic":          `expectedPrefix = "iVBORw0KGgo"`,
		"mime_doc":             "image/jpeg and base64",
		"image_scheme_example": `const header = "data:image/svg+xml,";`,
		"code_sample":          `if input.startsWith("data:image/png;base64,") { return; }`,
		"markdown_url":         "![logo](https://example.invalid/logo.png)",
		"quoted_html":          `<img alt="report" src="https://example.invalid/logo.png" />`,
	} {
		form("plain", name, shell(value))
	}
	for name, value := range map[string]string{
		"img_png": embedded, "icon_svg": `<link rel="icon" href="` + svg + `">`,
		"img_gif": `<img src="` + gifData + `">`, "css_gif": "url(" + gifData + ")",
		"xml_svg":         `<link rel="icon" href="data:image/svg+xml,` + url.PathEscape(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"/>`) + `">`,
		"md_title":        `![status](` + png + ` "example")`,
		"md_simple":       "![logo](" + svg + ")",
		"unquoted":        `<img src=` + svg + `>`,
		"srcset":          `<img srcset="` + png + ` 1x, https://example.invalid/hi 2x">`,
		"srcset_implicit": `<img srcset="` + png + `, https://example.invalid/hi 2x">`,
		"style":           `<style>.a{background:url("` + svg + `")}</style>`,
		"cdp":             auditJSON(auditM{"method": "Network.requestWillBeSent", "url": png, "status": 204, "id": "SAFEHEAD SAFETAIL"}),
		"wrapped":         auditJSON(auditM{"stdout": "SAFEHEAD " + embedded + " SAFETAIL", "exit_code": 1, "stderr": "FAIL"}),
		"markdown_ref":    "![status][id]\n[id]: " + png,
		"src_query":       `<img loading="lazy" alt="sample" src="` + png + `">`,
		"lazy_data_src":   `<img data-src="` + png + `">`,
		"other_font":      `@font-face{src:url(data:font/woff2;base64,d09GMgABAAAA)}`,
	} {
		if name == "cdp" || name == "wrapped" {
			form("resource", name, value)
		} else {
			form("resource", name, shell(value))
		}
	}
	prefix := "/9j/PAYLOADPREFIX" + strings.Repeat("A", 19713)
	start := `<img src="data:image/jpeg;base64,` + prefix
	base := start + clipMarker + "PAYLOADTAIL"
	after := `","SAFETAIL",["receipt"]]</script>`
	for name, fragment := range map[string]string{
		"original":       base + after,
		"closed":         base + `" class="logo"> SAFETAIL`,
		"attr_first":     strings.Replace(base, "img src", `img alt="logo" src`, 1) + after,
		"single_quote":   strings.Replace(base, `src="`, "src='", 1) + after,
		"newline":        base + "\"\nSAFETAIL\n",
		"next_element":   base + `</div><p>SAFETAIL</p>`,
		"json_space":     base + `", "SAFETAIL"]</script>`,
		"json_bracket":   base + `"],["SAFETAIL"]</script>`,
		"json_empty":     start + clipMarker + after,
		"text_resume":    start + clipMarker + "some plain text\nSAFETAIL",
		"json_numerical": base + `",42,"SAFETAIL"]</script>`,
		"css_cut":        `url("data:image/jpeg;base64,` + prefix + clipMarker + "PAYLOADTAIL" + after,
		"md_cut":         `![img](data:image/jpeg;base64,` + prefix + clipMarker + "PAYLOADTAIL" + after,
		"crlf":           base + after,
		"exit_1":         base + after,
		"intact_before":  embedded + " " + base + after,
		"csv_commas":     strings.Replace(base, "93549", "93,549", 1) + after,
	} {
		header := shellLog
		if name == "crlf" {
			header = strings.ReplaceAll(header, "\n", "\r\n")
		}
		if name == "exit_1" {
			header = strings.Replace(header, "code 0", "code 1", 1)
		}
		form("truncated", name, header+"SAFEHEAD "+fragment)
	}
	for name, raw := range map[string]string{"path": "/tmp/9j/main.txt", "literal": `grep -F ";base64," sample.txt`, "mime_example": "data:image/svg+xml,"} {
		audit("text-position", name, "user", auditMsg("user", raw), false, false)
		audit("text-position", name, "assistant", auditMsg("assistant", raw)+","+auditMsg("user", "continue"), false, false)
		audit("text-position", name, "cmd", auditJSON(auditM{"type": "function_call", "name": "exec_command", "call_id": "c", "arguments": auditJSON(auditM{"cmd": raw})})+","+auditRes("c", auditM{"type": "input_text", "text": "ok"}), false, false)
	}
	for name, raw := range map[string]string{
		"malformed_upload": `{"type":"input_image","image_url":"data:image/png;base64,AAAA"}`,
		"webpage_in_user":  auditMsg("user", embedded),
		"bare_url":         webResult("function_call", png),
		"mixed_residual":   webResult("function_call", embedded+" "+png),
		"missing_header":   webResult("function_call", base+after),
		"other_media":      webResult("function_call", shellLog+base+after+" "+png),
		"real_image":       auditJSON(auditImg(png)),
	} {
		audit("control", name, "direct", raw, false, false)
	}
	intro := auditMsg("user", "compare both")
	a, z := auditImg(pngFixture(t, 3)), auditImg(pngFixture(t, 7))
	txt := auditM{"type": "input_text", "text": "SAFEHEAD SAFETAIL"}
	user := auditJSON(auditM{"role": "user", "content": []any{txt, a}})
	ask := auditMsg("user", "请复查两张图的坐标")
	answered := auditJSON(auditM{"role": "assistant", "phase": "final_answer", "content": "done"})
	progress := auditJSON(auditM{"role": "assistant", "phase": "commentary", "content": "working"})
	join := func(v ...string) string { return strings.Join(v, ",") }
	x := join(intro, auditCall("a"), auditRes("a", txt, a))
	both := join(intro, auditCall("a"), auditCall("b"), auditRes("b", txt, z), auditRes("a", txt, a))
	for name, items := range map[string]string{
		"tool": x, "tool_commentary": join(x, progress), "user_commentary": join(user, progress),
		"user_answer": join(user, answered), "tool_answer": join(x, answered),
		"parallel": both, "parallel_recheck": join(both, ask), "parallel_after_answer": join(both, answered, ask),
		"one_pair_recheck": join(intro, auditCall("a"), auditRes("a", txt, z, a), answered, ask),
		"stale_detail":     join(user, answered, ask, answered), "stale_detail_tool": join(user, answered, ask, answered, auditCall("a"), auditRes("a", txt)),
		"stale_then_continue": join(user, answered, ask, answered, auditMsg("user", "continue")),
		"followup_detail":     join(user, answered, ask),
		"text_only_followup":  join(user, answered, auditMsg("user", "continue")),
		"mix":                 join(intro, auditCall("a"), auditRes("a", auditM{"type": "input_text", "text": "SAFEHEAD " + embedded + " SAFETAIL"}, a)),
	} {
		audit("replay", name, "cold", items, false, false)
	}
	for _, n := range []int{11, 12, 13} {
		fields := []any{txt}
		for j := 0; j < n; j++ {
			fields = append(fields, auditImg(pngFixture(t, 10+j)))
		}
		old := join(intro, auditCall("a"), auditRes("a", fields...))
		audit("limits", fmt.Sprintf("batch_%d", n), "new", old, false, false)
		audit("limits", fmt.Sprintf("batch_%d", n), "new_with_upload", join(user, old), false, false)
		audit("limits", fmt.Sprintf("batch_%d", n), "archived", join(old, auditCall("b"), auditRes("b", txt, z)), false, false)
		audit("limits", fmt.Sprintf("batch_%d", n), "force_refresh", join(old, auditCall("b"), auditRes("b", txt, z)), true, false)
	}
}
