package retrieve

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

var (
	may  = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	june = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
)

func at(t time.Time) *time.Time { return &t }

func TestAsOf_Bounds(t *testing.T) {
	cases := []struct {
		name          string
		from, to      *time.Time
		valid, before bool
	}{
		{"open on both ends", nil, nil, true, true},
		{"starts one nanosecond after", at(may.Add(time.Nanosecond)), nil, false, false},
		{"starts at the instant", at(may), nil, true, true},
		{"starts before, open end", at(may.Add(-time.Hour)), nil, true, true},
		{"ends one nanosecond after", nil, at(may.Add(time.Nanosecond)), true, true},
		{"ends at the instant", nil, at(may), false, true},
		{"ended before", at(may.Add(-2 * time.Hour)), at(may.Add(-time.Hour)), false, true},
		{"starts after, ends later", at(may.Add(time.Hour)), at(june), false, false},
		{"spans the instant", at(may.Add(-time.Hour)), at(june), true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := []Fact{{ID: ID{1}, ValidFrom: c.from, ValidTo: c.to}}
			if got := len(FilterAsOf(f, may, false)) == 1; got != c.valid {
				t.Errorf("valid at %v = %v, want %v", may, got, c.valid)
			}
			if got := len(FilterAsOf(f, may, true)) == 1; got != c.before {
				t.Errorf("with history at %v = %v, want %v", may, got, c.before)
			}
		})
	}
}

func TestAsOf_KeepsOrder(t *testing.T) {
	facts := []Fact{{ID: ID{3}}, {ID: ID{1}, ValidFrom: at(june)}, {ID: ID{2}}}
	got := FilterAsOf(facts, may, false)
	if len(got) != 2 || got[0].ID != (ID{3}) || got[1].ID != (ID{2}) {
		t.Errorf("FilterAsOf = %v, want facts 3 and 2 in that order", got)
	}
}

// randomBound is nil one time in four, and otherwise an instant within a
// few nanoseconds of asOf or far from it, so the edges come up often.
func randomBound(r *rand.Rand, asOf time.Time) *time.Time {
	switch r.IntN(4) {
	case 0:
		return nil
	case 1:
		return at(asOf.Add(time.Duration(r.IntN(5)-2) * time.Nanosecond))
	}
	return at(asOf.Add(time.Duration(r.IntN(2001)-1000) * time.Hour))
}

func TestProp_AsOf(t *testing.T) {
	r := rand.New(rand.NewPCG(20, 26))
	for range 2000 {
		asOf := may.Add(time.Duration(r.IntN(1000)) * time.Minute)
		var facts []Fact
		for i := range r.IntN(8) {
			from, to := randomBound(r, asOf), randomBound(r, asOf)
			if from != nil && to != nil && to.Before(*from) {
				from, to = to, from
			}
			facts = append(facts, Fact{ID: ID{byte(i)}, ValidFrom: from, ValidTo: to})
		}
		for _, history := range []bool{false, true} {
			got := FilterAsOf(facts, asOf, history)
			for _, f := range facts {
				started := f.ValidFrom == nil || !f.ValidFrom.After(asOf)
				notEnded := f.ValidTo == nil || asOf.Before(*f.ValidTo)
				want := started && (notEnded || history)
				kept := slices.ContainsFunc(got, func(g Fact) bool { return g.ID == f.ID })
				if kept != want {
					t.Fatalf("history %v, asOf %v, fact [%v, %v): kept %v, want %v", history, asOf, f.ValidFrom, f.ValidTo, kept, want)
				}
			}
		}
	}
}
