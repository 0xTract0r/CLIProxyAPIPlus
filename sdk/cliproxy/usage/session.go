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
