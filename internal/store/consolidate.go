package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/policy"
)

// The dedupe key is the UTC date of the database clock, so a subject has one
// job of the kind per day.
const todaySQL = `SELECT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD')`

const ensureSubjectSQL = `INSERT INTO subjects (tenant_id, id) VALUES ($1, $2) ON CONFLICT DO NOTHING`

const subjectPolicySQL = `SELECT policy FROM subjects WHERE tenant_id = $1 AND id = $2`

const activeFactVectorsSQL = `
SELECT id, subject_entity_id, trust, recorded_at, embedding::text FROM facts
WHERE tenant_id = $1 AND subject_id = $2 AND status = 'active' AND embedding IS NOT NULL
  AND subject_entity_id IS NOT NULL`

// The kept fact gets the sources it lacks; the snapshot of each is copied.
const mergeSourcesSQL = `
INSERT INTO fact_sources (tenant_id, fact_id, episode_id, session_id, seq, occurred_at, role)
SELECT tenant_id, $2, episode_id, session_id, seq, occurred_at, role FROM fact_sources
WHERE tenant_id = $1 AND fact_id = ANY($3)
ON CONFLICT (tenant_id, fact_id, session_id, seq) DO NOTHING`

// A duplicate is archived, not superseded: it did not stop being true, it is
// only redundant, and it must not show as history (docs/architecture.md §9).
const archiveDuplicatesSQL = `
UPDATE facts SET status = 'archived', superseded_by = $4
WHERE tenant_id = $1 AND subject_id = $2 AND id = ANY($3) AND status = 'active'`

// An extract job of a session blocks its summary while it may still cite
// the session's episodes, or failed and may run again once its cause is
// fixed. A done job, or one the cleanup deleted, does not (ADR-0007,
// decision 4). The session is the text between head and tail.
const (
	blockingExtractHead = `EXISTS (SELECT 1 FROM jobs j
        WHERE j.tenant_id = $1 AND j.subject_id = $2 AND j.kind = 'extract' AND j.payload->>'session_id' = `
	blockingExtractTail = ` AND j.status IN ('queued', 'running', 'failed'))`
)

// A session is old when its last episode happened and was stored longer ago
// than the retention, so that a session imported with old dates is kept for
// the retention too; it is still to summarize while it has an episode that
// is not a summary and no summary job of it is queued or running, or failed
// on the same episodes: one that the model cannot summarize waits for a
// write that changes the session instead of paying for it every day.
const oldSessionsSQL = `
SELECT e.session_id, max(e.seq) FROM episodes e
WHERE e.tenant_id = $1 AND e.subject_id = $2
GROUP BY e.session_id
HAVING max(e.occurred_at) < now() - make_interval(days => $3)
   AND max(e.recorded_at) < now() - make_interval(days => $3)
   AND bool_or(e.role <> 'summary')
   AND NOT ` + blockingExtractHead + `e.session_id` + blockingExtractTail + `
   AND NOT EXISTS (SELECT 1 FROM jobs j
                   WHERE j.tenant_id = $1 AND j.subject_id = $2 AND j.kind = 'consolidate'
                     AND j.payload->>'session_id' = e.session_id
                     AND (j.status IN ('queued', 'running')
                          OR j.status = 'failed' AND (j.payload->>'last_seq')::int = max(e.seq)))
ORDER BY e.session_id`

const sessionEpisodesSQL = `
SELECT id, seq, role, content, occurred_at, trust FROM episodes
WHERE tenant_id = $1 AND subject_id = $2 AND session_id = $3
ORDER BY seq`

const sessionBlockedSQL = `SELECT ` + blockingExtractHead + `$3` + blockingExtractTail

const sourcesOfEpisodesSQL = `SELECT id FROM fact_sources WHERE tenant_id = $1 AND episode_id = ANY($2)`

// The sources keep their snapshot: they still name the original message.
const repointSourcesSQL = `UPDATE fact_sources SET episode_id = $3 WHERE tenant_id = $1 AND id = ANY($2)`

const deleteEpisodesSQL = `DELETE FROM episodes WHERE tenant_id = $1 AND subject_id = $2 AND id = ANY($3)`

// QueueDailyJob queues a job of kind for the subject unless it has one of
// that kind for the current UTC day, and returns the job either way. A
// subject without memory is created, as a write does.
func QueueDailyJob(ctx context.Context, pool *pgxpool.Pool, s Scope, kind string) (id [16]byte, err error) {
	err = WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, ensureSubjectSQL, s.TenantID, s.SubjectID); err != nil {
			return err
		}
		var today string
		if err := tx.QueryRow(ctx, todaySQL).Scan(&today); err != nil {
			return err
		}
		id, err = EnqueueJob(ctx, tx, s.SubjectID, kind, today, struct{}{})
		return err
	})
	if err != nil {
		return id, fmt.Errorf("queue daily %s job: %w", kind, err)
	}
	return id, nil
}

// SubjectPolicy returns the policy object of the subject, or nil if the
// subject does not exist.
func SubjectPolicy(ctx context.Context, tx pgx.Tx, s Scope) ([]byte, error) {
	var p []byte
	err := tx.QueryRow(ctx, subjectPolicySQL, s.TenantID, s.SubjectID).Scan(&p)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("subject policy: %w", err)
	}
	return p, nil
}

// ActiveFactVectors returns the active facts of the subject that have an
// embedding, as consolidation compares them.
func ActiveFactVectors(ctx context.Context, tx pgx.Tx, s Scope) ([]policy.FactVec, error) {
	rows, err := tx.Query(ctx, activeFactVectorsSQL, s.TenantID, s.SubjectID)
	if err != nil {
		return nil, fmt.Errorf("active fact vectors: %w", err)
	}
	facts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (policy.FactVec, error) {
		var f policy.FactVec
		var vec string
		if err := row.Scan(&f.ID, &f.Entity, &f.Trust, &f.RecordedAt, &vec); err != nil {
			return f, err
		}
		f.Embedding, err = parseVector(vec)
		return f, err
	})
	if err != nil {
		return nil, fmt.Errorf("active fact vectors: %w", err)
	}
	return facts, nil
}

// parseVector reads the text form of a pgvector value, "[1,0.5,…]".
func parseVector(s string) ([]float32, error) {
	inner, opened := strings.CutPrefix(s, "[")
	inner, closed := strings.CutSuffix(inner, "]")
	if !opened || !closed {
		return nil, fmt.Errorf("not a vector: %.20q", s)
	}
	parts := strings.Split(inner, ",")
	v := make([]float32, len(parts))
	for i, p := range parts {
		x, err := strconv.ParseFloat(p, 32)
		if err != nil {
			return nil, fmt.Errorf("vector component %d: %w", i, err)
		}
		v[i] = float32(x)
	}
	return v, nil
}

// MergeFacts keeps fact keep, which gets the sources of dups, and archives
// dups pointing to it (FR-13). Every one of dups must still be active, or it
// fails with ErrStaleFacts; the caller holds LockSubject.
func MergeFacts(ctx context.Context, tx pgx.Tx, s Scope, keep [16]byte, dups [][16]byte) error {
	if _, err := tx.Exec(ctx, mergeSourcesSQL, s.TenantID, keep, dups); err != nil {
		return fmt.Errorf("merge facts: %w", err)
	}
	tag, err := tx.Exec(ctx, archiveDuplicatesSQL, s.TenantID, s.SubjectID, dups, keep)
	if err == nil && tag.RowsAffected() != int64(len(dups)) {
		err = ErrStaleFacts
	}
	if err != nil {
		return fmt.Errorf("merge facts: %w", err)
	}
	return nil
}

// OldSession is a session to summarize and its last sequence number.
type OldSession struct {
	SessionID string
	LastSeq   int
}

// OldSessions returns the sessions of the subject whose last episode
// happened and was stored more than retentionDays ago, that have an episode
// other than a summary, whose extraction cannot cite their episodes any more
// (FR-14), that no summary job is about to summarize and that no summary
// job failed to summarize as they are.
func OldSessions(ctx context.Context, tx pgx.Tx, s Scope, retentionDays int) ([]OldSession, error) {
	rows, err := tx.Query(ctx, oldSessionsSQL, s.TenantID, s.SubjectID, retentionDays)
	if err != nil {
		return nil, fmt.Errorf("old sessions: %w", err)
	}
	sessions, err := pgx.CollectRows(rows, pgx.RowToStructByPos[OldSession])
	if err != nil {
		return nil, fmt.Errorf("old sessions: %w", err)
	}
	return sessions, nil
}

// SessionEpisodes returns the episodes of a session of the subject in seq
// order.
func SessionEpisodes(ctx context.Context, pool *pgxpool.Pool, s Scope, sessionID string) (eps []SessionEpisode, err error) {
	err = WithScope(ctx, pool, s, func(tx pgx.Tx) error {
		eps, err = sessionEpisodes(ctx, tx, s, sessionID)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("session episodes: %w", err)
	}
	return eps, nil
}

func sessionEpisodes(ctx context.Context, tx pgx.Tx, s Scope, sessionID string) ([]SessionEpisode, error) {
	rows, err := tx.Query(ctx, sessionEpisodesSQL, s.TenantID, s.SubjectID, sessionID)
	if err != nil {
		return nil, err
	}
	eps, err := pgx.CollectRows(rows, pgx.RowToStructByPos[SessionEpisode])
	for i := range eps {
		eps[i].OccurredAt = eps[i].OccurredAt.UTC()
	}
	return eps, err
}

// ReplaceSession replaces the episodes replaced of a session, all of them,
// by summary, which takes the session's last seq, and points the sources
// that cited them to the summary, all in tx (FR-14). It replaces nothing
// and returns false if the session has other episodes now, as when a write
// added one, or an extract job of the session is queued, running or failed.
func ReplaceSession(ctx context.Context, tx pgx.Tx, s Scope, sessionID string, replaced [][16]byte, summary NewEpisode) (bool, error) {
	// LockSubject before the subject's row lock, which writes take to number
	// episodes: an extraction holds LockSubject while its inserts take a
	// share lock on that row.
	err := LockSubject(ctx, tx, s)
	var last int
	if err == nil {
		last, err = lockSubject(ctx, tx, s, sessionID)
	}
	if err != nil {
		return false, fmt.Errorf("replace session: %w", err)
	}
	ok, err := sessionReplaceable(ctx, tx, s, sessionID, replaced)
	if err != nil || !ok {
		return false, err
	}
	// The summary takes the last seq, so the next one a client numbers is
	// free: the originals go first, and the sources that the delete leaves
	// without episode point to the summary after.
	rows, err := tx.Query(ctx, sourcesOfEpisodesSQL, s.TenantID, replaced)
	if err != nil {
		return false, fmt.Errorf("replace session: read the sources: %w", err)
	}
	sources, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return false, fmt.Errorf("replace session: read the sources: %w", err)
	}
	if _, err := tx.Exec(ctx, deleteEpisodesSQL, s.TenantID, s.SubjectID, replaced); err != nil {
		return false, fmt.Errorf("replace session: delete the episodes: %w", err)
	}
	ids, err := insertEpisodes(ctx, tx, s, sessionID, last-1, []NewEpisode{summary})
	if err != nil {
		return false, fmt.Errorf("replace session: insert the summary: %w", err)
	}
	if _, err := tx.Exec(ctx, repointSourcesSQL, s.TenantID, sources, ids[0]); err != nil {
		return false, fmt.Errorf("replace session: point the sources: %w", err)
	}
	return true, nil
}

func sessionReplaceable(ctx context.Context, tx pgx.Tx, s Scope, sessionID string, replaced [][16]byte) (bool, error) {
	eps, err := sessionEpisodes(ctx, tx, s, sessionID)
	if err != nil {
		return false, fmt.Errorf("replace session: %w", err)
	}
	if !slices.EqualFunc(eps, replaced, func(e SessionEpisode, id [16]byte) bool { return e.ID == id }) {
		return false, nil
	}
	var blocked bool
	if err := tx.QueryRow(ctx, sessionBlockedSQL, s.TenantID, s.SubjectID, sessionID).Scan(&blocked); err != nil {
		return false, fmt.Errorf("replace session: %w", err)
	}
	return !blocked, nil
}
