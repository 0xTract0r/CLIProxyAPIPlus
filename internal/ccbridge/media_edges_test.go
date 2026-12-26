package ccbridge

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tidwall/gjson"
)

func TestDesktopMediaIsolation(t *testing.T) {
	deny := func([]byte) string { t.Error("unexpected upstream"); return reply }
	pic := pngFixture(t, 3)
	clipped := strings.Split(clippedPage(), clipMarker)[0] + clipMarker
	for _, bad := range []string{
		"/tmp/9j/4AAQSkZJRgABAQ", "/tmp/assets/9j/export.csv " + pic,
		`d\u0061ta:image\/svg+xml,%3Csvg/%3E`, `data:image/png;base64,AAAA`,
		clipped + "ERROR: permission denied", clipped + "FAILED, try again", clipped + "/reports/out.txt",
		clipped + `XYZ" title="` + pic + `">`,
		`{"stdout":"<img src='` + pic + `'>","stdout":"ok","exit_code":1}`,
		`{"stderr":"<img src='` + pic + `'>","exit_code":1,"hidden":"` + pic + `"}`,
		`<img src="data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwA">`,
	} {
		b := desktopFixture(t, deny)
		if got := request(t, b, compatInput(webResult("custom_tool_call", bad)), "owner", "", false, false); got.Code != 400 {
			t.Error("ambiguous media accepted", got.Code)
		}
	}
	for _, bad := range []any{
		auditImg("data:image/png;base64,"), auditImg("https://example.invalid/screenshot"),
		auditM{"type": "input_image", "image_url": pic, "error": "failed"},
		[]any{auditImg(pic), auditM{"type": "input_text", "text": "ok", "exit_code": 1}},
	} {
		for _, repr := range []any{bad, auditJSON(bad)} {
			if w := request(t, desktopFixture(t, deny), compatInput(webResult("custom_tool_call", repr)), "owner", "", false, false); w.Code != 400 {
				t.Error("lossy or invalid typed media", w.Code)
			}
		}
	}
	for _, plain := range []string{`const prefix=";base64,";`, `/tmp/assets/9j/export.csv`, `const png="data:image/png;base64,";`} {
		b := literalFixture(t, func(body []byte) string {
			if gjson.GetBytes(body, "messages.1.content").Str != plain {
				t.Error("changed text")
			}
			return reply
		})
		payload := compatInput(webResult("function_call", plain))
		if w := request(t, b, payload, "owner", "", false, false); w.Code != 200 {
			t.Error(w.Code)
		}
		if request(t, fixture(t, deny), payload, "owner", "", false, false).Code != 400 {
			t.Error("other route changed")
		}
	}
}

func TestDesktopMediaBatch(t *testing.T) {
	a, z := pngFixture(t, 3), pngFixture(t, 4)
	both := strings.Join([]string{auditMsg("user", "compare"), auditCall("a"), auditCall("b"), auditRes("b", auditImg(z)), auditRes("a", auditImg(a))}, ",")
	const progress = `,{"role":"assistant","phase":"commentary","content":"checking"}`
	const answer = `,{"role":"assistant","phase":"final_answer","content":"done"}`
	ask := "," + auditMsg("user", "请复查两张图的坐标")
	for _, warm := range []bool{false, true} {
		var detail, brief atomic.Int32
		want := "brief"
		b := desktopFixture(t, func(data []byte) string {
			for _, id := range []string{"a", "b"} {
				got := gjson.GetBytes(data, `messages.#(tool_call_id=="`+id+`").content`).Str
				if !strings.Contains(got, want+id) {
					t.Errorf("wrong observation for %s; want %s", id, want)
				}
			}
			return reply
		})
		b.vision = func(_ context.Context, src, q string) (string, error) {
			id := "a"
			if src == z {
				id = "b"
			}
			if strings.Contains(q, "bounding boxes") {
				detail.Add(1)
				return "detail" + id, nil
			}
			brief.Add(1)
			return "brief" + id, nil
		}
		check := func(items string) {
			if w := request(t, b, compatInput(items), "owner", historySession, false, false); w.Code != 200 {
				t.Fatal(w.Code)
			}
		}
		if warm {
			check(both)
		}
		check(both + progress)
		if brief.Load() != 2 || detail.Load() != 0 {
			t.Error("progress replay")
		}
		if !warm {
			b.cache = new(noteCache)
		}
		want = "detail"
		check(both + answer + ask)
		check(both + answer + ask)
		if detail.Load() != 2 || brief.Load() != 2 {
			t.Error("precision cache")
		}
		b.cache = new(noteCache)
		want = "Observation unavailable."
		// The archived image no longer incurs a fresh vision call.
		b.client = desktopFixture(t, func(data []byte) string {
			if strings.Count(string(data), want) != 2 {
				t.Error("unexpected archive")
			}
			return reply
		}).client
		check(both + answer + ask + answer + "," + auditCall("c") + "," + auditRes("c", auditM{"type": "input_text", "text": "ok"}))
		if detail.Load() != 2 || brief.Load() != 2 {
			t.Error("answered prompt reactivated")
		}
	}
}

func TestDesktopCutResumedWords(t *testing.T) {
	prefix := strings.Split(clippedPage(), clipMarker)[0] + clipMarker
	for _, words := range []string{"not safe to deploy", "some plain text\nnext line", "es. Notes. More text", "iption item description", "不能发布，检查报错"} {
		text := prefix + words
		parts := []any{auditM{"type": "input_text", "text": text}}
		for _, output := range []any{text, parts, auditJSON(parts)} {
			sent := 0
			b := desktopFixture(t, func(data []byte) string {
				sent++
				v := gjson.GetBytes(data, `messages.#(tool_call_id=="web1").content`).Str
				if !strings.HasSuffix(v, "[truncated embedded image omitted]"+words) || strings.Contains(v, "BEFORE") || strings.Contains(v, clipMarker) || strings.Contains(v, "data:image") {
					t.Error("lost resumed words or leaked image bytes", words)
				}
				return reply
			})
			if w := request(t, b, compatInput(webResult("function_call", output)+","+auditMsg("user", "continue")), "owner", historySession, false, false); w.Code != 200 || sent != 1 {
				t.Error("resume", words, w.Code)
			}
		}
	}
}
