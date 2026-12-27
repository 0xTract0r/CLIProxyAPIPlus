package ccbridge

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

const historySession = "00000000-0000-4000-9000-000000000043"

func historyFixture(t *testing.T, store *historyStore, inspect func([]byte)) *Bridge {
	t.Helper()
	b := desktopFixture(t, func(data []byte) string {
		if inspect != nil {
			inspect(data)
		}
		if !gjson.GetBytes(data, "stream").Bool() && strings.Contains(string(data), "Return only the continuation summary.") {
			v, _ := json.Marshal(checkpointText)
			return strings.Replace(reply, `"OK"`, string(v), 1)
		}
		return reply
	})
	b.mode = recentMode
	b.history = store
	b.historyLimit = 80000
	return b
}

func checkpoint(t *testing.T, b *Bridge, sid, items string) string {
	t.Helper()
	input := `{"model":"` + Alias + `","input":[` + items + `,{"type":"compaction_trigger"}],"stream":true}`
	w := request(t, b, input, "owner", sid, false, false)
	if w.Code != 200 {
		t.Fatalf("compact HTTP %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "EXACT") {
		t.Fatal("tail in client response")
	}
	for l := range strings.SplitSeq(w.Body.String(), "\n") {
		v := gjson.Parse(strings.TrimPrefix(l, "data: "))
		if v.Get("type").String() == "response.output_item.done" {
			return v.Get("item").Raw
		}
	}
	t.Fatal("missing checkpoint")
	return ""
}

func TestRecentHistoryReplay(t *testing.T) {
	store := new(historyStore)
	const first = `{"role":"user","content":"START-A"}`
	const second = `{"role":"user","content":"START-B"}`
	const history = first + `,{"role":"assistant","content":"EXACT-A","reasoning_content":"HIDDEN"},{"type":"function_call","name":"read","arguments":"{}","call_id":"aa"},{"type":"function_call","name":"read","arguments":"{}","call_id":"bb"},{"type":"function_call_output","call_id":"bb","output":"EXACT-B"},{"type":"function_call_output","call_id":"aa","output":"EXACT-C"},` + second + `,{"role":"assistant","content":"EXACT-D"}`
	prior := checkpoint(t, historyFixture(t, store, nil), historySession, history)
	for i := 0; i < 3; i++ {
		replay := first + "," + second + "," + prior
		seen := false
		b := historyFixture(t, store, func(body []byte) {
			seen = true
			raw := string(body)
			if strings.Contains(raw, "HIDDEN") || strings.Contains(raw, compactPrefix) {
				t.Error("leak")
			}
			last := -1
			for _, key := range []string{"START-A", "EXACT-A", "EXACT-B", "EXACT-C", "START-B", "EXACT-D", "CEDAR", "NEW-QUESTION"} {
				pos := strings.Index(raw, key)
				if pos <= last || strings.Count(raw, key) != 1 {
					t.Fatalf("round %d missing or duplicated %s", i, key)
				}
				last = pos
			}
		})
		raw := `{"model":"` + Alias + `","input":[` + replay + `,{"role":"user","content":"NEW-QUESTION"}]}`
		if request(t, b, raw, "owner", historySession, false, false).Code != 200 || !seen {
			t.Fatal("replay")
		}
		for _, sid := range []string{"", "opaque", "00000000-0000-4000-9000-000000000042"} {
			x := historyFixture(t, store, func(data []byte) {
				if strings.Contains(string(data), "EXACT") || !strings.Contains(string(data), "CEDAR") {
					t.Fatal("session leak or summary missing")
				}
			})
			if request(t, x, raw, "owner", sid, false, false).Code != 200 {
				t.Fatal("fallback")
			}
		}
		cold := historyFixture(t, new(historyStore), func(data []byte) {
			if !strings.Contains(string(data), "EXACT-B") || !strings.Contains(string(data), "CEDAR") {
				t.Fatal("cold continuation missing")
			}
		})
		if request(t, cold, raw, "owner", historySession, false, false).Code != 200 {
			t.Fatal("cold replay")
		}
		// A v1 item without a companion still degrades to a usable summary.
		legacy := gjson.Get(prior, "encrypted_content").String()
		oldRaw := strings.Replace(raw, prior, `{"type":"compaction","encrypted_content":"`+legacy+`"}`, 1)
		old := historyFixture(t, new(historyStore), func(data []byte) {
			if strings.Contains(string(data), "EXACT") || !strings.Contains(string(data), "CEDAR") {
				t.Fatal("v1 fallback")
			}
		})
		if request(t, old, oldRaw, "owner", historySession, false, false).Code != 200 {
			t.Fatal("v1 replay")
		}
		prior = checkpoint(t, historyFixture(t, store, func(body []byte) {
			if strings.Contains(string(body), "EXACT") {
				t.Fatal("double billing during repeat compact")
			}
		}), historySession, replay+fmt.Sprintf(`,{"role":"assistant","content":"round-%d"}`, i))
	}
	for _, entry := range store.entries {
		for _, g := range entry.groups {
			if strings.Contains(g.raw, "START-") || strings.Contains(g.raw, "HIDDEN") {
				t.Fatal("cached user or reasoning")
			}
		}
	}
}

func TestRecentHistoryGuards(t *testing.T) {
	store := new(historyStore)
	for _, kind := range []string{"off", "standard", "foreign", "missing"} {
		b := historyFixture(t, store, nil)
		sid := historySession
		switch kind {
		case "off":
			b.historyLimit = 0
		case "standard":
			b.mode = structuredMode
		case "foreign":
			b.id = "other"
		case "missing":
			sid = ""
		}
		_ = checkpoint(t, b, sid, `{"role":"user","content":"synthetic"},{"role":"assistant","content":"EXACT-X"}`)
		if len(store.entries) != 0 {
			t.Fatal("ineligible cache write")
		}
	}
	raw := `{"model":"` + Alias + `","input":[{"role":"user","content":"session"},{"role":"assistant","content":"EXACT-L"}]}`
	w := request(t, historyFixture(t, store, nil), raw, "owner", historySession, false, true)
	if w.Code != 200 || len(store.entries) != 0 || strings.Contains(w.Body.String(), "EXACT-L") {
		t.Fatal("legacy cache write")
	}
}

func TestRecentHistoryPrivacyAndGroupBudget(t *testing.T) {
	rows := sampleMessages(t, []sampleResult{{"read", "old-safe"}}, []sampleResult{{"read", "drop-a"}, {"read", "Authorization: Bearer SAMPLE"}}, []sampleResult{{"read", "keep-b"}, {"read", "keep-c"}})
	ms := gjson.GetBytes(rows, "messages").Array()
	all := selectHistory(ms, nil, 80000, "dummy-secret", "dummy-private")
	if len(all) != 2 || !strings.Contains(all[1].raw, "keep-b") || !strings.Contains(all[1].raw, "keep-c") || strings.Contains(all[0].raw, "drop-a") {
		t.Fatal("partial or sensitive batch")
	}
	if got := selectHistory(ms, nil, all[1].tokens-1, "", ""); len(got) > 0 {
		t.Fatal("oversize")
	}
	got := selectHistory(ms, nil, all[1].tokens, "", "")
	if len(got) != 1 || got[0].raw != all[1].raw {
		t.Fatal("wrong tail")
	}
	for _, secret := range []string{"cck_Fixture1234", "routeSecret", "callerSecret", "API_KEY=hello", "password: demo", "Cookie: value", "data:image/png;base64,test", "https://name:pass@host.test"} {
		if safeHistoryText(secret, "routeSecret", "callerSecret") {
			t.Fatal("sensitive group admitted")
		}
	}
	merged := restoreHistory(rows, ms, 0, all, 80000)
	if strings.Count(string(merged), "keep-b") != 1 || strings.Count(string(merged), "old-safe") != 1 {
		t.Fatal("duplicated batch")
	}
}

func TestRecentHistoryEviction(t *testing.T) {
	s := new(historyStore)
	var wg sync.WaitGroup
	for i := range 2 * historySlots {
		wg.Go(func() {
			k := [32]byte{byte(i)}
			s.put(k, []historyGroup{{raw: "sample", tokens: 12}})
			_ = s.get(k)
		})
	}
	wg.Wait()
	if len(s.entries) != historySlots {
		t.Fatal("cache unbounded")
	}
	for k, v := range s.entries {
		v.expires = time.Now().Add(-time.Second)
		if s.get(k) != nil {
			t.Fatal("expired group")
		}
	}
}

func TestRecentHistoryRepeatedTurns(t *testing.T) {
	store := new(historyStore)
	const user = `{"role":"user","content":"continue"}`
	const a = user + `,{"role":"assistant","content":"first"},{"type":"function_call","call_id":"ab","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"ab","output":"one"}`
	b := historyFixture(t, store, nil)
	p := checkpoint(t, b, historySession, a)
	p = checkpoint(t, b, historySession, user+","+p+","+user+`,{"role":"assistant","content":"second"}`)
	x := historyFixture(t, store, func(data []byte) {
		ms := gjson.GetBytes(data, "messages").Array()
		if len(ms) != 8 {
			t.Fatalf("got %d messages", len(ms))
		}
		for i, want := range []string{"continue", "first", "ab", "one", "continue", "second", "CEDAR", "new"} {
			if !strings.Contains(ms[i].Raw, want) {
				t.Errorf("position %d mismatch", i)
			}
		}
	})
	w := request(t, x, `{"model":"`+Alias+`","input":[`+user+","+user+","+p+`,{"role":"user","content":"new"}]}`, "owner", historySession, false, false)
	if w.Code != 200 {
		t.Fatal("replay")
	}
}

func TestRecentHistoryDropsSecretGroups(t *testing.T) {
	for _, arg := range []string{"--password sample", "--token sample", "--api-key sample", "--client-secret sample"} {
		input := sampleMessages(t, []sampleResult{{"read", "otherwise safe"}, {"read", "normal result"}})
		ms := gjson.Parse(strings.Replace(string(input), "private-command", arg, 1)).Get("messages").Array()
		if len(selectHistory(ms, nil, 80000, "", "")) > 0 {
			t.Fatal("secret tool arguments cached")
		}
	}
	ms := gjson.Parse(`[{"role":"assistant","content":[{"type":"text","text":"pass"},{"type":"text","text":"word: value"}]}]`).Array()
	if len(selectHistory(ms, nil, 80000, "", "")) != 0 {
		t.Fatal("sensitive text split across blocks")
	}
}

func TestHistoryStructuredArgs(t *testing.T) {
	for _, arg := range []string{
		`{"argv":["--password","sample-value"]}`,
		`{"cmd":["cmd","--api-key","sample-value"]}`,
		`{"cmd":["cmd","--token","sample-value"]}`,
		`{"argv":["--p\u0061ssword","sample-value"]}`,
		`{"nested":{"api\u005fkey":"sample-value"}}`,
	} {
		rows := sampleMessages(t, []sampleResult{{"read", "ordinary"}, {"read", "sensitive"}})
		encoded, _ := json.Marshal(arg)
		ms := gjson.Parse(strings.Replace(string(rows), `"private-command"`, string(encoded), 1)).Get("messages").Array()
		if len(selectHistory(ms, nil, 80000, "", "")) != 0 {
			t.Fatal("sensitive argv: kept a partial group")
		}
	}
	if !safeHistoryArgs(`{"argv":["--verbose","--quiet"]}`, "", "") {
		t.Error("ordinary argv rejected")
	}
}
