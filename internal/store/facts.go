package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/extract"
)

// SessionEpisode is an episode as the extractor reads it.
type SessionEpisode struct {
	ID         [16]byte
	Seq        int
	Role       string
	Content    string
	OccurredAt time.Time
	Trust      string
}

// NewFact is one extracted fact to store as active, already embedded.
// Subject names an entity, and so does Object when ObjectIsEntity; otherwise
// Object is a literal value. Sources are the identifiers of its episodes, of
// the same subject; there must be at least one.
type NewFact struct {
	Subject        string
	Predicate      string
	Object         string
	ObjectIsEntity bool
	Statement      string
	ValidFrom      *time.Time
	ValidTo        *time.Time
	Trust          string
	Confidence     float32
	Embedding      []float32
	Sources        [][16]byte
}

// FactSource is where a fact comes from. EpisodeID is nil once the episode
// is deleted; the rest is a snapshot taken when the fact was stored.
type FactSource struct {
	EpisodeID  *[16]byte
	SessionID  string
	Seq        int
	OccurredAt time.Time
	Role       string
}

// FoundFact is a fact returned by a search, with its cosine similarity to
// the query and its sources in the order they happened.
type FoundFact struct {
	ID        [16]byte
	Statement string
	Predicate string
	ValidFrom *time.Time
	ValidTo   *time.Time
	Status    string
	Trust     string
	Score     float64
	Sources   []FactSource
}

const windowBatchSQL = `
SELECT id, seq, role, content, occurred_at, trust FROM episodes
WHERE tenant_id = $1 AND subject_id = $2 AND id = ANY($3)
ORDER BY seq`

const windowContextSQL = `
SELECT id, seq, role, content, occurred_at, trust FROM episodes
WHERE tenant_id = $1 AND subject_id = $2 AND session_id = $3 AND seq < $4
ORDER BY seq DESC
LIMIT $5`

// Each fact starts its own chain; superseding it later keeps the chain_id.
const insertFactSQL = `
INSERT INTO facts (tenant_id, subject_id, chain_id, subject_entity_id, predicate, object_entity_id,
                   object_value, statement, valid_from, valid_to, status, trust, confidence, embedding, fts)
VALUES ($1, $2, gen_random_uuid(), $3, $4, $5, $6, $7, $8, $9, 'active', $10, $11, $12::vector,
        to_tsvector((SELECT fts_config FROM tenants WHERE id = $1), $7))
RETURNING id`

// The snapshot is copied from the episode in the same statement, so it is
// what the episode said when the fact was stored.
const insertSourcesSQL = `
INSERT INTO fact_sources (tenant_id, fact_id, episode_id, session_id, seq, occurred_at, role)
SELECT tenant_id, $2, id, session_id, seq, occurred_at, role FROM episodes
WHERE tenant_id = $1 AND subject_id = $3 AND id = ANY($4)`

const searchFactsSQL = `
SELECT id, statement, predicate, valid_from, valid_to, status, trust, 1 - (embedding <=> $3::vector) AS score
FROM facts
WHERE tenant_id = $1 AND subject_id = $2 AND status = 'active' AND embedding IS NOT NULL
ORDER BY embedding <=> $3::vector, id
LIMIT $4`

const factByIDSQL = `
SELECT id, statement, predicate, valid_from, valid_to, status, trust FROM facts
WHERE tenant_id = $1 AND id = $2 AND ($3::text IS NULL OR subject_id = $3)`

const factSourcesSQL = `
SELECT fact_id, episode_id, session_id, seq, occurred_at, role FROM fact_sources
WHERE tenant_id = $1 AND fact_id = ANY($2)
ORDER BY occurred_at, session_id, seq`

// ExtractionWindow returns the episodes ids of the subject in seq order,
// and the contextSize episodes of session sessionID that precede the first
// of them, also in seq order.
func ExtractionWindow(ctx context.Context, pool *pgxpool.Pool, s Scope, sessionID string, ids [][16]byte, contextSize int) (before, batch []SessionEpisode, err error) {
	err = WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, windowBatchSQL, s.TenantID, s.SubjectID, ids)
		if err != nil {
			return err
		}
		if batch, err = pgx.CollectRows(rows, pgx.RowToStructByPos[SessionEpisode]); err != nil {
			return err
		}
		if len(batch) == 0 {
			return errors.New("no episodes in the batch")
		}
		rows, err = tx.Query(ctx, windowContextSQL, s.TenantID, s.SubjectID, sessionID, batch[0].Seq, contextSize)
		if err != nil {
			return err
		}
		before, err = pgx.CollectRows(rows, pgx.RowToStructByPos[SessionEpisode])
		return err
	})
	if err != nil {
		return nil, nil, fmt.Errorf("read extraction window: %w", err)
	}
	slices.Reverse(before)
	for _, eps := range [][]SessionEpisode{before, batch} {
		for i := range eps {
			eps[i].OccurredAt = eps[i].OccurredAt.UTC()
		}
	}
	return before, batch, nil
}

// InsertFacts stores facts as active in tx, each in a chain of its own, with
// its entities resolved (ResolveEntity) and a fact_sources row per source
// episode, and returns their identifiers in the order of facts.
func InsertFacts(ctx context.Context, tx pgx.Tx, s Scope, facts []NewFact) ([][16]byte, error) {
	entities, err := resolveEntities(ctx, tx, s, facts)
	if err != nil {
		return nil, fmt.Errorf("insert facts: %w", err)
	}
	ids := make([][16]byte, len(facts))
	for i, f := range facts {
		id, err := insertFact(ctx, tx, s, f, entities)
		if err != nil {
			return nil, fmt.Errorf("insert facts: fact %d: %w", i, err)
		}
		ids[i] = id
	}
	return ids, nil
}

func insertFact(ctx context.Context, tx pgx.Tx, s Scope, f NewFact, entities map[string][16]byte) ([16]byte, error) {
	var id [16]byte
	sources := slices.Clone(f.Sources)
	slices.SortFunc(sources, func(a, b [16]byte) int { return slices.Compare(a[:], b[:]) })
	sources = slices.Compact(sources)
	if len(sources) == 0 {
		return id, errors.New("no source episodes")
	}
	subject, object, value := factEntities(f, entities)
	err := tx.QueryRow(ctx, insertFactSQL, s.TenantID, s.SubjectID, subject, f.Predicate, object, value, f.Statement,
		f.ValidFrom, f.ValidTo, f.Trust, f.Confidence, vectorLiteral(f.Embedding)).Scan(&id)
	if err != nil {
		return id, err
	}
	tag, err := tx.Exec(ctx, insertSourcesSQL, s.TenantID, id, s.SubjectID, sources)
	if err != nil {
		return id, fmt.Errorf("insert sources: %w", err)
	}
	if n := tag.RowsAffected(); n != int64(len(sources)) {
		return id, fmt.Errorf("%d of %d source episodes belong to the subject", n, len(sources))
	}
	return id, nil
}

// factEntities returns the entity columns of f from the entities that
// resolveEntities found: its subject's and, when the object is an entity,
// its object's, which then has no literal value.
func factEntities(f NewFact, entities map[string][16]byte) (subject [16]byte, object *[16]byte, value *string) {
	subject = entities[extract.NormalizeName(f.Subject)]
	if !f.ObjectIsEntity {
		return subject, nil, &f.Object
	}
	id := entities[extract.NormalizeName(f.Object)]
	return subject, &id, nil
}

// SearchFactsByVector returns up to limit active facts of the subject
// ordered by cosine distance to query, nearest first, with ties broken by
// identifier, each with its sources.
func SearchFactsByVector(ctx context.Context, pool *pgxpool.Pool, s Scope, query []float32, limit int) ([]FoundFact, error) {
	var found []FoundFact
	err := WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, searchFactsSQL, s.TenantID, s.SubjectID, vectorLiteral(query), limit)
		if err != nil {
			return err
		}
		found, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (FoundFact, error) {
			var f FoundFact
			err := row.Scan(&f.ID, &f.Statement, &f.Predicate, &f.ValidFrom, &f.ValidTo, &f.Status, &f.Trust, &f.Score)
			return f, err
		})
		if err != nil || len(found) == 0 {
			return err
		}
		return attachSources(ctx, tx, s, found)
	})
	if err != nil {
		return nil, fmt.Errorf("search facts by vector: %w", err)
	}
	return found, nil
}

// FactByID returns the fact id of tenantID with its sources, if it exists
// and, with subjectID set, belongs to that subject. Its Score is zero.
func FactByID(ctx context.Context, pool *pgxpool.Pool, tenantID [16]byte, subjectID *string, id [16]byte) (FoundFact, bool, error) {
	s := Scope{TenantID: tenantID}
	var found []FoundFact
	err := WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, factByIDSQL, tenantID, id, subjectID)
		if err != nil {
			return err
		}
		found, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (FoundFact, error) {
			var f FoundFact
			err := row.Scan(&f.ID, &f.Statement, &f.Predicate, &f.ValidFrom, &f.ValidTo, &f.Status, &f.Trust)
			return f, err
		})
		if err != nil || len(found) == 0 {
			return err
		}
		return attachSources(ctx, tx, s, found)
	})
	if err != nil {
		return FoundFact{}, false, fmt.Errorf("fact by id: %w", err)
	}
	if len(found) == 0 {
		return FoundFact{}, false, nil
	}
	return found[0], true, nil
}

func attachSources(ctx context.Context, tx pgx.Tx, s Scope, found []FoundFact) error {
	ids := make([][16]byte, len(found))
	byID := make(map[[16]byte]*FoundFact, len(found))
	for i := range found {
		ids[i] = found[i].ID
		byID[found[i].ID] = &found[i]
		// pgx returns timestamptz values in time.Local.
		found[i].ValidFrom, found[i].ValidTo = inUTC(found[i].ValidFrom), inUTC(found[i].ValidTo)
	}
	rows, err := tx.Query(ctx, factSourcesSQL, s.TenantID, ids)
	if err != nil {
		return err
	}
	var factID [16]byte
	var episodeID pgtype.UUID
	var src FactSource
	_, err = pgx.ForEachRow(rows, []any{&factID, &episodeID, &src.SessionID, &src.Seq, &src.OccurredAt, &src.Role}, func() error {
		row := src
		row.OccurredAt = src.OccurredAt.UTC()
		if episodeID.Valid {
			id := [16]byte(episodeID.Bytes)
			row.EpisodeID = &id
		}
		f := byID[factID]
		f.Sources = append(f.Sources, row)
		return nil
	})
	return err
}

func inUTC(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
