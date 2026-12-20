//go:build integration

package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/resolve"
)

var (
	march  = time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	august = time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
)

// lockOne returns the state of fact id.
func lockOne(t *testing.T, pool *pgxpool.Pool, s Scope, id [16]byte) resolve.Fact {
	t.Helper()
	var f resolve.Fact
	err := WithScope(t.Context(), pool, s, func(tx pgx.Tx) error {
		rows, err := tx.Query(t.Context(), "SELECT "+factStateColumns+" FROM facts WHERE id = $1", id)
		if err != nil {
			return err
		}
		f, err = pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (resolve.Fact, error) {
			var f resolve.Fact
			return f, scanFactState(row, &f)
		})
		return err
	})
	if err != nil {
		t.Fatalf("read fact: %v", err)
	}
	return f
}

// applyPlan plans c against existing with v and applies it, with content f.
func applyPlan(t *testing.T, pool *pgxpool.Pool, s Scope, c resolve.Candidate, f NewFact, existing []resolve.Fact, v resolve.Verdict) error {
	t.Helper()
	ts, err := resolve.Plan(c, existing, v, august)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return WithScope(t.Context(), pool, s, func(tx pgx.Tx) error {
		return ApplyTransitions(t.Context(), tx, s, ts, map[[16]byte]NewFact{c.ID: f})
	})
}

func TestSupersede_AppliesThePlan(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "I moved to Medellin")
	bogota := newFact("The user lives in Bogota", episode)
	bogota.ValidFrom = &march
	old := lockOne(t, pool, s, insertFacts(t, pool, s, bogota)[0])

	c := resolve.Candidate{ID: newID(), Trust: resolve.TrustUser, ValidFrom: &august}
	if err := applyPlan(t, pool, s, c, newFact("The user lives in Medellin", episode), []resolve.Fact{old},
		resolve.Verdict{Kind: resolve.VerdictSupersede, Targets: [][16]byte{old.ID}}); err != nil {
		t.Fatalf("ApplyTransitions: %v", err)
	}
	closed, now := lockOne(t, pool, s, old.ID), lockOne(t, pool, s, c.ID)
	if closed.Status != resolve.StatusSuperseded || !closed.ValidTo.Equal(august) || *closed.SupersededBy != c.ID {
		t.Errorf("old fact = %+v; want superseded until %v by the new one", closed, august)
	}
	if now.Status != resolve.StatusActive || now.ChainID != old.ChainID || !now.ValidFrom.Equal(august) {
		t.Errorf("new fact = %+v; want active from %v in the old one's chain", now, august)
	}
}

func TestSupersede_StaleTransitionFails(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "I moved to Medellin")
	old := lockOne(t, pool, s, insertFacts(t, pool, s, newFact("The user lives in Bogota", episode))[0])
	supersede := resolve.Verdict{Kind: resolve.VerdictSupersede, Targets: [][16]byte{old.ID}}
	medellin := newFact("The user lives in Medellin", episode)
	if err := applyPlan(t, pool, s, resolve.Candidate{ID: newID(), Trust: resolve.TrustUser}, medellin, []resolve.Fact{old}, supersede); err != nil {
		t.Fatalf("first ApplyTransitions: %v", err)
	}
	// Planned on the state before the first: the old fact is no longer active.
	for _, v := range []resolve.Verdict{supersede, {Kind: resolve.VerdictDuplicate, Targets: [][16]byte{old.ID}}} {
		err := applyPlan(t, pool, s, resolve.Candidate{ID: newID(), Trust: resolve.TrustUser}, medellin, []resolve.Fact{old}, v)
		if !errors.Is(err, ErrStaleFacts) {
			t.Errorf("verdict %v on a stale state: err = %v, want ErrStaleFacts", v.Kind, err)
		}
	}
}

func TestSupersede_HistoricalKeepsTheActive(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "Before Medellin I lived in Bogota")
	medellin := newFact("The user lives in Medellin", episode)
	medellin.ValidFrom = &august
	active := lockOne(t, pool, s, insertFacts(t, pool, s, medellin)[0])

	c := resolve.Candidate{ID: newID(), Trust: resolve.TrustUser, ValidFrom: &march}
	if err := applyPlan(t, pool, s, c, newFact("The user lived in Bogota", episode), []resolve.Fact{active},
		resolve.Verdict{Kind: resolve.VerdictSupersede, Targets: [][16]byte{active.ID}}); err != nil {
		t.Fatalf("ApplyTransitions: %v", err)
	}
	history, still := lockOne(t, pool, s, c.ID), lockOne(t, pool, s, active.ID)
	if history.Status != resolve.StatusSuperseded || !history.ValidTo.Equal(august) || *history.SupersededBy != active.ID ||
		history.ChainID != active.ChainID {
		t.Errorf("historical fact = %+v; want superseded by the active one until %v, in its chain", history, august)
	}
	if !sameState(still, active) {
		t.Errorf("active fact = %+v, want unchanged %+v", still, active)
	}
}

// sameState compares two states of a fact that no fact supersedes and that
// has a start and no end.
func sameState(a, b resolve.Fact) bool {
	return a.ID == b.ID && a.Status == b.Status && a.ChainID == b.ChainID && a.SupersededBy == nil && b.SupersededBy == nil &&
		a.ValidTo == nil && b.ValidTo == nil && a.ValidFrom.Equal(*b.ValidFrom)
}

func TestSupersede_NeighboursShareTheSubjectEntity(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "Laura lives in Cali; I live in Medellin and like dogs")
	lives := newFact("The user lives in Medellin", episode)
	dogs := newFact("The user likes dogs", episode)
	dogs.Predicate, dogs.Embedding = "likes", unitVector(1)
	laura := newFact("Laura lives in Cali", episode)
	laura.Subject = "Laura"
	gone := newFact("The user lived in Bogota", episode)
	ids := insertFacts(t, pool, s, lives, dogs, laura, gone)
	old := lockOne(t, pool, s, ids[3])
	if err := applyPlan(t, pool, s, resolve.Candidate{ID: newID(), Trust: resolve.TrustUser}, newFact("The user lives in Cali", episode),
		[]resolve.Fact{old}, resolve.Verdict{Kind: resolve.VerdictSupersede, Targets: [][16]byte{old.ID}}); err != nil {
		t.Fatalf("ApplyTransitions: %v", err)
	}

	var got, none []Neighbour
	err := WithScope(t.Context(), pool, s, func(tx pgx.Tx) (err error) {
		q := NeighbourQuery{Subject: "The User", Predicate: "lives_in", Embedding: unitVector(1)}
		if got, err = FindNeighbours(t.Context(), tx, s, q, 10); err != nil {
			return err
		}
		none, err = FindNeighbours(t.Context(), tx, s, NeighbourQuery{Subject: "Pedro", Predicate: "lives_in", Embedding: unitVector(0)}, 10)
		return err
	})
	if err != nil {
		t.Fatalf("FindNeighbours: %v", err)
	}
	var statements []string
	for _, n := range got {
		statements = append(statements, n.Statement)
	}
	// Neither Laura's fact nor the superseded one.
	want := map[string]bool{"The user lives in Medellin": true, "The user lives in Cali": true, "The user likes dogs": true}
	if len(got) != len(want) {
		t.Fatalf("neighbours = %v, want %v", statements, want)
	}
	for i, n := range got {
		if !want[n.Statement] || n.Status != resolve.StatusActive {
			t.Errorf("neighbour %q (%s) is not an active fact of the user", n.Statement, n.Status)
		}
		if n.Statement == "The user likes dogs" && i != 2 {
			t.Errorf("neighbours = %v; want the facts with the predicate before the nearest by vector", statements)
		}
	}
	if len(none) != 0 {
		t.Errorf("neighbours of an unknown entity = %+v, want none", none)
	}
}

func TestSupersede_NeighboursWithinTheirLimits(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "Many facts")
	var facts []NewFact
	for i := range 4 {
		f := newFact(fmt.Sprintf("The user lives in city %d", i), episode)
		day := march.AddDate(0, i, 0)
		f.ValidFrom, f.Embedding = &day, unitVector(900)
		facts = append(facts, f)
	}
	for i := range neighboursByVector + 2 {
		f := newFact(fmt.Sprintf("The user likes thing %d", i), episode)
		f.Predicate, f.Embedding = "likes", unitVector(1)
		facts = append(facts, f)
	}
	insertFacts(t, pool, s, facts...)

	var got []Neighbour
	err := WithScope(t.Context(), pool, s, func(tx pgx.Tx) (err error) {
		got, err = FindNeighbours(t.Context(), tx, s, NeighbourQuery{Subject: "user", Predicate: "lives_in", Embedding: unitVector(1)}, 2)
		return err
	})
	if err != nil {
		t.Fatalf("FindNeighbours: %v", err)
	}
	var statements []string
	for _, n := range got {
		statements = append(statements, n.Statement)
	}
	// The two newest with the predicate, then the five nearest by vector,
	// all of them likes.
	if len(got) != 2+neighboursByVector || statements[0] != "The user lives in city 3" || statements[1] != "The user lives in city 2" {
		t.Fatalf("neighbours = %v; want the two newest with the predicate and %d more", statements, neighboursByVector)
	}
	for _, st := range statements[2:] {
		if !strings.HasPrefix(st, "The user likes thing") {
			t.Errorf("neighbours = %v; want the nearest by vector after the newest", statements)
		}
	}
}
