//go:build integration

package httpapi

import "time"

// Stopped returns deps with the clock of its rate limiters stopped at at,
// so a test can empty a bucket over HTTP without it refilling.
func Stopped(deps Deps, at time.Time) Deps {
	deps.now = func() time.Time { return at }
	return deps
}

// WithExtractionWait returns deps with ?wait=true waiting at most d.
func WithExtractionWait(deps Deps, d time.Duration) Deps {
	deps.extractionWait = d
	return deps
}
