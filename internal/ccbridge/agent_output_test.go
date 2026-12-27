package ccbridge

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

func TestDesktopAgentDelimiters(t *testing.T) {
	for _, tag := range []string{"｜DSML｜ calls>", "|DSML|calls>", "</think>", "</analysis> <final>", "<lemma>draft</lemma>", "<FINAL>", "before</THINK>", "中文<analysis>", "</lemma", "｜DSML"} {
		scan := replyScan{strict: true}
		var parts []string
		for _, v := range tag {
			parts = append(parts, string(v))
			scan.feed(string(v))
		}
		scan.finish()
		if !scan.invalid {
			t.Fatalf("missed %q", tag)
		}
		for _, stream := range []bool{true, false} {
			hits := 0
			b := desktopFixture(t, func(body []byte) string {
				hits++
				if hits == 1 {
					return mockReply(stream, parts...)
				}
				return mockReply(stream, "safe")
			})
			w := request(t, b, replyRequest(stream), "owner", historySession, false, false)
			s := w.Body.String()
			if strings.Contains(s, "DSML") || strings.Contains(s, "lemma") || strings.Contains(s, "THINK") || strings.Contains(s, "draft") || w.Code != 200 {
				t.Fatalf("exposed %q", tag)
			}
			if stream && (strings.HasPrefix(tag, "before") || strings.HasPrefix(tag, "中文")) {
				if hits != 1 || !strings.Contains(s, "response.incomplete") || strings.Contains(s, "response.completed") {
					t.Fatal("retry after delivery")
				}
			} else if hits != 2 || !strings.Contains(s, "safe") {
				t.Fatalf("correction missing %q %d", tag, hits)
			}
		}
	}
	for _, s := range []string{"<analysis-work>", "x < 1", "| units |", "｜title｜", "calls>", "example: \x60</think>\x60", "~~~xml\n<lemma>data</lemma>\n~~~", "\x60\x60\x60\n｜DSML｜ calls>\n\x60\x60\x60"} {
		scan := replyScan{strict: true}
		for _, v := range s {
			scan.feed(string(v))
		}
		scan.finish()
		if scan.invalid {
			t.Fatal("normal text blocked", s)
		}
	}
}

func TestDesktopAgentHistory(t *testing.T) {
	for _, compact := range []bool{true, false} {
		b := desktopFixture(t, func(body []byte) string {
			raw := string(body)
			if strings.Contains(raw, "discard-me") || !strings.Contains(raw, "kept-tool") || !strings.Contains(raw, "kept-user") || !strings.Contains(raw, omittedReply) {
				t.Fatal("history not isolated")
			}
			return reply
		})
		items := `{"role":"assistant","content":[{"type":"output_text","text":"</ana"},{"type":"output_text","text":"lysis> discard-me"}]},{"role":"user","content":"</think> kept-user"},{"type":"function_call","name":"read","call_id":"a","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":"</think> kept-tool"}`
		w := request(t, b, compatInput(items), "owner", historySession, false, compact)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	for _, row := range []struct {
		raw  string
		omit bool
	}{
		{`{"role":"assistant","content":"<lemma>draft"}`, true},
		{`{"role":"assistant","content":[{"text":"｜DSM"},{"text":"L｜ calls>"}]}`, true},
		{`{"role":"assistant","tool_calls":[{"function":{"arguments":"</think>"}}]},{"role":"tool","content":"</think>"}`, false},
	} {
		if malformedHistoryGroup(historyGroup{raw: row.raw}) != row.omit {
			t.Error("checkpoint guard")
		}
	}
}

func TestDesktopAgentTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		hits         int
		late, limit  bool
	}{
		{"empty", "empty_model_output", 2, false, false}, {"invalid", "invalid_model_output", 2, false, false},
		{"length", "max_output_tokens", 1, false, true}, {"late length", "max_output_tokens", 1, true, true},
		{"late invalid", "invalid_model_output", 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := 0
			b := desktopFixture(t, func([]byte) string {
				hits++
				first, second := "", "</think>"
				if tc.late {
					first = "public"
				}
				if tc.limit || tc.name == "empty" {
					second = ""
				}
				s := mockReply(true, first, second)
				if tc.limit {
					return strings.Replace(s, `"stop"`, `"length"`, 1)
				}
				return s
			})
			b.timings = &timingHistory{}
			w := request(t, b, replyRequest(true), "owner", historySession, false, false)
			out := w.Body.String()
			if hits != tc.hits || w.Code != 200 || strings.Contains(out, "response.completed") || strings.Count(out, "event: response.incomplete") != 1 || strings.Contains(out, "</think>") {
				t.Fatalf("terminal failure %d %d", w.Code, hits)
			}
			var id string
			seq := int64(0)
			for line := range strings.SplitSeq(out, "\n") {
				data, ok := strings.CutPrefix(line, "data: ")
				if !ok {
					continue
				}
				event := gjson.Parse(data)
				if event.Get("sequence_number").Int() <= seq {
					t.Fatal("invalid sequence")
				}
				seq = event.Get("sequence_number").Int()
				if event.Get("type").Str == "response.created" {
					id = event.Get("response.id").Str
				}
				if event.Get("type").Str == "response.incomplete" && (event.Get("response.incomplete_details.reason").Str != tc.reason || (tc.late && (id == "" || id != event.Get("response.id").Str))) {
					t.Error("incorrect terminal event")
				}
			}
			if r := b.timings.rows[0]; r.OutputFailure != tc.reason || r.Attempts != tc.hits || !r.Failed {
				t.Fatalf("wrong timing %#v", r)
			}
		})
	}
}

const childBootstrap = forkContext + "," + environment + "," + assignment
const exitZero = "Chunk ID: 123abc\nWall time: 0.4 seconds\nProcess exited with code 0\nOriginal token count: 3000\nOutput:\n"

func researchRows(n, size int, web bool) string {
	var calls, outputs []string
	for i := range n {
		id := fmt.Sprintf("task-%d", i)
		name, ns := "exec_command", ""
		if web {
			name = "web_search_exa"
			ns = "mcp__exa"
		}
		cmd, _ := json.Marshal(map[string]any{"type": "function_call", "name": name, "namespace": ns, "call_id": id, "arguments": "{}"})
		side := strings.Repeat("证据 73 sample\n", size/32)
		body := id + " start\n" + side + "MIDDLE-RECEIPT" + side + "\n" + id + " end"
		var text any = exitZero + body
		if web {
			text = []any{map[string]string{"type": "input_text", "text": body}}
		}
		out, _ := json.Marshal(map[string]any{"type": "function_call_output", "call_id": id, "output": text})
		calls = append(calls, string(cmd))
		if web {
			outputs = append([]string{string(out)}, outputs...)
		} else {
			calls = append(calls, string(out))
		}
	}
	return strings.Join(append(calls, outputs...), ",")
}

func TestDesktopChildBudget(t *testing.T) {
	for _, web := range []bool{true, false} {
		count, size := 98, 10000
		if web {
			count, size = 8, 45000
		}
		items := researchRows(count, size, web)
		for _, tc := range []struct {
			name, start string
			limited     bool
		}{
			{"child", childBootstrap, true}, {"parent", spawn + "," + spawnOutput + "," + notification, false},
			{"ordinary", environment, false}, {"backup", childBootstrap, false}, {"unrelated", childBootstrap, false},
			{"summary", childBootstrap, false}, {"inherited", spawn + "," + forkContext + "," + assignment, true},
		} {
			t.Run(fmt.Sprint(web, "/", tc.name), func(t *testing.T) {
				inspected := false
				b := desktopFixture(t, func(body []byte) string {
					inspected = true
					if validateChat(body) != nil || !utf8.Valid(body) || strings.Contains(string(body), "�") {
						t.Fatal("broken tool pair or UTF-8")
					}
					got := map[string]string{}
					for _, m := range gjson.GetBytes(body, "messages").Array() {
						if m.Get("role").Str == "tool" {
							got[m.Get("tool_call_id").Str] = m.Get("content").Str
						}
					}
					if tc.name == "parent" {
						if got["call_worker"] != "started" {
							t.Fatal("parent spawn receipt lost")
						}
						delete(got, "call_worker")
					}
					if len(got) != count {
						t.Fatal("lost output", len(got))
					}
					for id, text := range got {
						if !strings.Contains(text, id+" start") || !strings.Contains(text, id+" end") || !strings.Contains(text, "MIDDLE-RECEIPT") {
							t.Fatal("missing edge", id)
						}
					}
					if strings.Contains(got["task-0"], childExcerpt) != tc.limited {
						t.Fatal("wrong scope")
					}
					if !web && (!strings.HasPrefix(got["task-0"], exitZero) || strings.Contains(got["task-97"], childExcerpt)) {
						t.Fatal("missing recent evidence")
					}
					if tc.limited && len(body) > len(items)*2/3 {
						t.Fatal("insufficient reduction", len(body), len(items))
					}
					return reply
				})
				b.timings = &timingHistory{}
				if tc.name == "backup" {
					v := b.textTarget()
					b.backup = &v
				}
				if tc.name == "unrelated" {
					b.id = "other"
				}
				w := request(t, b, compatInput(tc.start+","+items), "owner", historySession, false, tc.name == "summary")
				if !inspected || w.Code != 200 {
					t.Fatal(w.Code)
				}
				r := b.timings.rows[0]
				if (r.Excerpted > 0 && r.OmittedBytes > 0) != tc.limited {
					t.Fatal("metadata mismatch")
				}
			})
		}
	}
}

func TestDesktopChildExclusions(t *testing.T) {
	big := strings.Repeat("x ", 5000)
	for _, text := range []string{"aborted", "Process running with session ID 42\nOutput:\n" + big, "Process exited with code 2\nOutput:\n" + big, exitZero + big + "[Untrusted image observation, 1 x 1 px]"} {
		if childEvidence("command", text) {
			t.Error("unsafe projection")
		}
	}
	for _, text := range []string{"Error: " + big, `{"isError":true,"text":"` + big + `"}`} {
		if childEvidence("search", text) {
			t.Error("error projected")
		}
	}
	init := childBootstrap + "," + researchRows(2, 4000, true)
	b := desktopFixture(t, func(body []byte) string {
		if strings.Contains(string(body), "Partial tool result") {
			t.Fatal("small input changed")
		}
		return reply
	})
	if w := request(t, b, compatInput(init), "owner", historySession, false, false); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := request(t, b, compatInput(strings.Replace(init, "Sender: /root", "Sender: /other", 1)), "owner", historySession, false, false); w.Code != 400 {
		t.Fatal("invalid assignment accepted")
	}
}

func TestDesktopChildFollowupBudget(t *testing.T) {
	recent := `{"type":"function_call","name":"exec_command","call_id":"latest","arguments":"{}"},{"type":"function_call_output","call_id":"latest","output":"Process exited with code 7\nOutput:\nkeep-error"}`
	follow := strings.Replace(assignment, "Synthetic task.", "Verify the latest receipt without repeating anything.", 1)
	items := childBootstrap + "," + researchRows(10, 42000, false) + "," + follow + "," + recent
	calls := 0
	b := desktopFixture(t, func(body []byte) string {
		calls++
		for _, v := range []string{"Synthetic task.", "Verify the latest receipt", "Partial tool result", "keep-error", "MIDDLE-RECEIPT"} {
			if !strings.Contains(string(body), v) {
				t.Fatal("lost field", v)
			}
		}
		if calls == 1 {
			return mockReply(true, "</think>")
		}
		return mockReply(true, "verified")
	})
	w := request(t, b, strings.Replace(compatInput(items), `"input":`, `"stream":true,"input":`, 1), "owner", historySession, false, false)
	if calls != 2 || w.Code != 200 || !strings.Contains(w.Body.String(), "verified") {
		t.Fatal("followup failed")
	}
}

func TestDesktopAgentSharedCheckpoint(t *testing.T) {
	h := historyRequest{store: new(historyStore), primary: &Bridge{}, budget: 1000, previous: "approved-summary"}
	key := h.key(h.previous)
	h.store.put(key, []historyGroup{
		{raw: `{"role":"assistant","content":"</think>old-invalid"}`, tokens: 8},
		{raw: `{"role":"assistant","content":"valid-evidence"}`, tokens: 8},
	})
	body := []byte(`{"messages":[{"role":"user","content":"[Conversation summary]\nfixture"},{"role":"user","content":"Continue."}]}`)
	check := func(t *testing.T) {
		t.Helper()
		projected, _ := h.prepare(body, false, "", "")
		if strings.Contains(string(projected), "old-invalid") || !strings.Contains(string(projected), "valid-evidence") {
			t.Fatal("damaged replay")
		}
	}
	for range 3 {
		check(t)
	}
	for range 8 {
		t.Run("parallel", func(t *testing.T) { t.Parallel(); check(t) })
	}
	if groups := h.store.get(key); len(groups) != 2 || !strings.Contains(groups[0].raw, "old-invalid") || !strings.Contains(groups[1].raw, "valid-evidence") {
		t.Fatal("cache mutated")
	}
}
