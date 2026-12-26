package ccbridge

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

type sampleResult struct{ name, result string }

func sampleMessages(t *testing.T, groups ...[]sampleResult) []byte {
	t.Helper()
	var ms []any
	for i, group := range groups {
		var calls, results []any
		for j, r := range group {
			id := fmt.Sprintf("sample-%d-%d", i, j)
			calls = append(calls, map[string]any{"id": id, "function": map[string]string{"name": r.name, "arguments": "private-command"}})
			results = append(results, map[string]string{"role": "tool", "tool_call_id": id, "content": r.result})
		}
		ms = append(ms, map[string]any{"role": "assistant", "tool_calls": calls})
		ms = append(ms, results...)
	}
	data, err := json.Marshal(map[string]any{"messages": ms})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestNotesPreserveAlertsUnderPressure(t *testing.T) {
	groups := [][]sampleResult{{{"apply_patch", "aborted"}}}
	for i := 0; i < 175; i++ {
		groups = append(groups, []sampleResult{{"exec_command", "Process exited with code 0\nOutput:\nprivate-output"}})
	}
	groups = append(groups, []sampleResult{{"wait_agent", `{"isError":true,"data":"private-result"}`}})
	large := make([]sampleResult, 200)
	for i := range large {
		large[i] = sampleResult{"private-function", "private-value"}
	}
	large[1] = sampleResult{"functions__exec_command", "Process running with session ID 148132"}
	large[130] = sampleResult{"other", "aborted"}
	large[144] = sampleResult{"write_stdin", "Process exited with code 9"}
	large[163] = sampleResult{"view_image", ""}
	notes := recentNotes(sampleMessages(t, append(groups, large)...))
	if len(notes) > recentBudget || strings.Contains(notes, "private") || strings.Contains(notes, "148132") || strings.Contains(notes, "sample-") {
		t.Fatal("unsafe recent notes")
	}
	for _, want := range []string{"edit — aborted", "175 consecutive groups, each: command — reported exit 0", "agent check — reported error", "parallel group: 200 results, 1 aborted, 1 reported errors, 1 reported running, 1 empty results"} {
		pos := strings.Index(notes, want)
		if pos < 0 {
			t.Fatalf("missing or out of order: %s", want)
		}
		notes = notes[pos+len(want):]
	}
}

func TestNotesBudgetAndPriority(t *testing.T) {
	for _, tc := range []struct {
		first  sampleResult
		budget int
		want   string
	}{
		{sampleResult{"read", "opaque"}, 512, ""},
		{sampleResult{"apply_patch", "ok"}, 1024, "edit — result received"},
		{sampleResult{"exec_command", "Chunk ID: aa\nWall time: 1 seconds\nProcess exited with code 42\nOutput:\nsecret"}, 2048, "command — reported exit 42"},
	} {
		groups := [][]sampleResult{{tc.first}}
		for i := 0; i < 200; i++ {
			groups = append(groups, []sampleResult{{[]string{"read", "exec_command"}[i%2], "ok"}})
		}
		groups = append(groups, []sampleResult{{"view_image", "ok"}})
		notes := recentNotes(sampleMessages(t, groups...))
		if !strings.Contains(notes, tc.want) || !strings.HasSuffix(notes, "image observation — result received") || len(notes) > tc.budget || len(notes) < tc.budget-55 || strings.Contains(notes, "secret") {
			t.Fatal("invalid allocation or selection", len(notes), tc.budget)
		}
	}
}

func TestNotesRejectArbitraryStatusText(t *testing.T) {
	for _, r := range []sampleResult{
		{"command", "output\nProcess exited with code 92"},
		{"command", "Process exited with code 9000187"},
		{"command", "Process running with session ID private"},
		{"other", "Process exited with code 92"},
		{"command", `{"isError":"false"}`},
	} {
		if val, alert := toolStatus(r.name, r.result); alert || val != "result received" {
			t.Fatal("unexpected status", val)
		}
	}
	if recentNotes([]byte(`{"messages":[]}`)) != "" {
		t.Fatal("empty history")
	}
}

func TestNoteSummaryRequestAndRecovery(t *testing.T) {
	const history = `{"model":"cc-1214-sol","stream":true,"input":[{"role":"user","content":"history"},{"type":"function_call","name":"exec_command","arguments":"{}","call_id":"a"},{"type":"function_call_output","call_id":"a","output":"Process exited with code 0\nOutput:\nvalue A"},{"type":"function_call","name":"exec_command","arguments":"{}","call_id":"b"},{"type":"function_call_output","call_id":"b","output":"Process exited with code 0\nOutput:\nvalue B"},{"type":"compaction_trigger"}]}`
	const counts = "2 consecutive groups, each: command — reported exit 0"
	for _, mode := range []string{standardMode, structuredMode, recentMode} {
		t.Run(mode, func(t *testing.T) {
			b := desktopFixture(t, func(data []byte) string {
				msgs := gjson.GetBytes(data, "messages").Array()
				last := msgs[len(msgs)-1]
				if last.Get("role").String() != "user" || strings.Contains(last.Raw, "value") || strings.Contains(last.Raw, counts) != (mode == recentMode) {
					t.Fatal("wrong summary hint")
				}
				encoded, _ := json.Marshal(checkpointText)
				return strings.Replace(reply, `"OK"`, string(encoded), 1)
			})
			b.mode = mode
			w := request(t, b, history, "owner", "", false, false)
			if w.Code != 200 || strings.Contains(w.Body.String(), counts) {
				t.Fatal("invalid or exposed summary")
			}
			var capsule string
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if ev := gjson.Parse(strings.TrimPrefix(line, "data: ")); ev.Get("type").String() == "response.output_item.done" {
					capsule = ev.Get("item").Raw
				}
			}
			if capsule == "" {
				t.Fatal("missing checkpoint")
			}
			replay := desktopFixture(t, func(data []byte) string {
				if strings.Contains(string(data), "value A") || strings.Contains(string(data), counts) != (mode == recentMode) {
					t.Fatal("untrusted text or wrong count")
				}
				return reply
			})
			if request(t, replay, `{"model":"cc-1214-sol","input":[`+capsule+`,{"role":"user","content":"resume"}]}`, "owner", "", false, false).Code != 200 {
				t.Fatal("replay")
			}
		})
	}
}

func TestNotesCannotInvalidateCheckpoint(t *testing.T) {
	text := checkpointText + strings.Repeat("x", maxSummaryBytes-len(checkpointText))
	b := desktopFixture(t, func([]byte) string {
		encoded, _ := json.Marshal(text)
		return strings.Replace(reply, `"OK"`, string(encoded), 1)
	})
	b.mode = recentMode
	if w := request(t, b, streamCompactInput, "owner", "s", false, false); w.Code != 200 {
		t.Fatalf("optional notes rejected valid checkpoint: %d", w.Code)
	}
}
