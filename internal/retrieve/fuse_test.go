package retrieve

import (
	"math/rand/v2"
	"slices"
	"testing"
)

// rr is 1 / (60 + rank) in float64 arithmetic, which a constant
// expression would not use.
func rr(rank int) float64 { return 1 / float64(60+rank) }

func TestFuse_SumsReciprocalRanks(t *testing.T) {
	a, b, c := ID{1}, ID{2}, ID{3}
	got := FuseRRF([][]ID{{a, b}, {b, c}}, 60)
	want := []Scored{{b, rr(2) + rr(1)}, {a, rr(1)}, {c, rr(2)}}
	if !slices.Equal(got, want) {
		t.Errorf("FuseRRF = %v, want %v", got, want)
	}
}

func TestFuse_TiesGoByIdentifier(t *testing.T) {
	a, b := ID{1}, ID{2}
	for _, lists := range [][][]ID{{{b}, {a}}, {{a}, {b}}} {
		if got := FuseRRF(lists, 60); len(got) != 2 || got[0].ID != a || got[1].ID != b {
			t.Errorf("FuseRRF(%v) = %v, want %v before %v", lists, got, a, b)
		}
	}
}

func TestFuse_RepeatCountsOnce(t *testing.T) {
	a, b := ID{1}, ID{2}
	got := FuseRRF([][]ID{{a, b, a}}, 60)
	if want := []Scored{{a, rr(1)}, {b, rr(2)}}; !slices.Equal(got, want) {
		t.Errorf("FuseRRF with a repeat = %v, want %v", got, want)
	}
}

func TestFuse_Empty(t *testing.T) {
	if got := FuseRRF(nil, 60); len(got) != 0 {
		t.Errorf("FuseRRF(nil) = %v, want none", got)
	}
}

func randomLists(r *rand.Rand) [][]ID {
	lists := make([][]ID, r.IntN(5))
	for i := range lists {
		for _, n := range r.Perm(10)[:r.IntN(10)] {
			lists[i] = append(lists[i], ID{byte(n)})
		}
	}
	return lists
}

func score(fused []Scored, id ID) float64 {
	for _, s := range fused {
		if s.ID == id {
			return s.Score
		}
	}
	return 0
}

func TestProp_FuseOrderOfListsDoesNotMatter(t *testing.T) {
	r := rand.New(rand.NewPCG(20, 21))
	for range 2000 {
		lists := randomLists(r)
		shuffled := slices.Clone(lists)
		r.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if a, b := FuseRRF(lists, 60), FuseRRF(shuffled, 60); !slices.Equal(a, b) {
			t.Fatalf("FuseRRF(%v) = %v but in another order %v", lists, a, b)
		}
	}
}

func TestProp_FuseMoreListsNeverScoreLess(t *testing.T) {
	r := rand.New(rand.NewPCG(20, 22))
	for range 2000 {
		lists := randomLists(r)
		if len(lists) == 0 {
			continue
		}
		subset := lists[:r.IntN(len(lists))]
		all, some := FuseRRF(lists, 60), FuseRRF(subset, 60)
		for _, s := range some {
			if score(all, s.ID) < s.Score {
				t.Fatalf("%v scores %v in %v but %v in its subset %v", s.ID, score(all, s.ID), lists, s.Score, subset)
			}
		}
	}
}

func TestProp_FuseIsSortedAndDeterministic(t *testing.T) {
	r := rand.New(rand.NewPCG(20, 23))
	for range 2000 {
		lists := randomLists(r)
		got := FuseRRF(lists, 60)
		if !slices.Equal(got, FuseRRF(lists, 60)) {
			t.Fatalf("FuseRRF(%v) differs between calls", lists)
		}
		for i := 1; i < len(got); i++ {
			prev, cur := got[i-1], got[i]
			if prev.Score < cur.Score || (prev.Score == cur.Score && slices.Compare(prev.ID[:], cur.ID[:]) > 0) {
				t.Fatalf("FuseRRF(%v) = %v is not ordered by score, then identifier", lists, got)
			}
		}
	}
}
