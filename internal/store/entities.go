package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/DrewGGM/mnemo/internal/extract"
)

// EntitySimilarity is the trigram similarity from which a mention is an
// entity the subject already has (docs/architecture.md §9). A lower value
// merges distinct names ("Ana" and "Anaís"); the failure analysis of T-035
// counts those cases before anyone moves it.
const EntitySimilarity = 0.6

// The exact name wins over any similar one; among similar ones, the most
// similar, and then the name, so that the choice does not depend on order.
const matchEntitySQL = `
SELECT id FROM entities
WHERE tenant_id = $1 AND subject_id = $2 AND (name_norm = $3 OR similarity(name_norm, $3) >= $4)
ORDER BY name_norm = $3 DESC, similarity(name_norm, $3) DESC, name_norm
LIMIT 1`

const insertEntitySQL = `
INSERT INTO entities (tenant_id, subject_id, name, name_norm) VALUES ($1, $2, $3, $4)
ON CONFLICT (tenant_id, subject_id, name_norm) DO NOTHING
RETURNING id`

// ResolveEntity returns the entity of the subject that the mention name
// refers to, creating it when the subject has none with the same normalized
// name or one at least EntitySimilarity alike. created reports whether it
// was created. A concurrent transaction that creates the same name first
// makes this one return that entity once it commits, which needs the READ
// COMMITTED isolation of WithScope: the second lookup sees the committed row.
func ResolveEntity(ctx context.Context, tx pgx.Tx, s Scope, name string) (id [16]byte, created bool, err error) {
	norm := extract.NormalizeName(name)
	if norm == "" {
		return id, false, errors.New("resolve entity: empty name")
	}
	id, err = matchEntity(ctx, tx, s, norm)
	if err == nil {
		return id, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return id, false, fmt.Errorf("resolve entity: %w", err)
	}
	err = tx.QueryRow(ctx, insertEntitySQL, s.TenantID, s.SubjectID, name, norm).Scan(&id)
	if err == nil {
		return id, true, nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		id, err = matchEntity(ctx, tx, s, norm)
	}
	if err != nil {
		return id, false, fmt.Errorf("resolve entity: %w", err)
	}
	return id, false, nil
}

func matchEntity(ctx context.Context, tx pgx.Tx, s Scope, norm string) ([16]byte, error) {
	var id [16]byte
	err := tx.QueryRow(ctx, matchEntitySQL, s.TenantID, s.SubjectID, norm, EntitySimilarity).Scan(&id)
	return id, err
}

// resolveEntities resolves every entity that facts name and returns them by
// normalized name. It goes in the order of those names, so two transactions
// that create entities take the locks of the unique index in the same order
// and cannot deadlock each other; among the spellings of one normalized name,
// the first in facts is the one an entity created here keeps.
func resolveEntities(ctx context.Context, tx pgx.Tx, s Scope, facts []NewFact) (map[string][16]byte, error) {
	type mention struct{ name, norm string }
	var mentions []mention
	for _, f := range facts {
		mentions = append(mentions, mention{f.Subject, extract.NormalizeName(f.Subject)})
		if f.ObjectIsEntity {
			mentions = append(mentions, mention{f.Object, extract.NormalizeName(f.Object)})
		}
	}
	slices.SortStableFunc(mentions, func(a, b mention) int { return cmp.Compare(a.norm, b.norm) })
	ids := make(map[string][16]byte, len(mentions))
	for _, m := range mentions {
		if _, ok := ids[m.norm]; ok {
			continue
		}
		id, _, err := ResolveEntity(ctx, tx, s, m.name)
		if err != nil {
			return nil, err
		}
		ids[m.norm] = id
	}
	return ids, nil
}
