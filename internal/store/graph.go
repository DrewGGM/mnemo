package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/extract"
)

// graphEntities is how many entities of the query the graph source starts
// from.
const graphEntities = 5

// An entity is named in a query when its normalized name is at least
// EntitySimilarity alike to some run of whole words of the normalized
// query, by strict_word_similarity of pg_trgm: "Laura" is in "where does
// laura work" and survives a typo, but "Cali" is not in "california", as it
// would be by word_similarity, which also matches the start of a word. The
// most alike come first, then by name.
const matchQueryEntitiesSQL = `
SELECT id FROM entities
WHERE tenant_id = $1 AND subject_id = $2 AND strict_word_similarity(name_norm, $3) >= $4
ORDER BY strict_word_similarity(name_norm, $3) DESC, name_norm
LIMIT $5`

// The facts whose subject or object is one of the entities $3, and one hop
// further, those whose subject entity is the object of one of them, the
// most recently confirmed first. $4 adds superseded facts, as the other
// fact sources do.
const searchFactsByGraphSQL = `
WITH direct AS (
  SELECT id, object_entity_id FROM facts
  WHERE tenant_id = $1 AND subject_id = $2 AND (subject_entity_id = ANY($3::uuid[]) OR object_entity_id = ANY($3::uuid[]))
    AND ` + searchFactStatus + `
)
SELECT ` + foundFactColumns + `, 0::float8 AS score FROM facts
WHERE tenant_id = $1 AND subject_id = $2 AND ` + searchFactStatus + `
  AND (id IN (SELECT id FROM direct) OR subject_entity_id IN (SELECT object_entity_id FROM direct))
ORDER BY last_confirmed_at DESC, id
LIMIT $5`

// SearchFactsByGraph is the graph source of recall: it finds the entities
// of the subject that query names, without calling any model, and returns
// up to limit of the facts about them and one hop further, active ones and
// with history superseded ones too, most recently confirmed first, with
// their sources and a Score of zero. A query that names no entity finds
// none.
func SearchFactsByGraph(ctx context.Context, pool *pgxpool.Pool, s Scope, query string, limit int, history bool) ([]FoundFact, error) {
	var found []FoundFact
	err := WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, matchQueryEntitiesSQL, s.TenantID, s.SubjectID, extract.NormalizeName(query), EntitySimilarity, graphEntities)
		if err != nil {
			return err
		}
		entities, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
		if err != nil || len(entities) == 0 {
			return err
		}
		found, err = searchFactsIn(ctx, tx, s, searchFactsByGraphSQL, entities, history, limit)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("search facts by graph: %w", err)
	}
	return found, nil
}
