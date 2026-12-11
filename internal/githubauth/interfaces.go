// Package githubauth implements a per-worker in-memory GitHub App
// Installation Access Token manager with RS256 JWT minting, singleflight
// deduplication, proactive refresh, and bounded 401 retry (FR-03, ADR-005, T-03).
package githubauth

import "context"

// TokenManager mints and caches short-lived GitHub App Installation Access
// Tokens in worker process memory.
type TokenManager interface {
	// Token returns a valid Installation Access Token for installationID,
	// serving from memory when the remaining TTL is at least the configured
	// refresh margin and coalescing concurrent exchanges via singleflight.
	Token(ctx context.Context, installationID int64) (string, error)

	// Invalidate evicts any cached token for installationID, increments its
	// generation so in-flight pre-invalidation exchanges cannot repopulate the
	// cache, and forgets any active singleflight key so subsequent calls mint a
	// fresh token.
	Invalidate(installationID int64)
}

var _ TokenManager = (*Manager)(nil)
