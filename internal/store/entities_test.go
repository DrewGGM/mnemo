//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// resolveName runs ResolveEntity in a transaction of its own.
func resolveName(t *testing.T, pool *pgxpool.Pool, s Scope, name string) (id [16]byte, created bool) {
	t.Helper()
	err := WithScope(t.Context(), pool, s, func(tx pgx.Tx) error {
		var err error
		id, created, err = ResolveEntity(t.Context(), tx, s, name)
		return err
	})
	if err != nil {
		t.Fatalf("ResolveEntity(%q): %v", name, err)
	}
	return id, created
}

// entitySubject is a scope whose subject exists, as the subject of a fact
// does: it has an episode.
func entitySubject(t *testing.T, pool *pgxpool.Pool) Scope {
	t.Helper()
	s := devScope(t)
	insertOne(t, pool, s, "hello")
	return s
}

func TestEntities_SameNormalizedNameMatches(t *testing.T) {
	pool, _ := factsDB(t)
	s := entitySubject(t, pool)
	first, created := resolveName(t, pool, s, "La Universidad EAFIT")
	if !created {
		t.Fatal("the first mention did not create the entity")
	}
	if again, created := resolveName(t, pool, s, "universidad   eafit"); again != first || created {
		t.Errorf("second mention = %x (created %v), want the entity %x", again, created, first)
	}
}

func TestEntities_SimilarNameMatches(t *testing.T) {
	pool, _ := factsDB(t)
	s := entitySubject(t, pool)
	first, _ := resolveName(t, pool, s, "María Fernanda López")
	if again, created := resolveName(t, pool, s, "Maria Fernanda Lopes"); again != first || created {
		t.Errorf("similar mention = %x (created %v), want the entity %x", again, created, first)
	}
}

func TestEntities_DissimilarNameCreates(t *testing.T) {
	pool, _ := factsDB(t)
	s := entitySubject(t, pool)
	ana, _ := resolveName(t, pool, s, "Ana")
	if anais, created := resolveName(t, pool, s, "Anaís"); anais == ana || !created {
		t.Errorf("Anaís = %x (created %v), want a new entity apart from Ana %x", anais, created, ana)
	}
}

// The same words in another order have the same trigrams, so similarity
// alone cannot tell the two names apart.
func TestEntities_ExactNameBeatsEquallySimilar(t *testing.T) {
	pool, _ := factsDB(t)
	s := entitySubject(t, pool)
	var exact [16]byte
	err := WithScope(t.Context(), pool, s, func(tx pgx.Tx) error {
		const insert = "INSERT INTO entities (tenant_id, subject_id, name, name_norm) VALUES ($1, $2, $3, $3) RETURNING id"
		if _, err := tx.Exec(t.Context(), insert, s.TenantID, s.SubjectID, "eafit universidad"); err != nil {
			return err
		}
		return tx.QueryRow(t.Context(), insert, s.TenantID, s.SubjectID, "universidad eafit").Scan(&exact)
	})
	if err != nil {
		t.Fatalf("insert the entities: %v", err)
	}
	if got, _ := resolveName(t, pool, s, "La Universidad EAFIT"); got != exact {
		t.Errorf("resolved to %x, want the entity with the exact name %x", got, exact)
	}
}

// pg_trgm finds no trigrams without letters or digits: only the exact name
// matches.
func TestEntities_NameWithoutTrigramsMatchesExactly(t *testing.T) {
	pool, _ := factsDB(t)
	s := entitySubject(t, pool)
	first, _ := resolveName(t, pool, s, "#!")
	if again, created := resolveName(t, pool, s, "#!"); again != first || created {
		t.Errorf("second mention = %x (created %v), want the entity %x", again, created, first)
	}
}

func TestEntities_EmptyNameFails(t *testing.T) {
	pool, _ := factsDB(t)
	s := entitySubject(t, pool)
	err := WithScope(t.Context(), pool, s, func(tx pgx.Tx) error {
		_, _, err := ResolveEntity(t.Context(), tx, s, "  ")
		return err
	})
	if err == nil {
		t.Error("ResolveEntity with a blank name succeeded, want an error")
	}
}

// A transaction that creates a name another one is creating waits for it
// and returns its entity.
func TestEntities_ConcurrentCreateReturnsTheFirst(t *testing.T) {
	pool, _ := factsDB(t)
	s := entitySubject(t, pool)
	ctx := t.Context()
	first, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback(context.Background()) }()
	if _, err := first.Exec(ctx, "SELECT set_config('app.tenant_id', $1::uuid::text, true)", s.TenantID); err != nil {
		t.Fatal(err)
	}
	firstID, created, err := ResolveEntity(ctx, first, s, "Laura")
	if err != nil || !created {
		t.Fatalf("first ResolveEntity = created %v, %v", created, err)
	}

	type result struct {
		id      [16]byte
		created bool
	}
	second := make(chan result, 1)
	go func() {
		var r result
		_ = WithScope(ctx, pool, s, func(tx pgx.Tx) error {
			var err error
			r.id, r.created, err = ResolveEntity(ctx, tx, s, "laura")
			return err
		})
		second <- r
	}()
	waitForLock(t, pool)
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-second; r.id != firstID || r.created {
		t.Errorf("second ResolveEntity = %x (created %v), want the first one's %x", r.id, r.created, firstID)
	}
}

// waitForLock returns once some backend waits for a lock, which is the
// second transaction blocked on the first one's row, and fails the test if
// none does within 10 s.
func waitForLock(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		var waiting bool
		err := pool.QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND datname = current_database())").
			Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFR5_SameNameTwoSubjectsTwoEntities(t *testing.T) {
	pool, _ := factsDB(t)
	a, b := entitySubject(t, pool), entitySubject(t, pool)
	idA, _ := resolveName(t, pool, a, "Laura")
	idB, createdB := resolveName(t, pool, b, "Laura")
	if idA == idB || !createdB {
		t.Errorf("subject B's Laura = %x (created %v), want an entity apart from subject A's %x", idB, createdB, idA)
	}
}

// factEntityColumns returns the entity columns of the subject's only fact.
func factEntityColumns(t *testing.T, pool *pgxpool.Pool, s Scope) (subject, object *[16]byte, value *string) {
	t.Helper()
	err := WithScope(t.Context(), pool, s, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(),
			"SELECT subject_entity_id, object_entity_id, object_value FROM facts WHERE subject_id = $1", s.SubjectID).
			Scan(&subject, &object, &value)
	})
	if err != nil {
		t.Fatalf("read the fact: %v", err)
	}
	return subject, object, value
}

func TestFR5_EntityObjectLinked(t *testing.T) {
	pool, _ := factsDB(t)
	s := entitySubject(t, pool)
	episode := insertOne(t, pool, s, "My sister is Laura")
	f := newFact("The user's sister is Laura", episode)
	f.Predicate, f.Object, f.ObjectIsEntity = "sister", "Laura", true
	insertFacts(t, pool, s, f)

	user, _ := resolveName(t, pool, s, "user")
	laura, _ := resolveName(t, pool, s, "laura")
	subject, object, value := factEntityColumns(t, pool, s)
	if subject == nil || *subject != user {
		t.Errorf("subject_entity_id = %v, want the user's entity %x", subject, user)
	}
	if object == nil || *object != laura || value != nil {
		t.Errorf("object_entity_id = %v, object_value = %v; want Laura's entity %x and no value", object, value, laura)
	}
}

func TestFR5_LiteralObjectKeepsValue(t *testing.T) {
	pool, _ := factsDB(t)
	s := entitySubject(t, pool)
	episode := insertOne(t, pool, s, "I moved to Medellin")
	insertFacts(t, pool, s, newFact("The user lives in Medellin", episode))

	subject, object, value := factEntityColumns(t, pool, s)
	if subject == nil {
		t.Error("subject_entity_id is null, want the user's entity")
	}
	if object != nil || value == nil || *value != "Medellin" {
		t.Errorf("object_entity_id = %v, object_value = %v; want no entity and Medellin", object, value)
	}
}

func TestEntities_BatchSharesOneEntityPerName(t *testing.T) {
	pool, _ := factsDB(t)
	s := entitySubject(t, pool)
	episode := insertOne(t, pool, s, "Laura is a nurse; laura likes herself")
	nurse := newFact("Laura works as a nurse", episode)
	nurse.Subject = "La Laura"
	likes := newFact("Laura likes herself", episode)
	likes.Subject, likes.Predicate, likes.Object, likes.ObjectIsEntity = "laura", "likes", "LAURA", true
	insertFacts(t, pool, s, nurse, likes)

	var entities, distinct int
	var name string
	err := WithScope(t.Context(), pool, s, func(tx pgx.Tx) error {
		if err := tx.QueryRow(t.Context(), "SELECT count(*), min(name) FROM entities WHERE subject_id = $1", s.SubjectID).
			Scan(&entities, &name); err != nil {
			return err
		}
		return tx.QueryRow(t.Context(), `SELECT count(DISTINCT e) FROM facts,
			LATERAL (VALUES (subject_entity_id), (object_entity_id)) AS v(e) WHERE subject_id = $1 AND e IS NOT NULL`, s.SubjectID).
			Scan(&distinct)
	})
	if err != nil {
		t.Fatal(err)
	}
	if entities != 1 || distinct != 1 || name != "La Laura" {
		t.Errorf("entities = %d named %q, linked %d; want one, with the batch's first spelling, linked by both facts", entities, name, distinct)
	}
}
