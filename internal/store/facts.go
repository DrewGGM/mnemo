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
	"github.com/DrewGGM/mnemo/internal/policy"
	"github.com/DrewGGM/mnemo/internal/resolve"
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

// FoundFact is a fact returned by a search, with the score that search
// ranks it by and its sources in the order they happened.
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
	// Chain is the other facts of its chain, ordered by validity; only
	// FactByID fills it.
	Chain []FoundFact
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

const insertFactSQL = `
INSERT INTO facts (tenant_id, subject_id, id, chain_id, status, superseded_by, subject_entity_id, predicate,
                   object_entity_id, object_value, statement, valid_from, valid_to, trust, confidence, embedding, fts)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16::vector,
        to_tsvector((SELECT fts_config FROM tenants WHERE id = $1), $11))`

// The fact's validity closes and it stops being believed now; superseded_by
// is set once its successor exists, which the foreign key needs.
const closeFactSQL = `
UPDATE facts SET status = 'superseded', valid_to = $4, invalidated_at = now()
WHERE tenant_id = $1 AND subject_id = $2 AND id = $3 AND status = 'active'`

const pointFactSQL = `
UPDATE facts SET superseded_by = $4 WHERE tenant_id = $1 AND subject_id = $2 AND id = $3`

const confirmFactSQL = `
UPDATE facts SET status = 'active', last_confirmed_at = now()
WHERE tenant_id = $1 AND subject_id = $2 AND id = $3 AND status IN ('active', 'archived')`

const factStateColumns = `id, chain_id, status, trust, valid_from, valid_to, superseded_by`

// Neighbours share the candidate's subject entity: those with its predicate,
// newest first, and then the nearest by vector.
const neighboursByPredicateSQL = `
SELECT ` + factStateColumns + `, statement FROM facts
WHERE tenant_id = $1 AND subject_id = $2 AND status = 'active' AND subject_entity_id = $3 AND predicate = $4
ORDER BY valid_from DESC NULLS LAST, id
LIMIT $5`

const neighboursByVectorSQL = `
SELECT ` + factStateColumns + `, statement FROM facts
WHERE tenant_id = $1 AND subject_id = $2 AND status = 'active' AND subject_entity_id = $3 AND embedding IS NOT NULL
ORDER BY embedding <=> $4::vector, id
LIMIT $5`

// Decay archives a fact leaving superseded_by empty, which tells it from a
// duplicate that consolidation archived pointing to the fact it kept.
const decayedSQL = `
SELECT ` + factStateColumns + `, statement FROM facts
WHERE tenant_id = $1 AND subject_id = $2 AND status = 'archived' AND superseded_by IS NULL
  AND subject_entity_id = $3 AND predicate = $4
ORDER BY id`

const decayStatsSQL = `
SELECT id, importance, last_confirmed_at, access_count FROM facts
WHERE tenant_id = $1 AND subject_id = $2 AND status = 'active'`

const archiveDecayedSQL = `
UPDATE facts SET status = 'archived'
WHERE tenant_id = $1 AND subject_id = $2 AND id = ANY($3) AND status = 'active'`

// The rows are locked in one order, without the key lock that the foreign
// keys pointing to a fact take, and those another transaction holds are
// skipped, so counting never waits for nor deadlocks with a job that
// changes them: an access lost under contention is acceptable.
const trackAccessSQL = `
UPDATE facts SET access_count = access_count + 1, last_accessed_at = now()
WHERE id IN (SELECT id FROM facts WHERE tenant_id = $1 AND subject_id = $2 AND id = ANY($3)
             ORDER BY id FOR NO KEY UPDATE SKIP LOCKED)`

// The key of a subject's lock is a hash of its tenant and identifier; two
// subjects whose keys collide only wait for each other.
const lockSubjectSQL = `SELECT pg_advisory_xact_lock(hashtextextended($1::uuid::text || '/' || $2::text, 0))`

// The snapshot is copied from the episode in the same statement, so it is
// what the episode said when the fact was stored.
const insertSourcesSQL = `
INSERT INTO fact_sources (tenant_id, fact_id, episode_id, session_id, seq, occurred_at, role)
SELECT tenant_id, $2, id, session_id, seq, occurred_at, role FROM episodes
WHERE tenant_id = $1 AND subject_id = $3 AND id = ANY($4)`

// foundFactColumns are the columns that scanFoundFact reads, in its order.
const foundFactColumns = `id, statement, predicate, valid_from, valid_to, status, trust`

// byValidity orders a chain or a timeline: the earliest valid_from first, an
// open start before any date.
const byValidity = `ORDER BY valid_from NULLS FIRST, recorded_at, id`

const factByIDSQL = `
SELECT ` + foundFactColumns + ` FROM facts
WHERE tenant_id = $1 AND id = $2 AND ($3::text IS NULL OR subject_id = $3)`

// A chain never spans subjects: resolve.Plan gives a new fact the chain of a
// neighbour, and FindNeighbours looks within the subject.
const chainSQL = `
SELECT ` + foundFactColumns + ` FROM facts
WHERE tenant_id = $1 AND id <> $2 AND chain_id = (SELECT chain_id FROM facts WHERE tenant_id = $1 AND id = $2)
` + byValidity

const timelineSQL = `
SELECT ` + foundFactColumns + ` FROM facts
WHERE tenant_id = $1 AND subject_id = $2 AND subject_entity_id = $3 AND status IN ('active', 'superseded')
` + byValidity

const listFactsSQL = `
SELECT ` + foundFactColumns + ` FROM facts
WHERE tenant_id = $1 AND subject_id = $2
  AND ($3::text IS NULL OR status = $3)
  AND ($4::uuid IS NULL OR subject_entity_id = $4)
  AND ($5::uuid IS NULL OR id > $5)
  AND ($7::timestamptz IS NULL OR ((valid_from IS NULL OR valid_from <= $7) AND (valid_to IS NULL OR valid_to > $7)))
ORDER BY id
LIMIT $6`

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

// ApplyTransitions applies the transitions that resolve.Plan returned for a
// batch, all in tx. content holds, by the identifier of each fact that a
// transition inserts, what the fact says; its entities are resolved first
// (ResolveEntity), in the order of their names. A transition on a fact that
// is no longer in the state it needs, such as superseding a fact another
// transaction already superseded, fails with ErrStaleFacts.
func ApplyTransitions(ctx context.Context, tx pgx.Tx, s Scope, ts []resolve.Transition, content map[[16]byte]NewFact) error {
	var inserted []NewFact
	for _, t := range ts {
		if t.NewFact != nil {
			inserted = append(inserted, content[t.FactID])
		}
	}
	entities, err := resolveEntities(ctx, tx, s, inserted)
	if err != nil {
		return fmt.Errorf("apply transitions: %w", err)
	}
	// Close the superseded facts before inserting their successors, which
	// may be the active facts of the same chains, and point to them after.
	for _, phase := range []func(resolve.Transition) error{
		func(t resolve.Transition) error { return closeFact(ctx, tx, s, t) },
		func(t resolve.Transition) error { return insertTransition(ctx, tx, s, t, content, entities) },
		func(t resolve.Transition) error { return pointFact(ctx, tx, s, t) },
	} {
		for _, t := range ts {
			if err := phase(t); err != nil {
				return fmt.Errorf("apply transitions: fact %x: %w", t.FactID, err)
			}
		}
	}
	return nil
}

// ErrStaleFacts is a transition on a fact that another transaction changed
// since the transition was planned.
var ErrStaleFacts = errors.New("the facts changed since the transitions were planned")

func closeFact(ctx context.Context, tx pgx.Tx, s Scope, t resolve.Transition) error {
	sql, args := "", []any{s.TenantID, s.SubjectID, t.FactID}
	switch t.Kind {
	case resolve.TransitionSupersede:
		sql, args = closeFactSQL, append(args, t.ValidTo)
	case resolve.TransitionConfirm:
		sql = confirmFactSQL
	default:
		return nil
	}
	tag, err := tx.Exec(ctx, sql, args...)
	if err == nil && tag.RowsAffected() == 0 {
		err = ErrStaleFacts
	}
	return err
}

func pointFact(ctx context.Context, tx pgx.Tx, s Scope, t resolve.Transition) error {
	if t.Kind != resolve.TransitionSupersede {
		return nil
	}
	tag, err := tx.Exec(ctx, pointFactSQL, s.TenantID, s.SubjectID, t.FactID, *t.SupersededBy)
	if err == nil && tag.RowsAffected() == 0 {
		err = ErrStaleFacts
	}
	return err
}

func insertTransition(ctx context.Context, tx pgx.Tx, s Scope, t resolve.Transition, content map[[16]byte]NewFact, entities map[string][16]byte) error {
	if t.NewFact == nil {
		return nil
	}
	f, ok := content[t.FactID]
	if !ok {
		return errors.New("no content for the inserted fact")
	}
	sources := slices.Clone(f.Sources)
	slices.SortFunc(sources, func(a, b [16]byte) int { return slices.Compare(a[:], b[:]) })
	sources = slices.Compact(sources)
	if len(sources) == 0 {
		return errors.New("no source episodes")
	}
	n := t.NewFact
	subject, object, value := factEntities(f, entities)
	_, err := tx.Exec(ctx, insertFactSQL, s.TenantID, s.SubjectID, n.ID, n.ChainID, string(n.Status), n.SupersededBy,
		subject, f.Predicate, object, value, f.Statement, n.ValidFrom, n.ValidTo, string(n.Trust), f.Confidence,
		vectorLiteral(f.Embedding))
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, insertSourcesSQL, s.TenantID, n.ID, s.SubjectID, sources)
	if err != nil {
		return fmt.Errorf("insert sources: %w", err)
	}
	if got := tag.RowsAffected(); got != int64(len(sources)) {
		return fmt.Errorf("%d of %d source episodes belong to the subject", got, len(sources))
	}
	return nil
}

// Neighbour is an active fact that a candidate may replace or repeat.
type Neighbour struct {
	resolve.Fact
	Statement string
}

// NeighbourQuery is the candidate whose neighbours FindNeighbours looks for.
type NeighbourQuery struct {
	Subject   string
	Predicate string
	Embedding []float32
}

// neighboursByVector is how many of a candidate's neighbours come from the
// nearest by vector (docs/architecture.md §9).
const neighboursByVector = 5

// FindNeighbours returns the active facts of the subject whose subject
// entity is the one q.Subject names: up to limit with q.Predicate, newest
// first, and then the neighboursByVector nearest to q.Embedding among the
// rest. A name that matches no entity has no neighbours.
func FindNeighbours(ctx context.Context, tx pgx.Tx, s Scope, q NeighbourQuery, limit int) ([]Neighbour, error) {
	entity, ok, err := lookupEntity(ctx, tx, s, q.Subject)
	if err != nil {
		return nil, fmt.Errorf("find neighbours: %w", err)
	}
	if !ok {
		return nil, nil
	}
	found, err := queryNeighbours(ctx, tx, neighboursByPredicateSQL, s.TenantID, s.SubjectID, entity, q.Predicate, limit)
	if err != nil {
		return nil, fmt.Errorf("find neighbours: %w", err)
	}
	near, err := queryNeighbours(ctx, tx, neighboursByVectorSQL, s.TenantID, s.SubjectID, entity, vectorLiteral(q.Embedding),
		neighboursByVector+len(found))
	if err != nil {
		return nil, fmt.Errorf("find neighbours: %w", err)
	}
	added := 0
	for _, n := range near {
		if added == neighboursByVector {
			break
		}
		if !slices.ContainsFunc(found, func(f Neighbour) bool { return f.ID == n.ID }) {
			found, added = append(found, n), added+1
		}
	}
	return found, nil
}

func queryNeighbours(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]Neighbour, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Neighbour, error) {
		var n Neighbour
		err := scanFactState(row, &n.Fact, &n.Statement)
		return n, err
	})
}

// LockSubject makes the transactions that call it for the same subject run
// one after the other, until tx ends. Every transaction that changes the
// state of a subject's facts takes it first, so that one that places new
// facts among the stored ones sees the others' changes before it decides.
func LockSubject(ctx context.Context, tx pgx.Tx, s Scope) error {
	if _, err := tx.Exec(ctx, lockSubjectSQL, s.TenantID, s.SubjectID); err != nil {
		return fmt.Errorf("lock subject: %w", err)
	}
	return nil
}

func scanFactState(row pgx.CollectableRow, f *resolve.Fact, more ...any) error {
	var status, trust string
	var supersededBy pgtype.UUID
	dest := append([]any{&f.ID, &f.ChainID, &status, &trust, &f.ValidFrom, &f.ValidTo, &supersededBy}, more...)
	if err := row.Scan(dest...); err != nil {
		return err
	}
	f.Status, f.Trust = resolve.Status(status), resolve.Trust(trust)
	f.ValidFrom, f.ValidTo = inUTC(f.ValidFrom), inUTC(f.ValidTo)
	if supersededBy.Valid {
		id := [16]byte(supersededBy.Bytes)
		f.SupersededBy = &id
	}
	return nil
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

// FactByID returns the fact id of tenantID with its sources and its chain,
// if it exists and, with subjectID set, belongs to that subject. Its Score
// is zero.
func FactByID(ctx context.Context, pool *pgxpool.Pool, tenantID [16]byte, subjectID *string, id [16]byte) (FoundFact, bool, error) {
	s := Scope{TenantID: tenantID}
	var found []FoundFact
	err := WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		var err error
		found, err = queryFacts(ctx, tx, s, factByIDSQL, tenantID, id, subjectID)
		if err != nil || len(found) == 0 {
			return err
		}
		found[0].Chain, err = queryFacts(ctx, tx, s, chainSQL, tenantID, id)
		return err
	})
	if err != nil {
		return FoundFact{}, false, fmt.Errorf("fact by id: %w", err)
	}
	if len(found) == 0 {
		return FoundFact{}, false, nil
	}
	return found[0], true, nil
}

// Timeline returns the active and superseded facts of the subject whose
// subject entity is the one entity names, with their sources, ordered by
// validity. A name that matches no entity has none.
func Timeline(ctx context.Context, pool *pgxpool.Pool, s Scope, entity string) ([]FoundFact, error) {
	var found []FoundFact
	err := WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		id, ok, err := lookupEntity(ctx, tx, s, entity)
		if err != nil || !ok {
			return err
		}
		found, err = queryFacts(ctx, tx, s, timelineSQL, s.TenantID, s.SubjectID, id)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("timeline: %w", err)
	}
	return found, nil
}

// FactQuery selects the facts that ListFacts returns. The zero value of a
// field does not filter.
type FactQuery struct {
	Status string
	// Entity is the name of the subject entity of the facts.
	Entity string
	// After is the identifier the facts come after.
	After *[16]byte
	// AsOf keeps the facts valid at that instant, with the rule of
	// retrieve.FilterAsOf; it filters in the query so that a page is one
	// query however few facts are valid then.
	AsOf  *time.Time
	Limit int
}

// ListFacts returns up to q.Limit facts of the subject that q selects, with
// their sources, in identifier order.
func ListFacts(ctx context.Context, pool *pgxpool.Pool, s Scope, q FactQuery) ([]FoundFact, error) {
	var found []FoundFact
	err := WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		var entity *[16]byte
		if q.Entity != "" {
			id, ok, err := lookupEntity(ctx, tx, s, q.Entity)
			if err != nil || !ok {
				return err
			}
			entity = &id
		}
		var status *string
		if q.Status != "" {
			status = &q.Status
		}
		var err error
		found, err = queryFacts(ctx, tx, s, listFactsSQL, s.TenantID, s.SubjectID, status, entity, q.After, q.Limit, q.AsOf)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list facts: %w", err)
	}
	return found, nil
}

// lookupEntity finds, without creating it, the entity of the subject that
// the mention name refers to.
func lookupEntity(ctx context.Context, tx pgx.Tx, s Scope, name string) ([16]byte, bool, error) {
	id, err := matchEntity(ctx, tx, s, extract.NormalizeName(name))
	if errors.Is(err, pgx.ErrNoRows) {
		return id, false, nil
	}
	return id, err == nil, err
}

// queryFacts runs sql, which selects foundFactColumns, and returns its facts
// with their sources.
func queryFacts(ctx context.Context, tx pgx.Tx, s Scope, sql string, args ...any) ([]FoundFact, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (FoundFact, error) {
		var f FoundFact
		err := scanFoundFact(row, &f)
		return f, err
	})
	if err != nil || len(found) == 0 {
		return found, err
	}
	return found, attachSources(ctx, tx, s, found)
}

func scanFoundFact(row pgx.CollectableRow, f *FoundFact, more ...any) error {
	return row.Scan(append([]any{&f.ID, &f.Statement, &f.Predicate, &f.ValidFrom, &f.ValidTo, &f.Status, &f.Trust}, more...)...)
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

// Decayed returns the facts of the subject that decay archived with the
// subject entity that q.Subject names and q.Predicate, which a candidate
// that says one again brings back (FR-15).
func Decayed(ctx context.Context, tx pgx.Tx, s Scope, q NeighbourQuery) ([]Neighbour, error) {
	entity, ok, err := lookupEntity(ctx, tx, s, q.Subject)
	if err != nil || !ok {
		return nil, err
	}
	found, err := queryNeighbours(ctx, tx, decayedSQL, s.TenantID, s.SubjectID, entity, q.Predicate)
	if err != nil {
		return nil, fmt.Errorf("decayed facts: %w", err)
	}
	return found, nil
}

// DecayingFact is an active fact with what its decay depends on.
type DecayingFact struct {
	ID [16]byte
	policy.FactStats
}

// DecayStats returns the active facts of the subject with their decay
// stats, and the time of the database clock to compute their decay at.
func DecayStats(ctx context.Context, tx pgx.Tx, s Scope) (now time.Time, facts []DecayingFact, err error) {
	if err := tx.QueryRow(ctx, "SELECT now()").Scan(&now); err != nil {
		return now, nil, fmt.Errorf("decay stats: %w", err)
	}
	rows, err := tx.Query(ctx, decayStatsSQL, s.TenantID, s.SubjectID)
	if err != nil {
		return now, nil, fmt.Errorf("decay stats: %w", err)
	}
	facts, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (DecayingFact, error) {
		var f DecayingFact
		err := row.Scan(&f.ID, &f.Importance, &f.LastConfirmedAt, &f.AccessCount)
		return f, err
	})
	if err != nil {
		return now, nil, fmt.Errorf("decay stats: %w", err)
	}
	return now, facts, nil
}

// ArchiveDecayed archives the active facts ids of the subject (FR-15). Every
// one must still be active, or it fails with ErrStaleFacts; the caller holds
// LockSubject.
func ArchiveDecayed(ctx context.Context, tx pgx.Tx, s Scope, ids [][16]byte) error {
	tag, err := tx.Exec(ctx, archiveDecayedSQL, s.TenantID, s.SubjectID, ids)
	if err == nil && tag.RowsAffected() != int64(len(ids)) {
		err = ErrStaleFacts
	}
	if err != nil {
		return fmt.Errorf("archive decayed facts: %w", err)
	}
	return nil
}

// TrackAccess counts one access to each of the facts ids of the subject,
// in one statement, and dates it now.
func TrackAccess(ctx context.Context, pool *pgxpool.Pool, s Scope, ids [][16]byte) error {
	err := WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, trackAccessSQL, s.TenantID, s.SubjectID, ids)
		return err
	})
	if err != nil {
		return fmt.Errorf("track access: %w", err)
	}
	return nil
}
