package usage

import (
	"context"
	"strings"
)

// sessionIDContextKey is shared by auth entry points and usage sinks without
// introducing an auth -> redisqueue -> auth dependency cycle.
type sessionIDContextKey struct{}

// WithSessionID carries an existing session ID to usage sinks. Empty IDs are ignored.
func WithSessionID(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionIDContextKey{}, id)
}

// SessionIDFromContext returns an empty string when no session was identified.
func SessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(sessionIDContextKey{}).(string)
	return strings.TrimSpace(id)
}

// Snapshot only the inbound Claude Code header. The affinity ID may be
// rewritten or derived from content and must not identify a monitor thread.
type claudeCodeThreadKey struct{}

func WithClaudeCodeThread(ctx context.Context, id string) context.Context {
	id = strings.TrimSpace(id)
	if len(id) != 36 {
		return ctx
	}
	return context.WithValue(ctx, claudeCodeThreadKey{}, id)
}

func ClaudeCodeThread(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(claudeCodeThreadKey{}).(string)
	return id
}
