package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// UsageEvent is one model call: what it consumed, for which tenant and
// operation, and, when a job made it, which job.
type UsageEvent struct {
	Scope        Scope
	Operation    string
	Provider     string
	Model        string
	InputTokens  int
	OutputTokens int
	Duration     time.Duration
	JobID        *[16]byte
}

// UsageGroup is the calls and tokens of one operation or model.
type UsageGroup struct {
	Key          string
	Calls        int64
	InputTokens  int64
	OutputTokens int64
}

// CleanupResult counts the rows the daily cleanup deleted.
type CleanupResult struct {
	Jobs, IdempotencyKeys, UsageEvents int64
}

// QueueStats is the saturation of the queue over every tenant.
type QueueStats struct {
	// Queued counts the jobs waiting to run, ready or not.
	Queued int64
	// OldestWait is how long the ready job that has waited longest has
	// waited.
	OldestWait time.Duration
}

// An empty subject is a call that served the tenant, not one subject.
const recordUsageSQL = `
INSERT INTO usage_events (tenant_id, subject_id, operation, provider, model, input_tokens, output_tokens, duration_ms, job_id)
VALUES (current_setting('app.tenant_id')::uuid, nullif($1, ''), $2, $3, $4, $5, $6, $7, $8)`

// The key column is chosen by a fixed expression, never by text that a
// request sent.
const usageGroupsSQL = `
SELECT CASE WHEN $4 THEN model ELSE operation END AS key,
       count(*), coalesce(sum(input_tokens), 0), coalesce(sum(output_tokens), 0)
FROM usage_events
WHERE tenant_id = current_setting('app.tenant_id')::uuid
  AND created_at >= $1 AND created_at < $2
  AND ($3::text IS NULL OR subject_id = $3)
GROUP BY 1 ORDER BY 1`

// A day of the quota is a UTC calendar day of the database clock. Session
// summaries (consolidate) count with extraction: they are model calls that
// a write asks for too.
const extractionTodaySQL = `
SELECT coalesce(sum(input_tokens + output_tokens), 0),
       extract(epoch FROM date_trunc('day', now() AT TIME ZONE 'UTC') + interval '1 day' - (now() AT TIME ZONE 'UTC'))
FROM usage_events
WHERE tenant_id = current_setting('app.tenant_id')::uuid AND operation IN ('extract', 'consolidate')
  AND created_at >= date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`

// RecordUsage stores ev in the tenant of its scope.
func RecordUsage(ctx context.Context, pool *pgxpool.Pool, ev UsageEvent) error {
	err := WithScope(ctx, pool, ev.Scope, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, recordUsageSQL, ev.Scope.SubjectID, ev.Operation, ev.Provider, ev.Model,
			ev.InputTokens, ev.OutputTokens, ev.Duration.Milliseconds(), ev.JobID)
		return err
	})
	if err != nil {
		return fmt.Errorf("record usage: %w", err)
	}
	return nil
}

// UsageGroups returns the calls of tenantID made in [from, to), and only
// those of subjectID when it is set, grouped by model when byModel and by
// operation otherwise.
func UsageGroups(ctx context.Context, pool *pgxpool.Pool, tenantID [16]byte, subjectID *string, from, to time.Time, byModel bool) ([]UsageGroup, error) {
	var groups []UsageGroup
	err := WithScope(ctx, pool, Scope{TenantID: tenantID}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, usageGroupsSQL, from, to, subjectID, byModel)
		if err != nil {
			return err
		}
		groups, err = pgx.CollectRows(rows, pgx.RowToStructByPos[UsageGroup])
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("usage groups: %w", err)
	}
	return groups, nil
}

// ExtractionTokensToday returns the tokens that the extraction and the
// session summaries of tenantID consumed in the current UTC day, and how long until the day ends.
func ExtractionTokensToday(ctx context.Context, pool *pgxpool.Pool, tenantID [16]byte) (int64, time.Duration, error) {
	var tokens int64
	var left float64
	err := WithScope(ctx, pool, Scope{TenantID: tenantID}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, extractionTodaySQL).Scan(&tokens, &left)
	})
	if err != nil {
		return 0, 0, fmt.Errorf("extraction tokens today: %w", err)
	}
	return tokens, time.Duration(left * float64(time.Second)), nil
}

// Cleanup deletes, over every tenant, what outlived its retention, through
// mnemo_cleanup() (ADR-0007, decision 2).
func Cleanup(ctx context.Context, pool *pgxpool.Pool) (CleanupResult, error) {
	var r CleanupResult
	err := pool.QueryRow(ctx, "SELECT jobs_deleted, keys_deleted, usage_deleted FROM mnemo_cleanup()").
		Scan(&r.Jobs, &r.IdempotencyKeys, &r.UsageEvents)
	if err != nil {
		return CleanupResult{}, wrapUnavailable(fmt.Errorf("cleanup: %w", err))
	}
	return r, nil
}

// ReadQueueStats counts the queued jobs of every tenant through
// mnemo_queue_stats().
func ReadQueueStats(ctx context.Context, pool *pgxpool.Pool) (QueueStats, error) {
	var s QueueStats
	var wait float64
	err := pool.QueryRow(ctx, "SELECT queued, oldest_wait_seconds FROM mnemo_queue_stats()").Scan(&s.Queued, &wait)
	if err != nil {
		return QueueStats{}, wrapUnavailable(fmt.Errorf("queue stats: %w", err))
	}
	s.OldestWait = time.Duration(wait * float64(time.Second))
	return s, nil
}
