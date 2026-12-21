//go:build integration

package store

import (
	"crypto/rand"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/resolve"
)

// factsDB is a freshly migrated database of the test's own, with a pool of
// mnemo_app and the URL of mnemo_admin.
func factsDB(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	db := newTestDB(t)
	db.migrate(t)
	pool, err := OpenPool(t.Context(), db.appURL)
	if err != nil {
		t.Fatalf("OpenPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, db.adminURL
}

func unitVector(dim int) []float32 {
	v := make([]float32, 1024)
	v[dim] = 1
	return v
}

func newFact(statement string, sources ...[16]byte) NewFact {
	return NewFact{
		Subject: "user", Predicate: "lives_in", Object: "Medellin", Statement: statement,
		Trust: "user", Confidence: 0.9, Embedding: unitVector(0), Sources: sources,
	}
}

func insertFacts(t *testing.T, pool *pgxpool.Pool, s Scope, facts ...NewFact) [][16]byte {
	t.Helper()
	ids, err := tryInsertFacts(t, pool, s, facts)
	if err != nil {
		t.Fatalf("ApplyTransitions: %v", err)
	}
	return ids
}

// tryInsertFacts adds facts, each in a chain of its own, as the transitions
// of verdict add, in a transaction of its own.
func tryInsertFacts(t *testing.T, pool *pgxpool.Pool, s Scope, facts []NewFact) (ids [][16]byte, err error) {
	t.Helper()
	var ts []resolve.Transition
	content := map[[16]byte]NewFact{}
	for _, f := range facts {
		c := resolve.Candidate{ID: newID(), Trust: resolve.Trust(f.Trust), ValidFrom: f.ValidFrom, ValidTo: f.ValidTo}
		plan, err := resolve.Plan(c, nil, resolve.Verdict{Kind: resolve.VerdictAdd}, time.Now())
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		ts, content[c.ID], ids = append(ts, plan...), f, append(ids, c.ID)
	}
	err = WithScope(t.Context(), pool, s, func(tx pgx.Tx) error {
		return ApplyTransitions(t.Context(), tx, s, ts, content)
	})
	return ids, err
}

func newID() [16]byte {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return id
}

// snapshot is the provenance of the episode that insertOne stores first.
var snapshot = FactSource{SessionID: "s-1", Seq: 1, OccurredAt: time.Date(2026, 3, 10, 15, 4, 0, 0, time.UTC), Role: "user"}

// onlySource searches the subject's facts and returns the only one with its
// only source.
func onlySource(t *testing.T, pool *pgxpool.Pool, s Scope) (FoundFact, FactSource) {
	t.Helper()
	found, err := SearchFactsByVector(t.Context(), pool, s, unitVector(0), 40, false)
	if err != nil {
		t.Fatalf("SearchFactsByVector: %v", err)
	}
	if len(found) != 1 || len(found[0].Sources) != 1 {
		t.Fatalf("found %+v, want one fact with one source", found)
	}
	return found[0], found[0].Sources[0]
}

func TestFacts_SourceSurvivesEpisodeDelete(t *testing.T) {
	pool, adminURL := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "I moved to Medellin")
	insertFacts(t, pool, s, newFact("The user lives in Medellin", episode))

	if _, err := connect(t, adminURL).Exec(t.Context(), "DELETE FROM episodes WHERE id = $1", episode); err != nil {
		t.Fatalf("delete the episode as mnemo_admin: %v", err)
	}

	if _, src := onlySource(t, pool, s); src != snapshot {
		t.Errorf("source = %+v, want a null episode_id and the snapshot %+v", src, snapshot)
	}
}

func TestFacts_InsertCopiesSourceSnapshot(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "I moved to Medellin")
	insertFacts(t, pool, s, newFact("The user lives in Medellin", episode))

	f, src := onlySource(t, pool, s)
	if src.EpisodeID == nil || *src.EpisodeID != episode {
		t.Errorf("episode_id = %v, want %x", src.EpisodeID, episode)
	}
	if src.EpisodeID = nil; src != snapshot {
		t.Errorf("source snapshot = %+v, want %+v", src, snapshot)
	}
	if f.Status != "active" || f.Statement != "The user lives in Medellin" {
		t.Errorf("fact = %+v, want the active statement", f)
	}
}

func TestFacts_InsertGivesEachFactItsOwnChain(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "I moved to Medellin and I have a dog")
	ids := insertFacts(t, pool, s, newFact("The user lives in Medellin", episode), newFact("The user has a dog", episode))

	var chains int
	err := WithScope(t.Context(), pool, s, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(),
			"SELECT count(DISTINCT chain_id) FROM facts WHERE tenant_id = $1 AND id = ANY($2) AND status = 'active'",
			s.TenantID, ids).Scan(&chains)
	})
	if err != nil {
		t.Fatalf("count chains: %v", err)
	}
	if len(ids) != 2 || chains != 2 {
		t.Errorf("%d facts in %d active chains, want 2 in 2", len(ids), chains)
	}
}

func TestFacts_SecondActiveInChainRejected(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "I moved to Medellin")
	id := insertFacts(t, pool, s, newFact("The user lives in Medellin", episode))[0]

	err := WithScope(t.Context(), pool, s, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `INSERT INTO facts (tenant_id, subject_id, chain_id, predicate, statement, status, trust, confidence)
			SELECT tenant_id, subject_id, chain_id, predicate, 'The user lives in Bogota', 'active', trust, confidence
			FROM facts WHERE tenant_id = $1 AND id = $2`, s.TenantID, id)
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Errorf("second active fact in the chain: err = %v, want unique_violation (23505)", err)
	}
}

func TestFacts_InsertRejectsSourceOfAnotherSubject(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	foreign := insertOne(t, pool, devScope(t), "I moved to Medellin")
	insertOne(t, pool, s, "I have a dog")

	if _, err := tryInsertFacts(t, pool, s, []NewFact{newFact("The user lives in Medellin", foreign)}); err == nil {
		t.Fatal("inserting a fact with an episode of another subject succeeded, want an error")
	}
	found, err := SearchFactsByVector(t.Context(), pool, s, unitVector(0), 40, false)
	if err != nil {
		t.Fatalf("SearchFactsByVector: %v", err)
	}
	if len(found) != 0 {
		t.Errorf("found %d facts after the failed insert, want 0", len(found))
	}
}

func TestFacts_InsertRejectsFactWithoutSources(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	insertOne(t, pool, s, "I moved to Medellin")
	if _, err := tryInsertFacts(t, pool, s, []NewFact{newFact("The user lives in Medellin")}); err == nil {
		t.Error("inserting a fact without sources succeeded, want an error")
	}
}

func TestFacts_SearchByVectorNearestFirst(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	episode := insertOne(t, pool, s, "I moved to Medellin and I have a dog")
	far, near := newFact("The user has a dog", episode), newFact("The user lives in Medellin", episode)
	far.Embedding = unitVector(1)
	insertFacts(t, pool, s, far, near)

	found, err := SearchFactsByVector(t.Context(), pool, s, unitVector(0), 40, false)
	if err != nil {
		t.Fatalf("SearchFactsByVector: %v", err)
	}
	if len(found) != 2 || found[0].Statement != near.Statement || found[0].Score < found[1].Score {
		t.Errorf("found %+v, want the fact with the query's vector first", found)
	}
}

func TestFacts_ExtractionWindowKeepsPreviousEpisodes(t *testing.T) {
	pool, _ := factsDB(t)
	s := devScope(t)
	for _, c := range []string{"one", "two", "three", "four", "five"} {
		insertOne(t, pool, s, c)
	}
	batch := insertOne(t, pool, s, "six")

	before, got, err := ExtractionWindow(t.Context(), pool, s, "s-1", [][16]byte{batch}, 4)
	if err != nil {
		t.Fatalf("ExtractionWindow: %v", err)
	}
	want := SessionEpisode{ID: batch, Seq: 6, Role: "user", Content: "six", OccurredAt: snapshot.OccurredAt, Trust: "user"}
	if len(got) != 1 || got[0] != want {
		t.Errorf("batch = %+v, want [%+v]", got, want)
	}
	var seqs []int
	for _, e := range before {
		seqs = append(seqs, e.Seq)
	}
	if !slices.Equal(seqs, []int{2, 3, 4, 5}) {
		t.Errorf("context seqs = %v, want [2 3 4 5]", seqs)
	}
}
