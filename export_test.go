//go:build integration

package mnemo

import (
	"time"

	"github.com/DrewGGM/mnemo/internal/provider"
)

// SetRerankClock replaces, for a test, the 1.5 s limit of the reranker
// calls of m and the clock of its circuit breaker.
func SetRerankClock(m *Memory, timeout time.Duration, now func() time.Time) {
	m.rerankTimeout = timeout
	m.rerankBreaker = provider.NewBreaker(now)
}
