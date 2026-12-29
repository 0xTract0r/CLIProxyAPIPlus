package ccbridge

import (
	"crypto/sha256"
	"time"
)

// This is a bound on client retries, never a reason to issue another POST.
// Remember only digests of failed requests, scoped to a caller, route and
// explicit thread. A new task, a successful reply or a quiet period resets it.
type retryWindow struct {
	entries [128]retryEntry
	next    int
}
type retryEntry struct {
	key      [32]byte
	last     time.Time
	failures int
}

func (h *timingHistory) exhausted(key [32]byte, failed bool, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	w := &h.window
	for i := range w.entries {
		e := &w.entries[i]
		if e.failures == 0 || e.key != key {
			continue
		}
		if !failed || now.Sub(e.last) > 2*time.Minute {
			*e = retryEntry{}
			break
		}
		e.last = now
		e.failures++
		if e.failures >= 3 {
			*e = retryEntry{}
			return true
		}
		return false
	}
	if failed {
		w.entries[w.next] = retryEntry{key: key, last: now, failures: 1}
		w.next = (w.next + 1) % len(w.entries)
	}
	return false
}

func (b *Bridge) stopReplay(sid string, body []byte, failed bool) bool {
	if b.timings == nil || sid == "" {
		return false
	}
	hash := sha256.New()
	hash.Write(b.timingKey[:])
	hash.Write([]byte(b.scope + "\x00" + sid + "\x00"))
	hash.Write(body)
	var key [32]byte
	hash.Sum(key[:0])
	return b.timings.exhausted(key, failed, time.Now())
}
