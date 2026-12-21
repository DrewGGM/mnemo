//go:build integration

package store

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// about is a fact whose subject and object are entities.
func about(subject, predicate, object, statement string, episode [16]byte) NewFact {
	f := newFact(statement, episode)
	f.Subject, f.Predicate, f.Object, f.ObjectIsEntity = subject, predicate, object, true
	return f
}

func graphStatements(t *testing.T, pool *pgxpool.Pool, s Scope, query string) []string {
	t.Helper()
	found, err := SearchFactsByGraph(t.Context(), pool, s, query, 40, false)
	if err != nil {
		t.Fatalf("SearchFactsByGraph: %v", err)
	}
	out := make([]string, len(found))
	for i, f := range found {
		out[i] = f.Statement
	}
	return out
}

func asAdmin(t *testing.T, adminURL, sql string, args ...any) {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), adminURL)
	if err != nil {
		t.Fatalf("connect as mnemo_admin: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("exec: %v", err)
	}
}

func TestGraph_DirectAndOneHop(t *testing.T) {
	pool, adminURL := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "Laura works at Acme, which is in Cali, in Colombia")
	insertFacts(t, pool, s,
		about("Laura", "works_at", "Acme", "Laura works at Acme", episode),
		about("Acme", "located_in", "Cali", "Acme is in Cali", episode),
		about("Cali", "located_in", "Colombia", "Cali is in Colombia", episode),
		about("Pedro", "lives_in", "Bogota", "Pedro lives in Bogota", episode))
	// The hop comes first when it was confirmed last.
	asAdmin(t, adminURL, "UPDATE facts SET last_confirmed_at = now() + interval '1 hour' WHERE statement = 'Acme is in Cali'")

	got := graphStatements(t, pool, s, "¿dónde trabaja Laura?")
	if want := []string{"Acme is in Cali", "Laura works at Acme"}; !slices.Equal(got, want) {
		t.Errorf("graph = %q, want %q: the direct fact and one hop, most recently confirmed first, and not two hops", got, want)
	}
	// An object entity is named too: Cali is the object of a fact and the
	// subject of another.
	if got := graphStatements(t, pool, s, "what is in Cali"); !slices.Equal(got, []string{"Acme is in Cali", "Cali is in Colombia"}) {
		t.Errorf("graph for Cali = %q, want the fact it is the object of and the one it is the subject of", got)
	}
	if got := graphStatements(t, pool, s, "the weather in california"); len(got) != 0 {
		t.Errorf("graph for a query that names no entity, though california starts like Cali, = %q, want none", got)
	}
	if got := graphStatements(t, pool, Scope{TenantID: s.TenantID, SubjectID: "someone-else"}, "where does Laura work"); len(got) != 0 {
		t.Errorf("graph of another subject = %q, want none", got)
	}
}

func TestGraph_AtMost40MostRecentlyConfirmed(t *testing.T) {
	pool, adminURL := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "Laura's many facts")
	facts := make([]NewFact, 45)
	for i := range facts {
		facts[i] = about("Laura", fmt.Sprintf("p%02d", i), fmt.Sprintf("thing %02d", i), fmt.Sprintf("fact %02d", i), episode)
	}
	insertFacts(t, pool, s, facts...)
	asAdmin(t, adminURL, "UPDATE facts SET last_confirmed_at = now() + make_interval(mins => substr(statement, 6)::int)")

	got := graphStatements(t, pool, s, "Laura")
	if len(got) != 40 || got[0] != "fact 44" || got[39] != "fact 05" {
		t.Errorf("graph = %d facts from %q to %q, want 40 from fact 44 down to fact 05", len(got), got[0], got[len(got)-1])
	}
}
