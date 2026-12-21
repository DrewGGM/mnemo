package policy

import (
	"math"
	"time"
)

// FactStats is what the decay of an active fact depends on.
type FactStats struct {
	Importance      float64
	LastConfirmedAt time.Time
	AccessCount     int
}

// Policy is how facts decay: their score halves every HalfLifeDays, and a
// fact whose score is under Threshold is archived once its last
// confirmation is more than MinAgeDays old.
type Policy struct {
	HalfLifeDays, Threshold float64
	MinAgeDays              int
}

// DefaultPolicy is the decay of a subject whose policy sets none of its
// values (docs/architecture.md §9).
func DefaultPolicy() Policy {
	return Policy{HalfLifeDays: 90, Threshold: 0.05, MinAgeDays: 30}
}

// DecayScore is importance × 0.5^(age / HalfLifeDays) × (1 + ln(1 +
// access_count)), where age is the days since the fact was last confirmed
// at now (FR-15).
func DecayScore(s FactStats, now time.Time, p Policy) float64 {
	age := now.Sub(s.LastConfirmedAt).Hours() / 24
	return s.Importance * math.Pow(0.5, age/p.HalfLifeDays) * (1 + math.Log1p(float64(s.AccessCount)))
}

// Decayed reports whether the fact is to archive at now: its score is under
// the threshold and its last confirmation older than MinAgeDays.
func Decayed(s FactStats, now time.Time, p Policy) bool {
	minAge := time.Duration(p.MinAgeDays) * 24 * time.Hour
	return now.Sub(s.LastConfirmedAt) > minAge && DecayScore(s, now, p) < p.Threshold
}
