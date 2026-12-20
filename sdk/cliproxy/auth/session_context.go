package auth

import (
	"context"

	coreusage "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

// WithSessionID stores id (the session identifier resolved via
// ExtractSessionID) on ctx for downstream usage-sink consumption
// (see internal/usage.RequestStatistics.Record and
// SessionAggregateForAuthIndex). An empty id is a no-op: it deliberately
// leaves any previously-stored value on ctx untouched rather than clobbering
// it with an empty string, and it never fabricates a placeholder id for a
// request ExtractSessionID could not classify into any session -- matching
// the "unknown is not a number" contract already used elsewhere in this
// package (see buildAccountSchedulingView's doc comment).
func WithSessionID(ctx context.Context, id string) context.Context {
	return coreusage.WithSessionID(ctx, id)
}

// SessionIDFromContext returns the session identifier stored on ctx by
// WithSessionID, or "" if none was set. An empty return is a legitimate,
// expected value -- it means the originating request could not be classified
// into any session (see ExtractSessionID's fallback chain) -- and callers
// must not coerce it into a synthetic/shared bucket.
func SessionIDFromContext(ctx context.Context) string {
	return coreusage.SessionIDFromContext(ctx)
}
