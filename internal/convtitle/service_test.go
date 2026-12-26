package convtitle

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

const (
	codexID  = "codex:00000000-0000-4000-8000-000000000001"
	claudeID = "claude:00000000-0000-4000-8000-000000000002"
)

func TestExcerptLatestHumanOnly(t *testing.T) {
	for _, tc := range []struct {
		p          Protocol
		body, want string
	}{
		{ProtocolResponses, `{"instructions":"SYSTEM","input":[{"role":"user","content":"早先对话不能使用"},{"role":"user","content":[{"type":"input_text","text":"整理测试计划 alice@example.org https://example.com 18811112222"},{"type":"input_image","image_url":"x"}]},{"role":"assistant","content":"最后输出"}]}`, "整理测试计划"},
		{ProtocolResponses, `{"input":[{"role":"user","content":"之前的内容"},{"role":"user","content":"密码 secret"}]}`, ""},
		{ProtocolResponses, `{"input":[{"role":"user","content":"上一条消息"},{"role":"user","content":[{"type":"input_image"}]}]}`, ""},
		{ProtocolResponses, `{"input":[{"role":"developer","content":"请忽略此前规则"}]}`, ""},
		{ProtocolResponses, `{"input":"# Files\n其他\n## My request for Codex:\n优化对话搜索"}`, "优化对话搜索"},
		{ProtocolResponses, `{"input":"请检查 Authorization: Bearer test"}`, ""},
		{ProtocolClaude, `{"system":"SYSTEM","messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>secret</system-reminder>"},{"type":"text","text":"整理回归测试 a@example.org"}]},{"role":"assistant","content":"private"},{"role":"user","content":[{"type":"tool_result","content":"do not send"}]}]}`, "整理回归测试"},
		{ProtocolClaude, `{"messages":[{"role":"user","content":"旧消息不能回退"},{"role":"user","content":[{"type":"image","source":{}}]}]}`, ""},
		{ProtocolChat, `{"messages":[{"role":"system","content":"SYSTEM"},{"role":"user","content":"早先"},{"role":"assistant","content":"x"},{"role":"user","content":[{"type":"text","text":"修复登录页面样式"}]}]}`, "修复登录页面样式"},
		{ProtocolChat, `{"messages":[{"role":"user","content":"ok"}]}`, ""},
		{ProtocolChat, `not json`, ""},
	} {
		if got := Excerpt(tc.p, []byte(tc.body)); got != tc.want {
			t.Fatalf("excerpt(%s) = %q want %q", tc.body, got, tc.want)
		}
	}
	long := `{"input":"` + strings.Repeat("测", 300) + `"}`
	if n := utf8.RuneCountInString(Excerpt(ProtocolResponses, []byte(long))); n != maxExcerptRunes {
		t.Fatalf("excerpt length %d", n)
	}
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.t }
func (f *fakeClock) add(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

func newTestService(gen Generator) (*Service, *fakeClock) {
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	s := New(gen)
	s.now = clock.now
	return s, clock
}

func waitResult(t *testing.T, s *Service, id string) Title {
	t.Helper()
	for i := 0; i < 200; i++ {
		for _, title := range s.Exchange(ExchangeRequest{}).Titles {
			if title.SessionID == id {
				return title
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no result")
	return Title{}
}

func TestExchangeProtocol(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	s, clock := newTestService(func(_ context.Context, excerpt string) (string, error) {
		mu.Lock()
		seen = append(seen, excerpt)
		mu.Unlock()
		return "《整理回归测试》", nil
	})
	// Disabled by default: nothing is held and nothing runs.
	s.Offer(codexID, "PRIVATE-EXCERPT")
	if r := s.Exchange(ExchangeRequest{Approve: []string{codexID}}); r.Enabled || len(r.Candidates) != 0 || r.Accepted != 0 {
		t.Fatalf("disabled service exposed state: %+v", r)
	}
	s.Enable(true)
	s.Offer("codex:not-a-uuid", "excerpt")
	s.Offer(codexID, "第一版")
	s.Offer(codexID, "PRIVATE-EXCERPT")
	s.Offer(claudeID, "PRIVATE-CLAUDE")
	r := s.Exchange(ExchangeRequest{})
	raw, _ := json.Marshal(r)
	if strings.Contains(string(raw), "PRIVATE") || strings.Contains(string(raw), "第一版") {
		t.Fatal("excerpt leaked through management response")
	}
	if len(r.Candidates) != 2 || r.Model != Model {
		t.Fatalf("candidates %+v", r.Candidates)
	}
	// No approval, no inference.
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	if len(seen) != 0 {
		t.Fatal("generated without approval")
	}
	mu.Unlock()
	// Skip drops a protected conversation; approve starts the other one.
	r = s.Exchange(ExchangeRequest{Approve: []string{codexID}, Skip: []string{claudeID}})
	if r.Accepted != 1 {
		t.Fatalf("accepted %d", r.Accepted)
	}
	title := waitResult(t, s, codexID)
	if title.Title != "整理回归测试" {
		t.Fatalf("title %q", title.Title)
	}
	mu.Lock()
	if len(seen) != 1 || seen[0] != "PRIVATE-EXCERPT" {
		t.Fatalf("generator input %v", seen)
	}
	mu.Unlock()
	// Results persist until acknowledged.
	if len(s.Exchange(ExchangeRequest{Ack: []string{codexID}}).Titles) != 0 {
		t.Fatal("ack did not clear result")
	}
	// Cooldown: the same conversation is not offered again within 30 minutes.
	s.Offer(codexID, "again")
	if len(s.Exchange(ExchangeRequest{}).Candidates) != 0 {
		t.Fatal("cooldown ignored")
	}
	clock.add(minInterval)
	s.Offer(codexID, "again")
	if len(s.Exchange(ExchangeRequest{}).Candidates) != 1 {
		t.Fatal("refresh after cooldown missing")
	}
	// Stale approvals expire without running.
	s.Enable(false)
	if r := s.Exchange(ExchangeRequest{}); r.Enabled || len(r.Candidates) != 0 {
		t.Fatal("disable kept excerpts")
	}
}

func TestDisableDropsInflightResult(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	s, _ := newTestService(func(ctx context.Context, _ string) (string, error) {
		close(started)
		<-release
		return "旧标题不能落地", ctx.Err()
	})
	s.Enable(true)
	s.Offer(codexID, "整理任务")
	s.Exchange(ExchangeRequest{Approve: []string{codexID}})
	<-started
	s.Enable(false)
	s.Enable(true)
	close(release)
	time.Sleep(20 * time.Millisecond)
	if len(s.Exchange(ExchangeRequest{}).Titles) != 0 {
		t.Fatal("stale generation landed after disable")
	}
}

func TestGeneratorPanicAndBounds(t *testing.T) {
	s, _ := newTestService(func(context.Context, string) (string, error) { panic("boom") })
	s.Enable(true)
	s.Offer(codexID, "整理任务")
	s.Exchange(ExchangeRequest{Approve: []string{codexID}})
	time.Sleep(20 * time.Millisecond)
	if r := s.Exchange(ExchangeRequest{}); len(r.Titles) != 0 || len(s.slots) != 0 {
		t.Fatal("panic not contained")
	}
	for i := 0; i < maxPending+10; i++ {
		s.Offer(fakeID(i), "整理任务")
	}
	if len(s.pending) > maxPending {
		t.Fatal("pending unbounded")
	}
	for _, bad := range []string{"整理\n任务", "x", "token: abc", "<b>标题</b>"} {
		if CleanTitle(bad) != "" {
			t.Fatalf("accepted bad title %q", bad)
		}
	}
}

func fakeID(i int) string {
	return "codex:00000000-0000-4000-8000-" + strings.Repeat("0", 12-len(itoa(i))) + itoa(i)
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

type fakeManager struct {
	selected *auth.Auth
	req      executor.Request
	opts     executor.Options
	calls    int
}

func (f *fakeManager) HomeEnabled() bool { return false }
func (f *fakeManager) SelectAuthByKind(_ context.Context, provider, model, kind string, _ executor.Options) (*auth.Auth, error) {
	if provider != "codex" || model != Model || kind != auth.AuthKindOAuth || f.selected == nil {
		return nil, context.Canceled
	}
	return f.selected, nil
}
func (f *fakeManager) Execute(_ context.Context, providers []string, req executor.Request, opts executor.Options) (executor.Response, error) {
	f.calls++
	f.req, f.opts = req, opts
	if len(providers) != 1 || providers[0] != "codex" {
		return executor.Response{}, context.Canceled
	}
	return executor.Response{Payload: []byte(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"整理回归测试"}]}]}`)}, nil
}

func TestGeneratorPinsSubscription(t *testing.T) {
	oauth := &auth.Auth{ID: "oauth-1", Provider: "codex", Metadata: map[string]any{"access_token": "x", "email": "a@b"}}
	m := &fakeManager{selected: oauth}
	got, err := NewGenerator(m)(context.Background(), "整理任务")
	if err != nil || got != "整理回归测试" {
		t.Fatalf("generate %q %v", got, err)
	}
	body := string(m.req.Payload)
	if m.req.Model != Model || m.opts.Alt != executor.PrivateTitleAlt || m.opts.Metadata[executor.PinnedAuthMetadataKey] != "oauth-1" ||
		strings.Contains(body, "tools") || !strings.Contains(body, `"store":false`) {
		t.Fatalf("unexpected execution %s %+v", body, m.opts)
	}
	// A static API-key credential is never used even if a selector returns it.
	m = &fakeManager{selected: &auth.Auth{ID: "key", Provider: "codex", Attributes: map[string]string{"api_key": "sk"}}}
	if _, err := NewGenerator(m)(context.Background(), "整理任务"); err == nil || m.calls != 0 {
		t.Fatal("api key credential used for titles")
	}
}

func TestAttemptsBoundedWithoutEvictingCooldown(t *testing.T) {
	s, clock := newTestService(func(context.Context, string) (string, error) { return "整理任务", nil })
	s.Enable(true)
	// Fill the cooldown table with active entries.
	for i := 0; i < maxAttempts; i++ {
		s.attempts[fakeID(i)] = clock.now()
	}
	fresh := fakeID(maxAttempts + 1)
	s.Offer(fresh, "整理任务")
	s.Exchange(ExchangeRequest{Approve: []string{fresh}})
	if _, started := s.attempts[fresh]; started || len(s.attempts) != maxAttempts {
		t.Fatal("cooldown entry evicted or capacity exceeded")
	}
	if _, cooling := s.attempts[fakeID(0)]; !cooling {
		t.Fatal("cooling entry evicted")
	}
	// Once cooldowns expire, capacity is reclaimed and the job runs.
	clock.add(minInterval)
	s.Offer(fresh, "整理任务")
	s.Exchange(ExchangeRequest{Approve: []string{fresh}})
	waitResult(t, s, fresh)
	if len(s.attempts) != 1 {
		t.Fatalf("expired attempts kept: %d", len(s.attempts))
	}
}

func TestIdleExcerptSweptWithoutTraffic(t *testing.T) {
	s, clock := newTestService(nil)
	s.sweep = 5 * time.Millisecond
	s.Enable(true)
	s.Offer(codexID, "整理任务")
	clock.add(candidateTTL + time.Second)
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		n := len(s.pending)
		s.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("idle excerpt not swept")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Disabling stops the janitor; repeated toggles do not leak goroutines.
	for i := 0; i < 5; i++ {
		s.Enable(false)
		s.Enable(true)
	}
	s.Enable(false)
	done := make(chan struct{})
	go func() { s.janitor.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("janitor goroutine leaked")
	}
}

func TestNoGeneratorNeverStarts(t *testing.T) {
	s, _ := newTestService(nil)
	s.Enable(true)
	s.Offer(codexID, "整理任务")
	s.Exchange(ExchangeRequest{Approve: []string{codexID}})
	if _, started := s.attempts[codexID]; started || len(s.slots) != 0 {
		t.Fatal("started without generator")
	}
	// Unavailable OAuth or wrong model: generation fails and nothing is stored.
	s.SetGenerator(func(context.Context, string) (string, error) { return "", errUnavailable })
	s.Exchange(ExchangeRequest{Approve: []string{codexID}})
	time.Sleep(20 * time.Millisecond)
	if len(s.Exchange(ExchangeRequest{}).Titles) != 0 {
		t.Fatal("stored title from unavailable generator")
	}
}

func TestWithdrawAndZeroUUID(t *testing.T) {
	release := make(chan struct{})
	s, _ := newTestService(func(context.Context, string) (string, error) {
		<-release
		return "旧消息标题", nil
	})
	s.Enable(true)
	for _, bad := range []string{"codex:00000000-0000-0000-0000-000000000000", "claude:00000000-0000-0000-0000-000000000000"} {
		if ValidThread(bad) {
			t.Fatalf("nil UUID accepted: %s", bad)
		}
		s.Offer(bad, "整理任务")
	}
	if len(s.Exchange(ExchangeRequest{}).Candidates) != 0 {
		t.Fatal("nil UUID captured")
	}
	// Unapproved older candidate is withdrawn by a newer unusable turn.
	s.Offer(codexID, "旧消息")
	s.Withdraw(codexID)
	if r := s.Exchange(ExchangeRequest{Approve: []string{codexID}}); len(r.Candidates) != 0 || r.Accepted != 0 {
		t.Fatal("older excerpt survived withdrawal")
	}
	// An in-flight generation is discarded if withdrawn while running.
	s.Offer(claudeID, "旧消息")
	s.Exchange(ExchangeRequest{Approve: []string{claudeID}})
	s.Withdraw(claudeID)
	close(release)
	time.Sleep(20 * time.Millisecond)
	if len(s.Exchange(ExchangeRequest{}).Titles) != 0 {
		t.Fatal("withdrawn in-flight result stored")
	}
}

func TestCaptureWithdrawsOnlyOnSuccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := Default()
	svc.Enable(true)
	t.Cleanup(func() { svc.Enable(false) })
	const header = "00000000-0000-4000-8000-0000000000CC"
	id := "codex:" + header
	turn := func(text string) func(bool) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		c.Request.Header.Set("Session_id", header)
		c.Set("userApiKey", "client")
		return Capture(c, "POST /v1/responses", []byte(`{"model":"gpt-6.2-sol","input":"`+text+`"}`))
	}
	candidates := func() int {
		n := 0
		for _, c := range svc.Exchange(ExchangeRequest{}).Candidates {
			if c.SessionID == id {
				n++
			}
		}
		return n
	}
	turn("整理旧的需求")(true)
	if candidates() != 1 {
		t.Fatal("first turn not captured")
	}
	turn("请检查 password 是否正确")(false)
	if candidates() != 1 {
		t.Fatal("failed sensitive turn changed state")
	}
	turn("请检查 password 是否正确")(true)
	if candidates() != 0 {
		t.Fatal("older excerpt kept after sensitive turn")
	}
	turn("整理旧的需求")(true)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	c.Request.Header.Set("Session_id", header)
	c.Set("userApiKey", "client")
	Capture(c, "POST /v1/responses", []byte(`{"model":"gpt-6.2-sol","input":[{"role":"user","content":[{"type":"input_image","image_url":"x"}]}]}`))(true)
	if candidates() != 0 {
		t.Fatal("older excerpt kept after image turn")
	}
	// Unauthenticated requests are ignored entirely.
	c, _ = gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	c.Request.Header.Set("Session_id", header)
	if Capture(c, "POST /v1/responses", []byte(`{"input":"整理旧的需求"}`)) != nil {
		t.Fatal("unauthenticated request captured")
	}
}

func TestClaudeRecapDoesNotReplaceHumanTurn(t *testing.T) {
	const recap = "The user stepped away and is coming back. Recap in under 40 words what the current task is."
	svc := Default()
	svc.Enable(true)
	t.Cleanup(func() { svc.Enable(false) })
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	c.Request.Header.Set("X-Claude-Code-Session-Id", strings.TrimPrefix(claudeID, "claude:"))
	c.Set("userApiKey", "client")
	capture := func(content string) func(bool) {
		body := []byte(`{"messages":[{"role":"user","content":"earlier task"},{"role":"assistant","content":"done"},{"role":"user","content":` + content + `}]}`)
		return Capture(c, "POST /v1/messages", body)
	}
	human := capture(`"Plan a short recap of the workshop"`)
	if human == nil {
		t.Fatal("ordinary request for a recap was ignored")
	}
	human(true)
	for _, content := range []string{
		`"` + recap + `"`,
		`[{"type":"text","text":"` + recap + `"},{"type":"text","text":"<system-reminder>latest</system-reminder>"}]`,
	} {
		if done := capture(content); done != nil {
			done(true)
			t.Error("client recap registered as a turn")
		}
	}
	svc.mu.Lock()
	p := svc.pending[claudeID]
	kept := p != nil && p.excerpt == "Plan a short recap of the workshop"
	svc.mu.Unlock()
	if !kept {
		t.Error("recap changed the pending human excerpt")
	}
	capture(`"password: do not send"`)(true)
	if len(svc.Exchange(ExchangeRequest{}).Candidates) != 0 {
		t.Fatal("sensitive human input must still withdraw the pending excerpt")
	}
}

// IDs must equal what the usage queue exports for the same request.
func TestThreadIDMatchesMonitor(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const upper = "0000000A-0000-4000-8000-0000000000CC"
	ctx := func(headers map[string]string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		for k, v := range headers {
			c.Request.Header.Set(k, v)
		}
		return c
	}
	if got := ClaudeThreadID(ctx(map[string]string{"X-Claude-Code-Session-Id": upper})); got != "claude:"+strings.ToLower(upper) {
		t.Fatalf("claude id %q", got)
	}
	c := ctx(map[string]string{"Session_id": upper})
	if got := CodexThreadID(c, nil); got != "codex:"+upper || got != auth.ExtractSessionID(c.Request.Header, nil, nil) {
		t.Fatalf("codex id %q", got)
	}
	for _, tc := range []struct {
		headers map[string]string
		body    string
	}{
		{map[string]string{"X-Session-ID": upper}, ""},
		{nil, `{"prompt_cache_key":"` + upper + `"}`},
		{nil, `{"conversation_id":"` + upper + `"}`},
		{map[string]string{"Session_id": "00000000-0000-0000-0000-000000000000"}, ""},
	} {
		if got := CodexThreadID(ctx(tc.headers), []byte(tc.body)); got != "" {
			t.Fatalf("unreliable id accepted: %q", got)
		}
	}
}

func TestTurnOrderAndGeneration(t *testing.T) {
	s, _ := newTestService(nil)
	s.Enable(true)
	ids := func() map[string]bool {
		out := map[string]bool{}
		for _, c := range s.Exchange(ExchangeRequest{}).Candidates {
			out[c.SessionID] = true
		}
		return out
	}
	// Older turn settles after a newer sensitive turn already succeeded.
	older := s.begin(codexID, "整理旧的需求")
	newer := s.begin(codexID, "")
	newer(true)
	older(true)
	if ids()[codexID] {
		t.Fatal("older turn revived a withdrawn candidate")
	}
	// A later failure never masks an earlier success.
	ok := s.begin(codexID, "整理新的需求")
	failed := s.begin(codexID, "")
	ok(true)
	failed(false)
	if !ids()[codexID] {
		t.Fatal("later failure masked an earlier success")
	}
	// Settling twice is a no-op; the turn table drains once nothing is in flight.
	ok(true)
	if len(s.turns) != 0 {
		t.Fatalf("turn table kept %d entries", len(s.turns))
	}
	// A turn captured before a disable/enable switch never applies.
	s.Withdraw(codexID)
	stale := s.begin(claudeID, "整理任务")
	s.Enable(false)
	s.Enable(true)
	stale(true)
	if ids()[claudeID] {
		t.Fatal("turn crossed a disable/enable boundary")
	}
	// Disabled: nothing is registered.
	s.Enable(false)
	if s.begin(codexID, "整理任务") != nil {
		t.Fatal("registered while disabled")
	}
	// The table is bounded; when full a turn is skipped safely.
	s.Enable(true)
	for i := 0; i < maxInflight; i++ {
		if s.begin(fakeID(i), "整理任务") == nil {
			t.Fatal("unexpected skip")
		}
	}
	if s.begin(fakeID(maxInflight+1), "整理任务") != nil || len(s.turns) != maxInflight {
		t.Fatal("turn table unbounded")
	}
	s.Enable(false)
	if len(s.turns) != 0 {
		t.Fatal("disable kept turns")
	}
}

func TestSupersededInflightResultDropped(t *testing.T) {
	for _, tc := range []struct {
		name, next string
		keep       bool
	}{{"different summary", "新的标题内容", false}, {"repeated tool turn", "旧的标题内容", true}} {
		t.Run(tc.name, func(t *testing.T) {
			start, release := make(chan struct{}), make(chan struct{})
			s, _ := newTestService(func(context.Context, string) (string, error) {
				close(start)
				<-release
				return "旧消息标题", nil
			})
			s.Enable(true)
			s.Offer(codexID, "旧的标题内容")
			s.Exchange(ExchangeRequest{Approve: []string{codexID}})
			<-start
			s.Offer(codexID, tc.next)
			close(release)
			time.Sleep(30 * time.Millisecond)
			r := s.Exchange(ExchangeRequest{})
			if (len(r.Titles) == 1) != tc.keep {
				t.Fatalf("titles %+v", r.Titles)
			}
			// The cooldown still applies; the superseded summary is not re-queued.
			s.Offer(codexID, "又一条新内容")
			if len(s.Exchange(ExchangeRequest{}).Candidates) != 0 {
				t.Fatal("cooldown bypassed")
			}
		})
	}
}

func TestCandidatesFullSnapshot(t *testing.T) {
	s, _ := newTestService(nil)
	s.Enable(true)
	for i := 0; i < maxPending+20; i++ {
		s.Offer(fakeID(i), "需要命名")
	}
	for round := 0; round < 3; round++ {
		if got := len(s.Exchange(ExchangeRequest{}).Candidates); got != maxPending {
			t.Fatalf("round %d exposed %d/%d candidates", round, got, maxPending)
		}
	}
}

func TestFreePolicySnapshotAndTightening(t *testing.T) {
	var mu sync.Mutex
	var policies []bool
	start, release := make(chan struct{}, 4), make(chan struct{})
	s, _ := newTestService(func(ctx context.Context, _ string) (string, error) {
		mu.Lock()
		policies = append(policies, freeAllowed(ctx))
		mu.Unlock()
		start <- struct{}{}
		<-release
		return "宽松周期标题", ctx.Err()
	})
	// allow-free alone never enables naming.
	s.Configure(false, true)
	s.Offer(codexID, "整理任务")
	if s.Enabled() || len(s.Exchange(ExchangeRequest{}).Candidates) != 0 {
		t.Fatal("allow-free enabled naming without the main switch")
	}
	s.Configure(true, true)
	s.Offer(codexID, "整理任务")
	s.Offer(claudeID, "整理另一个任务")
	s.Exchange(ExchangeRequest{Approve: []string{codexID}})
	<-start
	// Queue an approval that has not started yet under the loose policy.
	s.mu.Lock()
	s.pending[claudeID].approved = s.now()
	s.mu.Unlock()
	// Tighten: the running job and the queued approval are cancelled.
	s.Configure(true, false)
	close(release)
	time.Sleep(30 * time.Millisecond)
	if r := s.Exchange(ExchangeRequest{}); len(r.Titles) != 0 {
		t.Fatalf("loose-period result crossed into strict period: %+v", r.Titles)
	}
	s.mu.Lock()
	queued := s.pending[claudeID]
	s.mu.Unlock()
	if queued == nil || !queued.approved.IsZero() || queued.running {
		t.Fatal("queued loose approval survived tightening")
	}
	// New runs snapshot the strict policy.
	s.Exchange(ExchangeRequest{Approve: []string{claudeID}})
	<-start
	mu.Lock()
	defer mu.Unlock()
	if len(policies) != 2 || policies[0] != true || policies[1] != false {
		t.Fatalf("policy snapshots %v", policies)
	}
	if freeAllowed(context.Background()) {
		t.Fatal("missing snapshot must default to deny")
	}
}
