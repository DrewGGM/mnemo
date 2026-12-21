// Package retrieve is the pure core of recall: which stored facts and
// episodes a query keeps, and in what order. It does no I/O and does not
// read the clock.
package retrieve

import "time"

// ID identifies a fact or an episode.
type ID [16]byte

// Fact is what the temporal filter needs of a fact: when it is true in the
// world, a nil bound being open.
type Fact struct {
	ID        ID
	ValidFrom *time.Time
	ValidTo   *time.Time
}

// FilterAsOf keeps, in their order, the facts valid at asOf: valid_from ≤
// asOf < valid_to, with a nil valid_from as minus infinity and a nil
// valid_to as plus infinity. With includeHistory it also keeps the facts
// that stopped being valid by asOf, so a fact passes if it started by then.
func FilterAsOf(facts []Fact, asOf time.Time, includeHistory bool) []Fact {
	var kept []Fact
	for _, f := range facts {
		started := f.ValidFrom == nil || !f.ValidFrom.After(asOf)
		ended := f.ValidTo != nil && !asOf.Before(*f.ValidTo)
		if started && (includeHistory || !ended) {
			kept = append(kept, f)
		}
	}
	return kept
}
