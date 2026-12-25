package ccbridge

import (
	"crypto/sha256"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Only a signed, client-retained checkpoint can retrieve its recent history.
// Keep the existing wire format so older servers can still read the summary.
const (
	historyTTL    = 2 * time.Hour
	historySlots  = 16
	historyBytes  = 1 << 20
	historyGroups = 2048
)

type historyGroup struct {
	anchor [32]byte
	rank   int
	raw    string // one assistant message plus all results of a parallel batch
	ids    []string
	tokens int
}
type historyEntry struct {
	groups  []historyGroup
	expires time.Time
	timer   *time.Timer
}
type historyStore struct {
	mu      sync.Mutex
	entries map[[32]byte]*historyEntry
}

func (s *historyStore) put(key [32]byte, groups []historyGroup) {
	if len(groups) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[[32]byte]*historyEntry)
	}
	if old := s.entries[key]; old != nil {
		old.timer.Stop()
	} else if len(s.entries) >= historySlots {
		var oldest [32]byte
		for k, e := range s.entries {
			if s.entries[oldest] == nil || e.expires.Before(s.entries[oldest].expires) {
				oldest = k
			}
		}
		s.entries[oldest].timer.Stop()
		delete(s.entries, oldest)
	}
	entry := &historyEntry{groups: groups, expires: time.Now().Add(historyTTL)}
	s.entries[key] = entry
	entry.timer = time.AfterFunc(historyTTL, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.entries[key] == entry {
			delete(s.entries, key)
		}
	})
}

func (s *historyStore) get(key [32]byte) []historyGroup {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[key]; e != nil && time.Now().Before(e.expires) {
		return e.groups
	}
	return nil
}

type historyRequest struct {
	store    *historyStore
	scope    string
	budget   int
	previous string
	carry    string
	primary  *Bridge
}

func (b *Bridge) historyRequest(c *gin.Context, root map[string]any) historyRequest {
	if b.history == nil || b.historyLimit == 0 || !b.desktop1214() || b.mode != recentMode {
		return historyRequest{}
	}
	// Prompt cache keys can be shared across tasks. Require an explicit thread or session ID.
	sid := monitoringSession(c, map[string]any{"session_id": root["session_id"], "conversation_id": root["conversation_id"]})
	if sid == "" {
		return historyRequest{}
	}
	h := historyRequest{store: b.history, scope: b.scope + "\x00" + b.id + "\x00" + b.baseURL() + "\x00" + b.upstreamModel() + "\x00" + sid, budget: b.historyLimit}
	if b.backup == nil {
		h.primary = b
	}
	input, _ := root["input"].([]any)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] == "compaction_summary" {
			return historyRequest{}
		}
		if item["type"] == "compaction" {
			if h.previous != "" {
				return historyRequest{}
			}
			h.previous, _ = item["encrypted_content"].(string)
			h.carry, _ = item["id"].(string)
		}
	}
	return h
}

func (h historyRequest) key(envelope string) [32]byte {
	return sha256.Sum256([]byte(h.scope + "\x00" + envelope))
}

// Reject the whole group rather than replacing secret text inside a command.
// Also check decoded strings, including JSON-encoded function arguments.
var historySensitive = regexp.MustCompile(`(?i)--(?:pass(?:word|wd)?|api[-_]?key|(?:access[-_]|refresh[-_]|auth[-_])?token|secret|client[-_]secret|cookie|credentials?|user)(?:[^a-z0-9_-]|$)|(?:authorization|proxy-authorization|set-cookie|cookie|api[_ -]?key|password|passwd|(?:access|refresh|id|auth|session)[_-]?token|client[_-]?secret|private[_-]?key|secret|token)["'\s\\]*[:=]|bearer\s+|(?:sk[-_]|cck_|gh[pousr]_|github_pat_|xox[baprs]-)[a-z0-9_.-]{6,}|-----BEGIN [A-Z ]*PRIVATE KEY|https?://[^/\s]+:[^/\s]+@|data:image/|[a-z0-9+/=_-]{160,}`)

func safeHistoryText(text, routeKey, callerKey string) bool {
	return !((routeKey != "" && strings.Contains(text, routeKey)) || (callerKey != "" && strings.Contains(text, callerKey)) || historySensitive.MatchString(text) || containsMedia(text))
}

// JSON arguments can carry escaped option names or split a flag and its
// value into separate argv elements. Reject the entire batch in either case.
func safeHistoryArgs(args, routeKey, callerKey string) bool {
	if !safeHistoryText(args, routeKey, callerKey) {
		return false
	}
	if !strings.Contains(args, "\\") {
		return true
	}
	var decoded any
	if json.Unmarshal([]byte(args), &decoded) != nil {
		return false
	}
	normalized, err := json.Marshal(decoded)
	return err == nil && safeHistoryText(string(normalized), routeKey, callerKey)
}

func safeHistoryContent(c gjson.Result, routeKey, callerKey string) bool {
	if !c.IsArray() {
		return safeHistoryText(c.String(), routeKey, callerKey)
	}
	var combined strings.Builder
	for _, part := range c.Array() {
		combined.WriteString(part.Get("text").String())
	}
	return safeHistoryText(combined.String(), routeKey, callerKey)
}

func historyAnchor(msg gjson.Result) [32]byte {
	c := msg.Get("content")
	if c.IsArray() && len(c.Array()) == 1 {
		c = c.Get("0.text")
	}
	return sha256.Sum256([]byte(c.String()))
}

// Count only eligible groups, newest first. Bound tokenizer work separately
// from the token budget. The local tokenizer estimates, it does not bill.
func selectHistory(ms []gjson.Result, prior []historyGroup, budget int, routeKey, callerKey string) []historyGroup {
	enc, err := helps.GetTokenizer(upstream)
	if err != nil {
		return nil
	}
	var result []historyGroup
	used, scanned := 0, 0
	seen := make(map[string]bool)
	accept := func(g historyGroup) bool {
		for _, id := range g.ids {
			if seen[id] {
				return true
			}
		}
		if g.tokens > budget || len(g.raw)+used > historyBytes || len(result) >= historyGroups {
			return false
		}
		for _, id := range g.ids {
			seen[id] = true
		}
		result = append(result, g)
		used += len(g.raw)
		budget -= g.tokens
		return true
	}
	// Remember only a digest of user text already kept by Desktop.
	var anchor [32]byte
	// Do not retain a verbatim echo of a user's whole text in a tool or reply.
	// Check canonical JSON string values without storing the messages.
	userText := make(map[[32]byte]bool)
	type origin struct {
		digest  [32]byte
		ordinal int
	}
	anchors := make(map[int]origin)
	occurrences := make(map[[32]byte]int)
	for i, m := range ms {
		if m.Get("role").String() == "user" {
			anchor = historyAnchor(m)
			userText[anchor] = true
			for _, part := range m.Get("content").Array() {
				if text := part.Get("text").String(); text != "" {
					userText[sha256.Sum256([]byte(text))] = true
				}
			}
			occurrences[anchor]++
		}
		if m.Get("role").String() == "assistant" {
			anchors[i] = origin{anchor, occurrences[anchor]}
		}
	}
	for i := len(ms) - 1; i >= 0; i-- {
		end := i
		for i >= 0 && ms[i].Get("role").String() == "tool" {
			i--
		}
		if i < 0 {
			break
		}
		m := ms[i]
		if m.Get("role").String() != "assistant" {
			continue
		}
		calls := m.Get("tool_calls").Array()
		if len(calls) != end-i || len(calls) > 128 {
			continue
		}
		if userText[historyAnchor(m)] {
			continue
		}
		if len(calls) == 0 && strings.TrimSpace(m.Get("content").String()) == "" {
			continue
		}
		size := 0
		for j := i; j <= end; j++ {
			size += len(ms[j].Raw)
		}
		if size > historyBytes {
			continue
		}
		scanned += size
		if scanned > 2*historyBytes {
			break
		}
		raw, err := sjson.Delete(m.Raw, "reasoning_content")
		if err != nil {
			continue
		}
		source := anchors[i]
		g := historyGroup{anchor: source.digest, rank: occurrences[source.digest] - source.ordinal}
		safe := true
		for _, call := range calls {
			id := call.Get("id").String()
			if len(id) > 256 || !safeHistoryArgs(call.Get("function.arguments").String(), routeKey, callerKey) {
				safe = false
				break
			}
			g.ids = append(g.ids, strings.Clone(id))
		}
		if !safe {
			continue
		}
		var batch strings.Builder
		batch.WriteString(raw)
		for j := i + 1; j <= end; j++ {
			if userText[historyAnchor(ms[j])] || !safeHistoryText(ms[j].Get("content").String(), routeKey, callerKey) {
				safe = false
				break
			}
			batch.WriteByte(',')
			batch.WriteString(ms[j].Raw)
		}
		if !safe || !safeHistoryText(batch.String(), routeKey, callerKey) || !safeHistoryContent(m.Get("content"), routeKey, callerKey) {
			continue
		}
		g.raw = batch.String()
		n, err := enc.Count(g.raw)
		if err != nil {
			break
		}
		g.tokens = n + 8*(1+len(calls))
		if !accept(g) {
			slices.Reverse(result)
			return result
		}
	}
	for i := len(prior) - 1; i >= 0; i-- {
		g := prior[i]
		g.rank += occurrences[g.anchor]
		if !accept(g) {
			break
		}
	}
	slices.Reverse(result)
	return result
}

func historyBoundary(ms []gjson.Result) int {
	idx := -1
	for i, m := range ms {
		if m.Get("role").String() == "user" && strings.HasPrefix(m.Get("content").String(), "[Conversation summary]\n") {
			if idx != -1 {
				return -1
			}
			idx = i
		}
	}
	return idx
}

func (h historyRequest) prepare(body []byte, compact bool, routeKey, callerKey string) ([]byte, []historyGroup) {
	if h.store == nil || (!compact && h.previous == "") {
		return body, nil
	}
	ms := gjson.GetBytes(body, "messages").Array()
	boundary := -1
	var prior []historyGroup
	if h.previous != "" {
		// prepareCompaction has authenticated the envelope before this lookup.
		boundary = historyBoundary(ms)
		if boundary < 0 {
			return body, nil
		}
		prior = h.loadHistory()
	}
	if compact {
		// The last user message is the bridge's summary instruction. The previous
		// summary represents the old tail: don't bill or count it a second time.
		if boundary+1 >= len(ms) {
			return body, nil
		}
		return body, selectHistory(ms[boundary+1:len(ms)-1], prior, h.budget, routeKey, callerKey)
	}
	if len(prior) == 0 {
		return body, nil
	}
	return restoreHistory(body, ms, boundary, prior, h.budget), nil
}

func restoreHistory(body []byte, ms []gjson.Result, boundary int, groups []historyGroup, budget int) []byte {
	existing := make(map[string]bool)
	anchors := make(map[[32]byte][]int)
	for i, m := range ms {
		if m.Get("role").String() == "user" && i < boundary {
			key := historyAnchor(m)
			anchors[key] = append(anchors[key], i+1)
		}
		for _, call := range m.Get("tool_calls").Array() {
			existing[call.Get("id").String()] = true
		}
		if m.Get("role").String() == "assistant" {
			existing[m.Raw] = true
		}
	}
	// If Desktop already sent the same call, prefer the client's complete group.
	inserts := make([][]string, boundary+1)
	pos := boundary
	for i := len(groups) - 1; i >= 0; i-- {
		g := groups[i]
		if existing[g.raw] || slices.ContainsFunc(g.ids, func(id string) bool { return existing[id] }) {
			continue
		}
		if g.tokens > budget {
			break
		}
		budget -= g.tokens
		matches := anchors[g.anchor]
		if n := len(matches) - 1 - g.rank; n >= 0 && matches[n] <= pos {
			pos = matches[n]
		}
		inserts[pos] = append(inserts[pos], g.raw)
	}
	var joined strings.Builder
	joined.WriteByte('[')
	for i, m := range ms {
		if i > 0 {
			joined.WriteByte(',')
		}
		if i <= boundary {
			for j := len(inserts[i]) - 1; j >= 0; j-- {
				joined.WriteString(inserts[i][j])
				joined.WriteByte(',')
			}
		}
		joined.WriteString(m.Raw)
	}
	joined.WriteByte(']')
	if !json.Valid([]byte(joined.String())) {
		return body
	}
	merged, err := sjson.SetRawBytes(body, "messages", []byte(joined.String()))
	if err != nil || len(merged) > maxBody || validateChat(merged) != nil {
		return body
	}
	return merged
}
