package ccbridge

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func repeatedRead(t *testing.T, count int) string {
	t.Helper()
	items := []any{map[string]any{"role": "user", "content": "Check the synthetic job, do not retry."}}
	for i := range count {
		id := fmt.Sprintf("call%d", i)
		items = append(items, map[string]any{"type": "function_call", "call_id": id, "name": "exec_command", "arguments": `{"cmd":"show synthetic job"}`},
			map[string]any{"type": "function_call_output", "call_id": id, "output": fmt.Sprintf("Chunk ID: %d\nWall time: %d seconds\nProcess exited with code 0\nOutput:\n", i, i) + strings.Repeat("Unchanged synthetic report. ", 200) + "RECEIPT789"})
	}
	raw, err := json.Marshal(map[string]any{"model": Alias, "input": items})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestDesktopRepeatProjection(t *testing.T) {
	for _, tc := range []struct {
		name, mode   string
		budget, want int
	}{
		{"live-prefix", recentMode, 80000, 6}, {"disabled", recentMode, 0, 6}, {"summary", structuredMode, 80000, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen := false
			b := historyFixture(t, new(historyStore), func(body []byte) {
				seen = true
				if err := validateChat(body); err != nil {
					t.Fatal(err)
				}
				if n := strings.Count(string(body), "RECEIPT789"); n != tc.want {
					t.Fatalf("full copies=%d want=%d", n, tc.want)
				}
				ms := gjson.GetBytes(body, "messages").Array()
				if len(ms) != 13 {
					t.Fatalf("message count %d", len(ms))
				}
				for i := range 6 {
					out := ms[i*2+2]
					if out.Get("tool_call_id").String() != fmt.Sprintf("call%d", i) || !strings.Contains(out.Get("content").String(), fmt.Sprintf("Chunk ID: %d", i)) {
						t.Fatal("pairing or header lost")
					}
					if (i == 0 || i == 5) && !strings.Contains(out.Get("content").String(), "RECEIPT789") {
						t.Fatal("missing first or latest observation")
					}
				}
			})
			b.mode, b.historyLimit = tc.mode, tc.budget
			if request(t, b, repeatedRead(t, 6), "owner", historySession, false, false).Code != 200 || !seen {
				t.Fatal("missing projection")
			}
		})
	}
}

func TestDesktopRepeatProtected(t *testing.T) {
	text := strings.Repeat("observed ", 300)
	ok := "Process exited with code 0\nOutput:\n" + text
	sample := sampleMessages(t, []sampleResult{{"exec_command", ok}}, []sampleResult{{"exec_command", ok}}, []sampleResult{{"exec_command", ok}})
	for _, change := range []struct{ field, value string }{
		{"3.content", ok + " changed"}, {"3.content", "Process exited with code 1\nOutput:\n" + text},
		{"3.content", "Process running with session ID 123\nOutput:\n" + text},
		{"2.tool_calls.0.function.arguments", "different"}, {"2.tool_calls.0.function.name", "other"},
	} {
		data, err := sjson.SetBytes(sample, "messages."+change.field, change.value)
		if err != nil {
			t.Fatal(err)
		}
		if string(foldRepeatedResults(data, true)) != string(data) {
			t.Errorf("changed %s", change.field)
		}
	}
	for _, role := range []string{"system", "user", "developer"} {
		ms := gjson.GetBytes(sample, "messages").Array()
		grouped := fmt.Sprintf(`{"messages":[%s,%s,{"role":"%s","content":"next"},%s,%s,%s,%s]}`, ms[0].Raw, ms[1].Raw, role, ms[2].Raw, ms[3].Raw, ms[4].Raw, ms[5].Raw)
		if string(foldRepeatedResults([]byte(grouped), true)) != grouped {
			t.Error("crossed role boundary")
		}
	}
	for _, out := range []string{"Process exited with code 0\nOutput:\nshort", "unknown" + text, "Process exited with code 1\nOutput:\n" + text, "Process running with session ID 123\nOutput:\n" + text} {
		item := []sampleResult{{"exec_command", out}}
		data := sampleMessages(t, item, item, item)
		if string(foldRepeatedResults(data, true)) != string(data) {
			t.Error("unsafe reduction")
		}
	}
	parallel := []sampleResult{{"exec_command", ok}, {"exec_command", ok}}
	data := sampleMessages(t, parallel, parallel, parallel)
	if string(foldRepeatedResults(data, true)) != string(data) {
		t.Error("parallel group changed")
	}
}

func TestDesktopRepeatCompactAndReplay(t *testing.T) {
	store := new(historyStore)
	items := gjson.Get(repeatedRead(t, 6), "input").Raw
	b := historyFixture(t, store, func(data []byte) {
		if strings.Count(string(data), "RECEIPT789") != 2 || !strings.Contains(string(data), "6 consecutive groups") || !strings.Contains(string(data), "only this summary") {
			t.Fatal("compaction lost receipt counts or continuity instructions")
		}
	})
	saved := checkpoint(t, b, historySession, items[1:len(items)-1])
	for _, n := range []int{80000, 120000} {
		b = historyFixture(t, store, func(data []byte) {
			if strings.Count(string(data), "RECEIPT789") != 2 || strings.Count(string(data), repeatNote) != 4 || validateChat(data) != nil {
				t.Fatal("invalid replay")
			}
		})
		b.historyLimit = n
		raw := `{"model":"` + Alias + `","input":[` + saved + `,{"role":"user","content":"continue"}]}`
		if request(t, b, raw, "owner", historySession, false, false).Code != 200 {
			t.Fatal("bad replay")
		}
	}
}
