package searcher

import "context"

// Counter is optionally implemented by searchers that can report exact indexed
// node counts directly without relying solely on build-time counters.
type Counter interface {
	Count(ctx context.Context) (int64, error)
	CountByPrefix(ctx context.Context, prefix string) (int64, error)
}
