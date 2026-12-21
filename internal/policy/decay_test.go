package policy

import (
	"math"
	"testing"
	"testing/quick"
	"time"
)

var now = time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

func daysAgo(d float64) time.Time { return now.Add(-time.Duration(d * 24 * float64(time.Hour))) }

func TestDecay_Formula(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct {
		stats FactStats
		want  float64
	}{
		{FactStats{Importance: 0.5, LastConfirmedAt: now}, 0.5},
		{FactStats{Importance: 0.5, LastConfirmedAt: daysAgo(90)}, 0.25},
		{FactStats{Importance: 0.8, LastConfirmedAt: daysAgo(180), AccessCount: 3}, 0.8 * 0.25 * (1 + math.Log(4))},
	}
	for _, c := range cases {
		if got := DecayScore(c.stats, now, p); math.Abs(got-c.want) > 1e-12 {
			t.Errorf("DecayScore(%+v) = %v, want %v", c.stats, got, c.want)
		}
	}
}

func TestDecay_Defaults(t *testing.T) {
	if p := DefaultPolicy(); p != (Policy{HalfLifeDays: 90, Threshold: 0.05, MinAgeDays: 30}) {
		t.Errorf("DefaultPolicy = %+v, want 90 days, 0.05 and 30 days", p)
	}
}

func TestDecay_DecayedNeedsLowScoreAndAge(t *testing.T) {
	p := Policy{HalfLifeDays: 10, Threshold: 0.1, MinAgeDays: 20}
	cases := []struct {
		name  string
		stats FactStats
		want  bool
	}{
		{"low score, old", FactStats{Importance: 0.5, LastConfirmedAt: daysAgo(31)}, true},
		{"low score, young", FactStats{Importance: 0.05, LastConfirmedAt: daysAgo(19)}, false},
		{"low score, exactly the minimum age", FactStats{Importance: 0.05, LastConfirmedAt: daysAgo(20)}, false},
		// 0.8 × 0.5^3 is 0.1 exactly.
		{"old, score at the threshold", FactStats{Importance: 0.8, LastConfirmedAt: daysAgo(30)}, false},
		{"old, accessed often", FactStats{Importance: 0.5, LastConfirmedAt: daysAgo(31), AccessCount: 1000}, false},
	}
	for _, c := range cases {
		if got := Decayed(c.stats, now, p); got != c.want {
			t.Errorf("%s: Decayed = %v (score %v), want %v", c.name, got, DecayScore(c.stats, now, p), c.want)
		}
	}
}

// stats builds the stats of a property from generated numbers.
func stats(importance uint8, age uint16, access uint8) FactStats {
	return FactStats{Importance: float64(importance%101) / 100, LastConfirmedAt: daysAgo(float64(age % 2000)), AccessCount: int(access)}
}

func TestProp_DecayDecreasesWithAge(t *testing.T) {
	p := DefaultPolicy()
	prop := func(importance uint8, age, more uint16, access uint8) bool {
		s := stats(importance, age, access)
		older := s
		older.LastConfirmedAt = s.LastConfirmedAt.Add(-time.Duration(more%500+1) * 24 * time.Hour)
		return DecayScore(older, now, p) <= DecayScore(s, now, p) &&
			(s.Importance == 0 || DecayScore(older, now, p) < DecayScore(s, now, p))
	}
	if err := quick.Check(prop, nil); err != nil {
		t.Error(err)
	}
}

func TestProp_DecayGrowsWithAccess(t *testing.T) {
	p := DefaultPolicy()
	prop := func(importance uint8, age uint16, access, more uint8) bool {
		s := stats(importance, age, access)
		used := s
		used.AccessCount += int(more) + 1
		return DecayScore(used, now, p) >= DecayScore(s, now, p) &&
			(s.Importance == 0 || DecayScore(used, now, p) > DecayScore(s, now, p))
	}
	if err := quick.Check(prop, nil); err != nil {
		t.Error(err)
	}
}

func TestProp_DecayZeroWithoutImportance(t *testing.T) {
	p := DefaultPolicy()
	prop := func(age uint16, access uint8) bool {
		return DecayScore(stats(0, age, access), now, p) == 0
	}
	if err := quick.Check(prop, nil); err != nil {
		t.Error(err)
	}
}
