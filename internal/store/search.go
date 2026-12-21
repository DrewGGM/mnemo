package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The searches of recall's candidate sources (docs/architecture.md §9);
// the graph source is in graph.go. Each one filters by tenant_id = $1 and
// subject_id = $2, besides the row security of the tenant:
// TestSearch_EveryQueryFiltersTheSubject reads both files and fails on a
// query that does not. Ties go by identifier, so the
// same data always gives the same order.

// searchFactStatus keeps the active facts and, with $4, the superseded ones.
const searchFactStatus = `(status = 'active' OR ($4 AND status = 'superseded'))`

const searchFactsByVectorSQL = `
SELECT ` + foundFactColumns + `, 1 - (embedding <=> $3::vector) AS score
FROM facts
WHERE tenant_id = $1 AND subject_id = $2 AND embedding IS NOT NULL AND ` + searchFactStatus + `
ORDER BY embedding <=> $3::vector, id
LIMIT $5`

// The lexical searches parse the query with the tenant's text search
// configuration, the one its tsvector values were built with.
const searchFactsFTSSQL = `
SELECT ` + foundFactColumns + `, ts_rank_cd(fts, q) AS score
FROM facts, websearch_to_tsquery((SELECT fts_config FROM tenants WHERE id = $1), $3) AS q
WHERE tenant_id = $1 AND subject_id = $2 AND fts @@ q AND ` + searchFactStatus + `
ORDER BY score DESC, id
LIMIT $5`

const searchEpisodesByVectorSQL = `
SELECT id, session_id, seq, role, content, occurred_at, 1 - (embedding <=> $3::vector) AS score
FROM episodes
WHERE tenant_id = $1 AND subject_id = $2 AND embedding IS NOT NULL
ORDER BY embedding <=> $3::vector, id
LIMIT $4`

const searchEpisodesFTSSQL = `
SELECT id, session_id, seq, role, content, occurred_at, ts_rank_cd(fts, q) AS score
FROM episodes, websearch_to_tsquery((SELECT fts_config FROM tenants WHERE id = $1), $3) AS q
WHERE tenant_id = $1 AND subject_id = $2 AND fts @@ q
ORDER BY score DESC, id
LIMIT $4`

// SearchFactsByVector returns up to limit active facts of the subject, and
// with history also its superseded ones, ordered by cosine distance to
// query, nearest first, each with its sources and its cosine similarity as
// Score.
func SearchFactsByVector(ctx context.Context, pool *pgxpool.Pool, s Scope, query []float32, limit int, history bool) ([]FoundFact, error) {
	found, err := searchFacts(ctx, pool, s, searchFactsByVectorSQL, vectorLiteral(query), history, limit)
	if err != nil {
		return nil, fmt.Errorf("search facts by vector: %w", err)
	}
	return found, nil
}

// SearchFactsFTS is SearchFactsByVector by full text: the facts whose
// statement matches query, ranked by ts_rank_cd, which is their Score.
func SearchFactsFTS(ctx context.Context, pool *pgxpool.Pool, s Scope, query string, limit int, history bool) ([]FoundFact, error) {
	found, err := searchFacts(ctx, pool, s, searchFactsFTSSQL, query, history, limit)
	if err != nil {
		return nil, fmt.Errorf("search facts by full text: %w", err)
	}
	return found, nil
}

func searchFacts(ctx context.Context, pool *pgxpool.Pool, s Scope, sql string, query any, history bool, limit int) ([]FoundFact, error) {
	var found []FoundFact
	err := WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		var err error
		found, err = searchFactsIn(ctx, tx, s, sql, query, history, limit)
		return err
	})
	return found, err
}

// searchFactsIn runs a fact search, whose parameters are the tenant, the
// subject, query, history and limit, and attaches the sources of its facts.
func searchFactsIn(ctx context.Context, tx pgx.Tx, s Scope, sql string, query any, history bool, limit int) ([]FoundFact, error) {
	rows, err := tx.Query(ctx, sql, s.TenantID, s.SubjectID, query, history, limit)
	if err != nil {
		return nil, err
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (FoundFact, error) {
		var f FoundFact
		err := scanFoundFact(row, &f, &f.Score)
		return f, err
	})
	if err != nil || len(found) == 0 {
		return found, err
	}
	return found, attachSources(ctx, tx, s, found)
}

// SearchEpisodesByVector returns up to limit episodes of the subject ordered
// by cosine distance to query, nearest first, with their cosine similarity
// as Score.
func SearchEpisodesByVector(ctx context.Context, pool *pgxpool.Pool, s Scope, query []float32, limit int) ([]FoundEpisode, error) {
	found, err := searchEpisodes(ctx, pool, s, searchEpisodesByVectorSQL, vectorLiteral(query), limit)
	if err != nil {
		return nil, fmt.Errorf("search episodes by vector: %w", err)
	}
	return found, nil
}

// SearchEpisodesFTS returns up to limit episodes of the subject whose
// content matches query, ranked by ts_rank_cd, which is their Score.
func SearchEpisodesFTS(ctx context.Context, pool *pgxpool.Pool, s Scope, query string, limit int) ([]FoundEpisode, error) {
	found, err := searchEpisodes(ctx, pool, s, searchEpisodesFTSSQL, query, limit)
	if err != nil {
		return nil, fmt.Errorf("search episodes by full text: %w", err)
	}
	return found, nil
}

func searchEpisodes(ctx context.Context, pool *pgxpool.Pool, s Scope, sql string, query any, limit int) ([]FoundEpisode, error) {
	var found []FoundEpisode
	err := WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, s.TenantID, s.SubjectID, query, limit)
		if err != nil {
			return err
		}
		found, err = pgx.CollectRows(rows, pgx.RowToStructByPos[FoundEpisode])
		return err
	})
	// pgx returns timestamptz values in time.Local.
	for i := range found {
		found[i].OccurredAt = found[i].OccurredAt.UTC()
	}
	return found, err
}
