// Package convtitle names active conversations inside the gateway.
//
// Inbound handlers offer the latest human message of an authenticated,
// successful request. Only a scrubbed excerpt (<=160 runes) is held in
// memory, merged per conversation. A management client (CPAMP) polls the
// exchange endpoint: it learns candidate IDs, approves the ones it has
// reserved a cooldown slot for, and receives generated titles. Excerpts never
// leave this package except as the input of the selected internal model call.
package convtitle

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// Model is the backwards-compatible default title model.
	Model = "gpt-6-luna"

	maxPending    = 256
	maxInflight   = 1024
	maxAttempts   = 4096
	maxResults    = 256
	maxWorkers    = 2
	maxBatch      = 100
	candidateTTL  = 15 * time.Minute
	approvalTTL   = 2 * time.Minute
	resultTTL     = 30 * time.Minute
	minInterval   = 30 * time.Minute
	generateLimit = 60 * time.Second
	sweepInterval = time.Minute
)

// Same shape the usage queue exports, so monitor events and titles share one ID.
var threadID = regexp.MustCompile(`^(codex|claude):[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ValidThread reports whether id is a monitor thread ID with a non-nil UUID.
func ValidThread(id string) bool {
	if !threadID.MatchString(id) {
		return false
	}
	_, raw, _ := strings.Cut(id, ":")
	return strings.Trim(raw, "0-") != ""
}

// Generator produces a title for an excerpt. Implementations must not log or
// persist the excerpt.
type Generator func(ctx context.Context, excerpt string) (string, error)

type pending struct {
	excerpt  string
	seen     time.Time
	approved time.Time
	running  bool
	cancel   context.CancelFunc
	// stale marks a running job whose excerpt was replaced by a newer turn.
	stale bool
}

// turnState orders concurrent requests of one conversation. It only exists
// while at least one turn is in flight, so the table stays bounded.
type turnState struct {
	next     uint64 // last issued inbound sequence
	settled  uint64 // newest sequence that already succeeded
	inflight int
}

type result struct {
	title string
	at    time.Time
	gen   uint64
}

// Service holds bounded in-memory state. It is safe for concurrent use.
type Service struct {
	mu      sync.Mutex
	enabled bool
	// allowFree admits model-entitled Free OAuth accounts. Default false.
	allowFree bool
	policy    Policy
	gen       uint64
	pending   map[string]*pending
	results   map[string]result
	attempts  map[string]time.Time
	turns     map[string]*turnState
	slots     chan struct{}
	generate  Generator
	now       func() time.Time
	ctx       context.Context
	stop      context.CancelFunc
	sweep     time.Duration
	janitor   sync.WaitGroup
}

// New creates a disabled service. Generation requires both Enable(true) and a
// fresh approval from the management exchange.
func New(gen Generator) *Service {
	return &Service{
		policy:   Policy{Primary: Target{Provider: "codex", Model: Model}, IntervalMinutes: 30},
		pending:  make(map[string]*pending),
		results:  make(map[string]result),
		attempts: make(map[string]time.Time),
		turns:    make(map[string]*turnState),
		slots:    make(chan struct{}, maxWorkers),
		generate: gen,
		now:      time.Now,
		ctx:      context.Background(),
		stop:     func() {},
		sweep:    sweepInterval,
	}
}

var defaultService = New(nil)

// Default returns the process-wide service used by handlers and management.
func Default() *Service { return defaultService }

// SetGenerator installs the title generator. A nil generator never infers.
func (s *Service) SetGenerator(gen Generator) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.generate = gen
	s.mu.Unlock()
}

// Enable toggles the feature. Disabling drops every held excerpt at once.
func (s *Service) Enable(on bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configureLocked(on, s.allowFree, s.policy)
}

// Configure applies both switches atomically. Any policy change starts a new
// period: queued approvals, in-flight runs and unacknowledged results of the
// previous period are cancelled, so a run started under a looser account
// policy can never land under a stricter one.
func (s *Service) Configure(on, allowFree bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configureLocked(on, allowFree, s.policy)
}

// AllowFree reports whether Free OAuth accounts are admitted.
func (s *Service) AllowFree() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allowFree
}

func (s *Service) configureLocked(on, allowFree bool, policy Policy) {
	routeChanged := policy != s.policy
	if s.enabled == on && s.allowFree == allowFree && !routeChanged {
		return
	}
	policyChanged := s.enabled && on && s.allowFree != allowFree
	s.enabled, s.allowFree, s.policy = on, allowFree, policy
	s.gen++
	// Abort in-flight generations on every switch so a stale run never lands.
	s.stop()
	s.ctx, s.stop = context.WithCancel(context.Background())
	// Turns captured in an earlier period can never settle into this one.
	s.turns = make(map[string]*turnState)
	if routeChanged {
		s.pending = make(map[string]*pending)
		s.results = make(map[string]result)
	} else if policyChanged {
		// Keep held excerpts but drop approvals, runs and results tied to the
		// previous account policy; running jobs become stale.
		for id, p := range s.pending {
			if p.running {
				delete(s.pending, id)
				continue
			}
			p.approved = time.Time{}
		}
		s.results = make(map[string]result)
	}
	if !on {
		s.pending = make(map[string]*pending)
		s.results = make(map[string]result)
		return
	}
	// One janitor per enabled period; it exits when the period's context ends.
	s.janitor.Add(1)
	go s.sweepLoop(s.ctx, s.sweep)
}

// sweepLoop physically drops idle excerpts and expired state even when no
// traffic or management poll arrives.
func (s *Service) sweepLoop(ctx context.Context, every time.Duration) {
	defer s.janitor.Done()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			s.prune(s.now())
			s.mu.Unlock()
		}
	}
}

// Enabled reports the current switch state.
func (s *Service) Enabled() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enabled
}

// Offer records the latest excerpt for an active conversation. Callers must
// only offer authenticated requests that completed successfully.
func (s *Service) Offer(id, excerpt string) {
	if s == nil || !ValidThread(id) || excerpt == "" || utf8.RuneCountInString(excerpt) > maxExcerptRunes {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enabled {
		s.offerLocked(id, excerpt)
	}
}

// offerLocked stores excerpt for id. Caller holds s.mu.
func (s *Service) offerLocked(id, excerpt string) {
	now := s.now()
	if p, ok := s.pending[id]; ok {
		if p.running {
			// A newer, different summary supersedes the running job; its result
			// is dropped and the conversation waits for the normal cooldown.
			if p.excerpt != excerpt {
				p.stale = true
				p.cancel()
			}
			return
		}
		p.excerpt, p.seen = excerpt, now
		return
	}
	if at, ok := s.attempts[id]; ok && now.Sub(at) < time.Duration(s.policy.IntervalMinutes)*time.Minute {
		return
	}
	s.prune(now)
	if len(s.pending) >= maxPending {
		return
	}
	s.pending[id] = &pending{excerpt: excerpt, seen: now}
}

// Withdraw drops any held excerpt for id. A newer successful turn that is
// sensitive or unusable must never let an older message name the thread; an
// in-flight generation for id is discarded as well.
func (s *Service) Withdraw(id string) {
	if s == nil || !ValidThread(id) {
		return
	}
	s.mu.Lock()
	s.withdrawLocked(id)
	s.mu.Unlock()
}

// withdrawLocked drops held state for id. Caller holds s.mu.
func (s *Service) withdrawLocked(id string) {
	if p, ok := s.pending[id]; ok && p.running {
		p.stale = true
		p.cancel()
		return
	}
	delete(s.pending, id)
}

// begin registers an inbound turn for id in the current enabled period and
// returns its settle function. It returns nil when the feature is off or the
// bounded turn table is full (the turn is then simply not named).
func (s *Service) begin(id, excerpt string) func(success bool) {
	if s == nil || !ValidThread(id) || utf8.RuneCountInString(excerpt) > maxExcerptRunes {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.enabled {
		return nil
	}
	t, ok := s.turns[id]
	if !ok {
		if len(s.turns) >= maxInflight {
			return nil
		}
		t = &turnState{}
		s.turns[id] = t
	}
	t.next++
	t.inflight++
	seq, gen := t.next, s.gen
	done := false
	return func(success bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if done {
			return
		}
		done = true
		if gen != s.gen || s.turns[id] != t {
			// Captured before a disable/enable switch: never applies.
			return
		}
		t.inflight--
		// Only the newest successful turn may change state; a later failure
		// never masks an earlier success.
		if success && seq > t.settled {
			t.settled = seq
			if excerpt == "" {
				s.withdrawLocked(id)
			} else {
				s.offerLocked(id, excerpt)
			}
		}
		if t.inflight == 0 {
			delete(s.turns, id)
		}
	}
}

// prune drops expired state. Caller holds s.mu.
func (s *Service) prune(now time.Time) {
	for id, p := range s.pending {
		if !p.running && now.Sub(p.seen) > candidateTTL {
			delete(s.pending, id)
		}
	}
	for id, r := range s.results {
		if now.Sub(r.at) > resultTTL {
			delete(s.results, id)
		}
	}
	for id, at := range s.attempts {
		if now.Sub(at) >= time.Duration(s.policy.IntervalMinutes)*time.Minute {
			delete(s.attempts, id)
		}
	}
}

// Candidate is an ID waiting for management approval. No content is exposed.
type Candidate struct {
	SessionID  string `json:"session_id"`
	LastSeenMS int64  `json:"last_seen_ms"`
}

// Title is a generated result awaiting acknowledgement.
type Title struct {
	SessionID     string `json:"session_id"`
	Title         string `json:"title"`
	GeneratedAtMS int64  `json:"generated_at_ms"`
}

// ExchangeRequest is posted by the management client.
type ExchangeRequest struct {
	// Approve lists IDs the client has reserved a cooldown slot for and whose
	// title is missing or a refreshable automatic name.
	Approve []string `json:"approve"`
	// Skip lists IDs that are synced, manual, pinned or cooling down.
	Skip []string `json:"skip"`
	// Ack lists result IDs the client has stored.
	Ack []string `json:"ack"`
}

// ExchangeResponse carries only metadata and generated titles.
type ExchangeResponse struct {
	Enabled         bool        `json:"enabled"`
	PolicyVersion   int         `json:"policy_version"`
	Provider        string      `json:"provider"`
	IntervalMinutes int         `json:"interval_minutes"`
	Model           string      `json:"model"`
	Candidates      []Candidate `json:"candidates"`
	Titles          []Title     `json:"titles"`
	Accepted        int         `json:"accepted"`
}

// Exchange applies approvals, skips and acknowledgements and returns new
// candidates and pending results.
func (s *Service) Exchange(req ExchangeRequest) ExchangeResponse {
	resp := ExchangeResponse{Model: Model, Candidates: []Candidate{}, Titles: []Title{}}
	if s == nil {
		return resp
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	resp.Enabled = s.enabled
	resp.PolicyVersion = 2
	resp.Provider, resp.Model = s.policy.Primary.Provider, s.policy.Primary.Model
	resp.IntervalMinutes = s.policy.IntervalMinutes
	now := s.now()
	s.prune(now)
	for _, id := range limit(req.Ack) {
		delete(s.results, id)
	}
	for _, id := range limit(req.Skip) {
		if p, ok := s.pending[id]; ok && !p.running {
			delete(s.pending, id)
		}
	}
	if !s.enabled {
		return resp
	}
	for _, id := range limit(req.Approve) {
		p, ok := s.pending[id]
		if !ok || p.running {
			continue
		}
		if at, cooling := s.attempts[id]; cooling && now.Sub(at) < time.Duration(s.policy.IntervalMinutes)*time.Minute {
			delete(s.pending, id)
			continue
		}
		p.approved = now
		resp.Accepted++
	}
	s.dispatch(now)
	for id, p := range s.pending {
		if len(resp.Candidates) >= maxPending {
			break
		}
		if p.running || !p.approved.IsZero() {
			continue
		}
		resp.Candidates = append(resp.Candidates, Candidate{SessionID: id, LastSeenMS: p.seen.UnixMilli()})
	}
	for id, r := range s.results {
		if len(resp.Titles) >= maxBatch {
			break
		}
		if r.gen == s.gen {
			resp.Titles = append(resp.Titles, Title{SessionID: id, Title: r.title, GeneratedAtMS: r.at.UnixMilli()})
		}
	}
	return resp
}

// dispatch starts approved jobs within the worker bound. Caller holds s.mu.
func (s *Service) dispatch(now time.Time) {
	for id, p := range s.pending {
		if p.running || p.approved.IsZero() {
			continue
		}
		if now.Sub(p.approved) > approvalTTL {
			p.approved = time.Time{}
			continue
		}
		if s.generate == nil {
			return
		}
		if _, known := s.attempts[id]; !known && len(s.attempts) >= maxAttempts {
			// Never evict a cooling entry; skip until expired ones are gone.
			s.prune(now)
			if len(s.attempts) >= maxAttempts {
				return
			}
		}
		select {
		case s.slots <- struct{}{}:
		default:
			return
		}
		p.running = true
		s.attempts[id] = now
		// Cancelling one obsolete excerpt must not affect unrelated conversations.
		jobCtx, cancel := context.WithCancel(s.ctx)
		p.cancel = cancel
		go s.run(withFreePolicy(jobCtx, s.allowFree), id, p, s.gen, s.generate, s.policy)
	}
}

func (s *Service) run(parent context.Context, id string, p *pending, gen uint64, generate Generator, policy Policy) {
	defer func() { <-s.slots }()
	defer p.cancel()
	s.mu.Lock()
	excerpt := p.excerpt
	s.mu.Unlock()
	title := safeGenerate(parent, generate, excerpt, policy)
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.pending[id]
	if !ok || current != p {
		// Withdrawn or replaced while running: never store this result.
		return
	}
	delete(s.pending, id)
	if p.stale || title == "" || gen != s.gen || !s.enabled || len(s.results) >= maxResults {
		return
	}
	s.results[id] = result{title: title, at: s.now(), gen: gen}
}

// safeGenerate bounds one call in time and never lets a generator panic
// escape into the gateway.
func safeGenerate(parent context.Context, generate Generator, excerpt string, policy Policy) (title string) {
	if generate == nil || parent.Err() != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(parent, generateLimit)
	defer cancel()
	defer func() {
		if recover() != nil {
			title = ""
		}
	}()
	out, err := generate(WithTarget(ctx, policy.Primary), excerpt)
	// A response that fails validation must never cause another disclosure.
	if err != nil && policy.FallbackEnabled && ctx.Err() == nil && IsRetryable(err) {
		out, err = generate(WithTarget(ctx, policy.Fallback), excerpt)
	}
	if err != nil {
		return ""
	}
	return CleanTitle(out)
}

func limit(ids []string) []string {
	out := make([]string, 0, min(len(ids), maxBatch))
	for _, id := range ids {
		if len(out) == maxBatch {
			break
		}
		if ValidThread(id) {
			out = append(out, id)
		}
	}
	return out
}

// CleanTitle validates a model output. Invalid or sensitive titles are dropped.
func CleanTitle(raw string) string {
	title := strings.Trim(strings.TrimSpace(raw), "《》「」“”\"'。")
	n := utf8.RuneCountInString(title)
	if n < 2 || n > 36 || strings.ContainsAny(title, "\n\r<>{}") || sensitiveLine.MatchString(title) || privateToken.MatchString(title) {
		return ""
	}
	return title
}
