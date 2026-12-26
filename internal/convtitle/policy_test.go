package convtitle

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestTitlePolicyExplicitFallback(t *testing.T) {
	primary := Target{"codex", Model}
	secondary := Target{"gemini", "flash"}
	for _, tc := range []struct {
		name    string
		enable  bool
		failure error
		want    int
	}{
		{"success", true, nil, 1}, {"off", false, errRetryable, 1}, {"expired", true, routeStatus(401), 2},
		{"quota", true, routeStatus(429), 2}, {"outage", true, routeStatus(503), 2},
		{"invalid", true, routeStatus(400), 1}, {"denied", true, routeStatus(403), 1}, {"cancelled", true, context.Canceled, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []Target
			got := safeGenerate(context.Background(), func(ctx context.Context, excerpt string) (string, error) {
				target := ctx.Value(targetKey{}).(Target)
				calls = append(calls, target)
				if excerpt != "周末图书馆活动" {
					t.Fatal("wrong excerpt")
				}
				if target == primary {
					return "首选标题", tc.failure
				}
				return "备用标题", nil
			}, "周末图书馆活动", Policy{Primary: primary, Fallback: secondary, FallbackEnabled: tc.enable})
			if len(calls) != tc.want || calls[0] != primary || (tc.want == 2 && (calls[1] != secondary || got != "备用标题")) || (tc.failure != nil && tc.want == 1 && got != "") {
				t.Fatalf("wrong calls or title: %v %s", calls, got)
			}
		})
	}
}

func TestTitlePolicyRotationAndInterval(t *testing.T) {
	s, clock := newTestService(func(context.Context, string) (string, error) { return "测试标题", nil })
	defer s.Enable(false)
	s.Enable(true)
	s.Offer(codexID, "不要转发到新配置")
	cfg := &config.Config{ConversationTitles: true, ConversationTitleRouting: config.TitleRouting{Primary: config.TitleTarget{Provider: "claude", Model: "claude-demo"}, IntervalMinutes: 60}}
	s.ApplyConfig(cfg)
	call := ExchangeRequest{Approve: []string{codexID}}
	r := s.Exchange(call)
	if r.Accepted != 0 || r.PolicyVersion != 2 || r.Model != "claude-demo" || r.Provider != "claude" || r.IntervalMinutes != 60 {
		t.Fatalf("invalid new policy: %+v", r)
	}
	s.Offer(codexID, "活动摘要")
	if s.Exchange(call).Accepted != 1 {
		t.Fatal("missing job")
	}
	waitResult(t, s, codexID)
	clock.add(45 * time.Minute)
	s.Offer(codexID, "活动摘要")
	if s.Exchange(call).Accepted != 0 {
		t.Fatal("early generation")
	}
	clock.add(15 * time.Minute)
	s.Offer(codexID, "再次活动")
	if s.Exchange(call).Accepted != 1 {
		t.Fatal("cooldown did not expire")
	}
	cfg.ConversationTitleRouting.IntervalMinutes = 29
	s.ApplyConfig(cfg)
	if s.Enabled() {
		t.Fatal("unsafe interval remained enabled")
	}
}

func TestSupersededTitleCannotReachFallback(t *testing.T) {
	for _, withdraw := range []bool{false, true} {
		started := make(chan struct{})
		release := make(chan struct{})
		var calls int
		s, _ := newTestService(func(ctx context.Context, excerpt string) (string, error) {
			calls++
			if calls == 1 {
				close(started)
				<-release
				return "", routeStatus(429)
			}
			return "unexpected fallback", nil
		})
		s.ApplyConfig(&config.Config{ConversationTitles: true, ConversationTitleRouting: config.TitleRouting{
			Fallback: config.TitleTarget{Provider: "gemini", Model: "flash"}, FallbackEnabled: true,
		}})
		s.Offer(codexID, "previous excerpt")
		if s.Exchange(ExchangeRequest{Approve: []string{codexID}}).Accepted != 1 {
			t.Fatal("not approved")
		}
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("not started")
		}
		if withdraw {
			s.Withdraw(codexID)
		} else {
			s.Offer(codexID, "new excerpt")
		}
		close(release)
		// Wait for the service to remove the job under its lock.
		for i := 0; i < 1000; i++ {
			s.mu.Lock()
			idle := len(s.pending) == 0
			s.mu.Unlock()
			if idle {
				break
			}
			time.Sleep(time.Millisecond)
		}
		s.mu.Lock()
		if len(s.pending) != 0 {
			s.mu.Unlock()
			t.Fatal("job still active")
		}
		s.mu.Unlock()
		s.Enable(false)
		if calls != 1 {
			t.Errorf("withdraw=%v, stale excerpt sent to %d destinations", withdraw, calls)
		}
	}
}
