package policy

import (
	"math/rand/v2"
	"slices"
	"testing"
	"testing/quick"
	"time"
)

var day = time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)

func id(n byte) ID { return ID{15: n} }

func vec(xs ...float32) []float32 { return xs }

func fact(n byte, entity byte, trust string, daysLater int, v []float32) FactVec {
	return FactVec{ID: id(n), Entity: id(entity), Trust: trust, RecordedAt: day.AddDate(0, 0, daysLater), Embedding: v}
}

func TestMerge_NewestFirstInEachGroup(t *testing.T) {
	facts := []FactVec{
		fact(1, 9, "user", 0, vec(1, 0)),
		fact(2, 9, "user", 2, vec(0.99, 0.1)),
		fact(3, 9, "user", 1, vec(1, 0.05)),
		fact(4, 9, "user", 3, vec(0, 1)),
	}
	got := MergeGroups(facts, 0.92)
	want := [][]ID{{id(2), id(3), id(1)}}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("MergeGroups = %v, want %v: the newest of the similar facts first, the dissimilar one alone", got, want)
	}
}

func TestMerge_ThresholdIsInclusive(t *testing.T) {
	// cos = 0 and cos = 1 are exact in floating point.
	orthogonal := []FactVec{fact(1, 9, "user", 0, vec(1, 0)), fact(2, 9, "user", 1, vec(0, 1))}
	if got := MergeGroups(orthogonal, 0); len(got) != 1 {
		t.Errorf("at the threshold 0: %v, want one group", got)
	}
	same := []FactVec{fact(1, 9, "user", 0, vec(1, 0)), fact(2, 9, "user", 1, vec(2, 0))}
	if got := MergeGroups(same, 1); len(got) != 1 {
		t.Errorf("at the threshold 1: %v, want one group", got)
	}
	if got := MergeGroups(orthogonal, 0.01); len(got) != 0 {
		t.Errorf("under the threshold: %v, want none", got)
	}
}

func TestMerge_EntitiesAndTrustNeverMix(t *testing.T) {
	same := vec(1, 0)
	facts := []FactVec{
		fact(1, 8, "user", 0, same),
		fact(2, 9, "user", 1, same),
		fact(3, 9, "untrusted", 2, same),
	}
	if got := MergeGroups(facts, 0.92); len(got) != 0 {
		t.Errorf("MergeGroups = %v, want none: identical vectors of other entities or trust", got)
	}
}

func TestMerge_ZeroOrMismatchedVectorsNeverMerge(t *testing.T) {
	facts := []FactVec{
		fact(1, 9, "user", 0, vec(0, 0)),
		fact(2, 9, "user", 1, vec(0, 0)),
		fact(3, 9, "user", 2, vec(1)),
		fact(4, 9, "user", 3, vec(1, 0)),
	}
	if got := MergeGroups(facts, 0.5); len(got) != 0 {
		t.Errorf("MergeGroups = %v, want none", got)
	}
}

// randomFacts are facts over two entities and two trust levels with vectors
// near one of three directions, so that some are duplicates.
func randomFacts(r *rand.Rand) []FactVec {
	dirs := [][]float32{vec(1, 0, 0), vec(0, 1, 0), vec(0, 0, 1)}
	n := r.IntN(12)
	facts := make([]FactVec, n)
	for i := range facts {
		d := dirs[r.IntN(len(dirs))]
		v := vec(d[0]+r.Float32()*0.2, d[1]+r.Float32()*0.2, d[2]+r.Float32()*0.2)
		trust := []string{"user", "assistant"}[r.IntN(2)]
		facts[i] = fact(byte(i+1), byte(r.IntN(2)), trust, r.IntN(4), v)
	}
	return facts
}

func TestProp_MergeIsDeterministic(t *testing.T) {
	prop := func(seed uint64) bool {
		r := rand.New(rand.NewPCG(seed, 1))
		facts := randomFacts(r)
		shuffled := slices.Clone(facts)
		r.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		return slices.EqualFunc(MergeGroups(facts, 0.92), MergeGroups(shuffled, 0.92), slices.Equal)
	}
	if err := quick.Check(prop, nil); err != nil {
		t.Error(err)
	}
}

func TestProp_MergeGroupsAreSound(t *testing.T) {
	prop := func(seed uint64) bool {
		facts := randomFacts(rand.New(rand.NewPCG(seed, 2)))
		byID := map[ID]FactVec{}
		for _, f := range facts {
			byID[f.ID] = f
		}
		seen := map[ID]bool{}
		for _, g := range MergeGroups(facts, 0.92) {
			keep := byID[g[0]]
			if len(g) < 2 {
				return false
			}
			for _, member := range g {
				f := byID[member]
				if seen[member] || f.Entity != keep.Entity || f.Trust != keep.Trust ||
					f.RecordedAt.After(keep.RecordedAt) || cosine(keep.Embedding, f.Embedding) < 0.92 {
					return false
				}
				seen[member] = true
			}
		}
		return true
	}
	if err := quick.Check(prop, nil); err != nil {
		t.Error(err)
	}
}
