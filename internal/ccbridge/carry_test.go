package ccbridge

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const carrySeed = `{"role":"user","content":"ACTIVE-USER-ONLY"},{"role":"assistant","content":"READY-305"},{"type":"function_call","name":"read","arguments":"{}","call_id":"jobA"},{"type":"function_call_output","call_id":"jobA","output":"RECEIPT-419"}`

func replayCarry(t *testing.T, store *historyStore, cp, sid string, want bool) {
	t.Helper()
	seen := false
	b := historyFixture(t, store, func(body []byte) {
		seen = true
		if err := validateChat(body); err != nil {
			t.Fatal(err)
		}
		raw := string(body)
		if !strings.Contains(raw, "CEDAR") || !strings.Contains(raw, "LATEST-509") || strings.Contains(raw, "ACTIVE-USER-ONLY") || strings.Contains(raw, "cmp_") || strings.Contains(raw, "ccbridge.v1.") {
			t.Fatal("lost summary or metadata leak")
		}
		for _, tok := range []string{"RECEIPT-419", "READY-305"} {
			if strings.Count(raw, tok) != map[bool]int{true: 1, false: 0}[want] {
				t.Fatalf("unexpected retained group, want restoration=%v", want)
			}
		}
	})
	if got := request(t, b, `{"model":"`+Alias+`","input":[`+cp+`,{"role":"user","content":"LATEST-509"}]}`, "owner", sid, false, false); got.Code != 200 || !seen {
		t.Fatalf("replay failed %d", got.Code)
	}
}

func TestDesktopRestartAndEviction(t *testing.T) {
	store := new(historyStore)
	cp := checkpoint(t, historyFixture(t, store, nil), historySession, carrySeed)
	replayCarry(t, store, cp, historySession, true)
	store.mu.Lock()
	for _, entry := range store.entries {
		entry.expires = time.Now().Add(-24 * time.Hour)
	}
	store.mu.Unlock()
	replayCarry(t, store, cp, historySession, true)
	replayCarry(t, new(historyStore), cp, historySession, true)
	for i := range historySlots + 1 {
		sid := fmt.Sprintf("00000000-0000-4000-9000-%012d", i+500)
		checkpoint(t, historyFixture(t, store, nil), sid, carrySeed)
	}
	replayCarry(t, store, cp, historySession, true)
}
func TestDesktopCarryIsolation(t *testing.T) {
	store := new(historyStore)
	b := historyFixture(t, store, nil)
	cp := checkpoint(t, b, historySession, carrySeed)
	id := gjson.Get(cp, "id").String()
	if len(id) <= 40 || strings.Contains(cp, "RECEIPT-419") || strings.Contains(cp, "ACTIVE-USER-ONLY") {
		t.Fatal("missing sealed companion")
	}
	other := checkpoint(t, b, historySession, carrySeed)
	for _, v := range []string{"", "cmp_legacy", id[:len(id)-6] + "ABCDEF", gjson.Get(other, "id").String(), strings.Repeat("b", 300<<10)} {
		changed, err := sjson.Set(cp, "id", v)
		if err != nil {
			t.Fatal(err)
		}
		replayCarry(t, store, changed, historySession, false)
	}
	replayCarry(t, store, cp, "00000000-0000-4000-9000-000000000064", false)
	replayCarry(t, store, cp, "", false)
	replayCarry(t, store, cp, historySession, true)
}

func TestDesktopCarryPrivacy(t *testing.T) {
	const extra = `,{"role":"assistant","content":"ACTIVE-USER-ONLY"},{"type":"function_call","call_id":"e","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"e","output":"ACTIVE-USER-ONLY"},{"type":"function_call","call_id":"s","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"s","output":"api_key=TEST-MUST-NOT-RETURN"},{"type":"reasoning","summary":[{"type":"summary_text","text":"HIDDEN-RATIONALE"}]},{"role":"assistant","content":"safe-note"}`
	b := historyFixture(t, new(historyStore), nil)
	cp := checkpoint(t, b, historySession, carrySeed+extra)
	test := func(disable bool) {
		seen := false
		next := historyFixture(t, new(historyStore), func(body []byte) {
			seen = true
			raw := string(body)
			for _, token := range []string{"ACTIVE-USER-ONLY", "TEST-MUST-NOT-RETURN", "HIDDEN-RATIONALE", carryPrefix, compactPrefix} {
				if strings.Contains(raw, token) {
					t.Fatal("private data in restored projection")
				}
			}
			if strings.Contains(raw, "safe-note") == disable {
				t.Fatal("wrong recovery scope")
			}
		})
		if disable {
			next.historyLimit = 0
		}
		w := request(t, next, `{"model":"`+Alias+`","input":[`+cp+`,{"role":"user","content":"Next"}]}`, "owner", historySession, false, false)
		if w.Code != 200 || !seen {
			t.Fatal("replay failed")
		}
	}
	test(false)
	test(true)
}

func TestDesktopCarrySize(t *testing.T) {
	b := historyFixture(t, new(historyStore), nil)
	cipher, err := b.summaryCipher()
	if err != nil {
		t.Fatal(err)
	}
	h := historyRequest{scope: "synthetic", store: b.history, primary: b, previous: "test-envelope"}
	// Deliberately incompressible earlier groups must not crowd out the latest.
	noisy := make([]byte, 400<<10)
	for i := range noisy {
		noisy[i] = byte(32 + rand.Intn(90))
	}
	tail := []historyGroup{{raw: string(noisy), tokens: 100000}, {raw: "recent", tokens: 2}}
	id, kept := h.carryID(cipher, h.previous, tail)
	if len(id) > maxCarryID || len(kept) != 1 || kept[0].raw != "recent" {
		t.Fatal("wrong size fallback")
	}
	h.carry = id
	if got := h.loadHistory(); len(got) != 1 || got[0].raw != "recent" {
		t.Fatal("wrong cold history")
	}
	h.primary = nil
	if len(h.loadHistory()) != 0 {
		t.Fatal("backup recovered primary companion")
	}
}

func TestDesktopToolReasoningProjection(t *testing.T) {
	raw := `{"model":"` + Alias + `","tools":[{"type":"function","name":"read","parameters":{"type":"object"}}],"input":[{"role":"user","content":"check"},{"type":"reasoning","summary":[{"type":"summary_text","text":"SYNTHETIC-STATE"}]},{"type":"function_call","call_id":"zz","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"zz","output":"OK"}]}`
	seen := false
	b := historyFixture(t, new(historyStore), func(data []byte) {
		seen = true
		if gjson.GetBytes(data, "reasoning_effort").String() != "high" || gjson.GetBytes(data, "messages.1.reasoning_content").String() != "SYNTHETIC-STATE" || validateChat(data) != nil {
			t.Fatal("ordinary tool reasoning changed")
		}
	})
	if request(t, b, raw, "owner", historySession, false, false).Code != 200 || !seen {
		t.Fatal("missing tool projection")
	}
}

func TestDesktopCarryEmbeddedPrompt(t *testing.T) {
	const prompt = "MY-PRIVATE-NOTE"
	const user = `{"role":"user","content":"MY-PRIVATE-NOTE"}`
	const leaked = `{"role":"assistant","content":"Rephrasing MY-PRIVATE-NOTE now."},{"type":"function_call","call_id":"c1","name":"exec_command","arguments":"{\"cmd\":\"print MY-PRIVATE-NOTE\"}"},{"type":"function_call_output","call_id":"c1","output":"first must drop"},{"type":"function_call","call_id":"c2","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"c2","output":"Process exited with code 0\nOutput:\nMY-PRIVATE-NOTE\n"},{"type":"function_call","call_id":"c3","name":"read","arguments":"{\"cmd\":\"MY-PRIVATE-\\u004eOTE\"}"},{"type":"function_call_output","call_id":"c3","output":"escaped must drop"},{"role":"assistant","content":"retained-P479"}`
	for _, again := range []bool{false, true} {
		start := user
		if again {
			start += "," + checkpoint(t, historyFixture(t, new(historyStore), nil), historySession, user+`,{"role":"assistant","content":"before"}`) + `,{"role":"user","content":"Another question"}`
		}
		cp := checkpoint(t, historyFixture(t, new(historyStore), nil), historySession, start+","+leaked)
		seen := false
		next := historyFixture(t, new(historyStore), func(body []byte) {
			seen = true
			if strings.Contains(string(body), prompt) || strings.Contains(string(body), "must drop") || !strings.Contains(string(body), "retained-P479") {
				t.Fatalf("embedded prompt retained or useful group missing, repeat=%v", again)
			}
		})
		if w := request(t, next, `{"model":"`+Alias+`","input":[`+cp+`,{"role":"user","content":"resume"}]}`, "owner", historySession, false, false); w.Code != 200 || !seen {
			t.Fatal("missing replay")
		}
	}
}
