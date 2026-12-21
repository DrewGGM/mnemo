// Package policy holds the pure rules of the memory's upkeep: which facts
// consolidation merges and which ones decay. It reads no clock and no
// database; its callers pass what it needs.
package policy

import (
	"bytes"
	"cmp"
	"math"
	"slices"
	"time"
)

// ID identifies a fact.
type ID = [16]byte

// FactVec is an active fact as consolidation compares it: its subject
// entity, its trust, when it was stored and its embedding.
type FactVec struct {
	ID         ID
	Entity     ID
	Trust      string
	RecordedAt time.Time
	Embedding  []float32
}

// MergeGroups returns the groups of duplicates among facts: facts of the
// same subject entity and trust whose embedding has a cosine similarity of
// at least threshold with the group's first fact, its most recently stored
// one, which is the one to keep. Each group has two facts or more; a fact is
// in one group at most. The answer depends only on the facts, not on their
// order. Facts of different trust never merge, so that a less trusted
// duplicate never archives a more trusted fact (TH-3).
func MergeGroups(facts []FactVec, threshold float64) [][]ID {
	sorted := slices.Clone(facts)
	slices.SortFunc(sorted, byKeyThenNewest)
	var groups [][]FactVec
	for _, f := range sorted {
		i := slices.IndexFunc(groups, func(g []FactVec) bool {
			return g[0].Entity == f.Entity && g[0].Trust == f.Trust && cosine(g[0].Embedding, f.Embedding) >= threshold
		})
		if i < 0 {
			groups = append(groups, []FactVec{f})
			continue
		}
		groups[i] = append(groups[i], f)
	}
	var out [][]ID
	for _, g := range groups {
		if len(g) < 2 {
			continue
		}
		ids := make([]ID, len(g))
		for i, f := range g {
			ids[i] = f.ID
		}
		out = append(out, ids)
	}
	return out
}

// byKeyThenNewest orders facts by entity and trust, then the most recently
// stored first, then by identifier, a total order.
func byKeyThenNewest(a, b FactVec) int {
	if c := bytes.Compare(a.Entity[:], b.Entity[:]); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Trust, b.Trust); c != 0 {
		return c
	}
	if c := b.RecordedAt.Compare(a.RecordedAt); c != 0 {
		return c
	}
	return bytes.Compare(a.ID[:], b.ID[:])
}

// cosine is the cosine similarity of a and b, or 0 if they differ in length
// or either is zero.
func cosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot, na, nb = dot+x*y, na+x*x, nb+y*y
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}
