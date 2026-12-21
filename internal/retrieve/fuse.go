package retrieve

import (
	"cmp"
	"slices"
)

// Scored is an item with its fused score.
type Scored struct {
	ID    ID
	Score float64
}

// FuseRRF merges ranked lists by reciprocal rank fusion: an item scores the
// sum of 1 / (k + rank) over the lists it is in, rank counting from 1 and
// only its first place in a list counting. The result goes from the highest
// score down, with ties broken by identifier. Each item's terms are added
// smallest first, so the order of the lists cannot change a score.
func FuseRRF(lists [][]ID, k int) []Scored {
	terms := map[ID][]float64{}
	for _, list := range lists {
		seen := make(map[ID]bool, len(list))
		for i, id := range list {
			if !seen[id] {
				seen[id] = true
				terms[id] = append(terms[id], 1/float64(k+i+1))
			}
		}
	}
	fused := make([]Scored, 0, len(terms))
	for id, ts := range terms {
		slices.Sort(ts)
		s := Scored{ID: id}
		for _, t := range ts {
			s.Score += t
		}
		fused = append(fused, s)
	}
	slices.SortFunc(fused, func(a, b Scored) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		return slices.Compare(a.ID[:], b.ID[:])
	})
	return fused
}
