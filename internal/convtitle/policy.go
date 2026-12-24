package convtitle

import (
	"context"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Policy is copied into each authorized job so configuration changes never
// change the recipient of an already captured excerpt.
type Policy struct {
	Primary         Target
	Fallback        Target
	FallbackEnabled bool
	IntervalMinutes int
}

func FromConfig(c config.TitleRouting) Policy {
	p := Policy{Primary: Target(c.Primary), Fallback: Target(c.Fallback), FallbackEnabled: c.FallbackEnabled, IntervalMinutes: c.IntervalMinutes}
	if p.Primary == (Target{}) {
		p.Primary = Target{Provider: "codex", Model: Model}
	}
	if p.IntervalMinutes == 0 {
		p.IntervalMinutes = int(minInterval / time.Minute)
	}
	return p
}

func (p Policy) Valid() bool {
	return p.Primary.Valid() && p.IntervalMinutes >= int(minInterval/time.Minute) && p.IntervalMinutes <= 1440 &&
		(p.Fallback == (Target{}) && !p.FallbackEnabled || p.Fallback.Valid() && p.Primary != p.Fallback)
}

func (s *Service) ApplyConfig(cfg *config.Config) {
	if cfg == nil || s == nil {
		return
	}
	policy := FromConfig(cfg.ConversationTitleRouting)
	on := cfg.ConversationTitles
	if !policy.Valid() {
		on = false
		policy = FromConfig(config.TitleRouting{})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configureLocked(on, cfg.ConversationTitlesAllowFree, policy)
}

// The caller supplies neither a prompt nor a user session. A probe exercises
// one destination even when automatic naming or fallback is off.
func (s *Service) Probe(ctx context.Context, t Target) bool {
	if s == nil || !t.Valid() || ctx.Err() != nil {
		return false
	}
	s.mu.Lock()
	generator, free := s.generate, s.allowFree
	s.mu.Unlock()
	select {
	case s.slots <- struct{}{}:
	default:
		return false
	}
	defer func() { <-s.slots }()
	return safeGenerate(withFreePolicy(ctx, free), generator, "整理城市图书馆周末阅读活动计划", Policy{Primary: t}) != ""
}
