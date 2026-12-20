package resolve

import (
	"maps"
	"math/rand/v2"
	"testing"
	"time"
)

// world is a set of stored facts that applies transitions as the store
// would, so that the properties of Plan can be checked over sequences.
type world map[[16]byte]Fact

func (w world) apply(t *testing.T, trs []Transition) {
	t.Helper()
	for _, tr := range trs {
		switch tr.Kind {
		case TransitionInsert, TransitionInsertHistorical:
			if _, ok := w[tr.FactID]; ok {
				t.Fatalf("insertion of %x, which exists", tr.FactID)
			}
			w[tr.FactID] = *tr.NewFact
		case TransitionSupersede:
			f := w[tr.FactID]
			f.Status, f.ValidTo, f.SupersededBy = StatusSuperseded, tr.ValidTo, tr.SupersededBy
			w[tr.FactID] = f
		case TransitionConfirm:
			f := w[tr.FactID]
			f.Status = StatusActive
			w[tr.FactID] = f
		}
	}
}

func (w world) facts() []Fact {
	var fs []Fact
	for _, f := range w {
		fs = append(fs, f)
	}
	return fs
}

func (w world) check(t *testing.T) {
	t.Helper()
	activeInChain := map[[16]byte]int{}
	for _, f := range w {
		if f.Status == StatusActive {
			activeInChain[f.ChainID]++
		}
		if f.ValidFrom != nil && f.ValidTo != nil && f.ValidTo.Before(*f.ValidFrom) {
			t.Fatalf("fact %x has valid_to %v before valid_from %v", f.ID, f.ValidTo, f.ValidFrom)
		}
	}
	for chain, n := range activeInChain {
		if n > 1 {
			t.Fatalf("chain %x has %d active facts", chain, n)
		}
	}
}

// randomStep returns a candidate and a verdict about the facts of w, with
// targets that are sometimes not among them.
func randomStep(r *rand.Rand, w world, id byte) (Candidate, Verdict) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := Candidate{ID: [16]byte{id, 1}, Trust: []Trust{TrustUser, TrustAssistant, TrustUntrusted}[r.IntN(3)]}
	if r.IntN(5) > 0 {
		from := base.Add(time.Duration(r.IntN(100)) * time.Hour)
		c.ValidFrom = &from
	}
	if r.IntN(4) == 0 {
		// Sometimes before its start: Plan must refuse those.
		to := base.Add(time.Duration(r.IntN(100)) * time.Hour)
		c.ValidTo = &to
	}
	fs := w.facts()
	v := Verdict{Kind: VerdictKind(1 + r.IntN(4))}
	for range r.IntN(3) {
		target := [16]byte{0xff}
		if len(fs) > 0 && r.IntN(8) > 0 {
			target = fs[r.IntN(len(fs))].ID
		}
		v.Targets = append(v.Targets, target)
	}
	return c, v
}

func TestProp_PlanKeepsInvariants(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	planned := map[VerdictKind]int{}
	for seed := range uint64(300) {
		r := rand.New(rand.NewPCG(seed, 0))
		w := world{}
		for step := range 60 {
			if r.IntN(10) == 0 {
				archiveOne(r, w)
			}
			before := len(w)
			c, v := randomStep(r, w, byte(step))
			trs, err := Plan(c, w.facts(), v, now)
			if err != nil {
				continue
			}
			planned[v.Kind]++
			w.apply(t, trs)
			w.check(t)
			if len(w) < before {
				t.Fatalf("seed %d: the number of facts went from %d to %d", seed, before, len(w))
			}
		}
	}
	for _, k := range []VerdictKind{VerdictAdd, VerdictSupersede, VerdictDuplicate, VerdictReject} {
		if planned[k] < 100 {
			t.Errorf("only %d verdicts of kind %d were planned: the sequences do not exercise it", planned[k], k)
		}
	}
}

// sameFact compares two facts field by field, dates by instant.
func sameFact(a, b Fact) bool {
	sameTime := func(x, y *time.Time) bool { return x == nil && y == nil || x != nil && y != nil && x.Equal(*y) }
	sameID := func(x, y *[16]byte) bool { return x == nil && y == nil || x != nil && y != nil && *x == *y }
	return a.ID == b.ID && a.ChainID == b.ChainID && a.Status == b.Status && a.Trust == b.Trust &&
		sameTime(a.ValidFrom, b.ValidFrom) && sameTime(a.ValidTo, b.ValidTo) && sameID(a.SupersededBy, b.SupersededBy)
}

// archiveOne archives an active fact, as decay does (T-027), so that the
// sequences reach archived facts.
func archiveOne(r *rand.Rand, w world) {
	for _, f := range w.facts() {
		if f.Status == StatusActive && r.IntN(2) == 0 {
			f.Status = StatusArchived
			w[f.ID] = f
			return
		}
	}
}

func TestProp_DuplicateTwiceChangesNothing(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for seed := range uint64(300) {
		r := rand.New(rand.NewPCG(seed, 1))
		w := world{}
		for step := range 30 {
			c, v := randomStep(r, w, byte(step))
			if trs, err := Plan(c, w.facts(), v, now); err == nil {
				w.apply(t, trs)
			}
		}
		for _, f := range w.facts() {
			v := Verdict{Kind: VerdictDuplicate, Targets: [][16]byte{f.ID}}
			c := Candidate{ID: [16]byte{0xee}, Trust: TrustUser}
			first, err := Plan(c, w.facts(), v, now)
			if err != nil {
				continue
			}
			w.apply(t, first)
			once := maps.Clone(w)
			second, err := Plan(c, w.facts(), v, now)
			if err != nil {
				t.Fatalf("seed %d: the second duplicate failed: %v", seed, err)
			}
			w.apply(t, second)
			if len(second) != 1 || second[0].Kind != TransitionConfirm || !maps.EqualFunc(w, once, sameFact) {
				t.Fatalf("seed %d: the second duplicate of %x changed the facts", seed, f.ID)
			}
		}
	}
}
