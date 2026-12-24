package ccbridge

import (
	"encoding/json"
	"github.com/tidwall/gjson"
	"strings"
	"testing"
)

func TestTaskCoverageAndRecovery(t *testing.T) {
	const original = "1) Check the report\n2) Verify the plan"
	body := strings.Replace(streamCompactInput, `"history"`, `[{"type":"input_text","text":"1) Check the report\n2) Verify the plan"}]`, 1)
	var ids []string
	b := desktopFixture(t, func(data []byte) string {
		ms := gjson.GetBytes(data, "messages").Array()
		hint := ms[len(ms)-1].Get("content").String()
		if !strings.Contains(hint, taskPrompt) {
			t.Fatal("missing checklist")
		}
		ids = strings.Split(strings.Split(hint, taskPrompt)[1], ", ")
		if len(ids) != 2 || !strings.HasSuffix(ids[1], ".02") || !strings.Contains(ms[1].Raw, ids[0]) {
			t.Fatal("missing reference")
		}
		answer, _ := json.Marshal(checkpointText + "\n" + ids[0] + " reported")
		return strings.Replace(reply, `"OK"`, string(answer), 1)
	})
	b.mode = recentMode
	w := request(t, b, body, "owner", "", false, false)
	var summary string
	for line := range strings.SplitSeq(w.Body.String(), "\n") {
		e := gjson.Parse(strings.TrimPrefix(line, "data: "))
		if e.Get("type").String() == "response.output_item.done" {
			summary = e.Get("item").Raw
		}
	}
	if w.Code != 200 || summary == "" || strings.Contains(w.Body.String(), ids[0]) {
		t.Fatal("invalid checkpoint")
	}
	next := desktopFixture(t, func(data []byte) string {
		ms := gjson.GetBytes(data, "messages").Array()
		if !strings.Contains(ms[0].Get("content").String(), original) || !strings.Contains(ms[0].Raw, ids[1]) || !strings.Contains(ms[1].Get("content").String(), resumeNote) || !strings.Contains(ms[1].Get("content").String(), coverageGap(ids[0], ids)) || ms[2].Get("content").String() != "continue" {
			t.Fatal("lost context or modified latest user turn")
		}
		return reply
	})
	next.mode = recentMode
	raw := `{"model":"` + Alias + `","input":[{"role":"user","content":"1) Check the report\n2) Verify the plan"},` + summary + `,{"role":"user","content":"continue"}]}`
	if request(t, next, raw, "owner", "", false, false).Code != 200 {
		t.Fatal("replay")
	}
}
func TestReferenceBoundaries(t *testing.T) {
	for _, q := range []string{"1、查证\n2、答复", "1）查证 2）答复", "1. alpha\n2. beta"} {
		root := map[string]any{"input": []any{map[string]any{"role": "user", "content": q}, map[string]any{"role": "developer", "content": q}, map[string]any{"type": "agent_message", "content": q}, map[string]any{"type": "function_call_output", "output": q}}}
		if len(markHistory(root, false)) != 0 {
			t.Fatal("ordinary request changed")
		}
		ids := markHistory(root, true)
		if len(ids) != 2 || strings.Contains(coverageGap("", ids), q) || coverageGap(strings.Join(ids, " "), ids) != "" {
			t.Fatal("coverage")
		}
	}
}

func TestMultiBlockTaskReferences(t *testing.T) {
	a := map[string]any{"type": "input_text", "text": "# Files mentioned by the user"}
	b := map[string]any{"type": "input_text", "text": "1) report"}
	c := map[string]any{"type": "input_text", "text": "2) verify"}
	picture := map[string]any{"type": "input_image", "image_url": "fixture"}
	input := map[string]any{"input": []any{map[string]any{"role": "user", "content": []any{a, b, picture, c}}}}
	ids := markHistory(input, true)
	if len(ids) != 2 || b["text"] != "1) report" || picture["image_url"] != "fixture" || !strings.HasPrefix(c["text"].(string), "2) verify\n[Historical") || strings.Contains(c["text"].(string), "report") {
		t.Fatal("split user message lost or duplicated")
	}
}
