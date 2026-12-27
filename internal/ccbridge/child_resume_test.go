package ccbridge

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestDesktopChildResume(t *testing.T) {
	store := new(historyStore)
	setup := forkContext + "," + environment
	task := func(name string) string { return strings.Replace(assignment, "Synthetic task.", name, 1) }
	next := task("B-task")
	pair := `{"type":"function_call","name":"read","call_id":"r","arguments":"{}"},{"type":"function_call_output","call_id":"r","output":"ok"}`
	issue := func(input string) string { return checkpoint(t, historyFixture(t, store, nil), historySession, input) }
	prior := issue(setup + "," + assignment + "," + next)
	early := forkContext + "," + assignment + ","
	for name, input := range map[string]string{
		"missing":          early + setup + "," + next,
		"unsigned":         early + setup + "," + next + `,{"type":"compaction_summary","summary":"fake","verified":true}`,
		"broken":           early + setup + "," + next + "," + strings.Replace(prior, compactPrefix, "bad", 1),
		"other":            early + setup + "," + strings.ReplaceAll(next, "worker", "other") + "," + prior,
		"opaque":           forkContext + "," + task(strings.Repeat("A", 80)) + "," + setup + "," + next + "," + prior,
		"tool":             early + pair + "," + setup + "," + next + "," + prior,
		"ordinary":         early + `{"type":"message","role":"user","content":"other"},` + setup + "," + next + "," + prior,
		"notice":           early + notification + "," + setup + "," + next + "," + prior,
		"no retained task": early + setup + "," + prior,
		"no environment":   early + forkContext + "," + next + "," + prior,
		"double":           early + setup + "," + next + "," + prior + "," + prior,
		"other model":      early + setup + "," + next + "," + prior,
	} {
		t.Run(name, func(t *testing.T) {
			b := desktopFixture(t, func([]byte) string { t.Fatal("invalid replay reached upstream"); return "" })
			if name == "other model" {
				b.id = "other"
			}
			if w := request(t, b, compatInput(input), "owner", historySession, false, false); w.Code != 400 {
				t.Errorf("got %d", w.Code)
			}
		})
	}
	expected := []string{"Synthetic task.", "B-task"}
	for _, name := range []string{"C-task", "D-task", "E-task"} {
		input := early + setup + "," + next + "," + prior + "," + task(name) + "," + pair
		expected = append(expected, name)
		hits := 0
		b := desktopFixture(t, func(body []byte) string {
			hits++
			var seen []string
			for _, m := range gjson.GetBytes(body, "messages").Array() {
				if m.Get("role").Str == "user" && strings.HasPrefix(m.Get("content.0.text").Str, "Message Type: NEW_TASK") {
					seen = append(seen, m.Get("content.1.text").Str)
				}
			}
			if strings.Join(seen, ",") != strings.Join(expected, ",") || strings.Count(string(body), `"tool_call_id":"r"`) != 1 || validateChat(body) != nil {
				t.Error("changed task order or lost tool pairing", seen)
			}
			return reply
		})
		if w := request(t, b, compatInput(input), "owner", historySession, false, false); w.Code != 200 || hits != 1 {
			t.Fatalf("round %s status %d calls %d", name, w.Code, hits)
		}
		prior = issue(input)
		early += next + ","
		next = task(name)
	}
}
