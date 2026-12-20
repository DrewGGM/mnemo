package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrLeaseLost reports that a job's state did not change because another
// cycle claimed it again after its lease ran out (ADR-0007, decision 2).
var ErrLeaseLost = errors.New("the job was claimed again")

// Job is a claimed job: its tenant, subject and payload, and which attempt
// this claim is.
type Job struct {
	ID        [16]byte
	TenantID  [16]byte
	SubjectID string
	Kind      string
	Payload   []byte
	Attempt   int
}

// Scope is the tenant and subject the job runs for.
func (j Job) Scope() Scope { return Scope{TenantID: j.TenantID, SubjectID: j.SubjectID} }

// JobInfo is a job as a client reads it.
type JobInfo struct {
	ID         [16]byte
	Kind       string
	Status     string
	Attempts   int
	Error      *string
	Result     []byte
	CreatedAt  time.Time
	FinishedAt *time.Time
}

// Batch is the payload of an extract or embed job: episodes that one write
// stored in a session.
type Batch struct {
	SessionID  string        `json:"session_id"`
	EpisodeIDs []pgtype.UUID `json:"episode_ids"`
}

// The tenant is the one WithScope set, so a job is queued in no other.
const enqueueJobSQL = `
INSERT INTO jobs (tenant_id, subject_id, kind, dedupe_key, payload)
VALUES (current_setting('app.tenant_id')::uuid, $1, $2, $3, $4::jsonb)
ON CONFLICT (tenant_id, subject_id, kind, dedupe_key) DO NOTHING
RETURNING id`

const queuedJobSQL = `
SELECT id FROM jobs
WHERE tenant_id = current_setting('app.tenant_id')::uuid AND subject_id = $1 AND kind = $2 AND dedupe_key = $3`

const claimJobSQL = `SELECT id, tenant_id, subject_id, kind, payload, attempts FROM mnemo_claim_job()`

// Every change after the claim names the attempt it claimed, so a worker
// whose lease ran out changes nothing (ADR-0007, decision 2).
const finishJobSQL = `
UPDATE jobs SET status = 'done', result = $4::jsonb, error = NULL, finished_at = now()
WHERE tenant_id = $1 AND id = $2 AND status = 'running' AND attempts = $3`

// SQL alone decides whether an attempt is left, and the database clock alone
// dates the retry (ADR-0007, decision 2).
const retryJobSQL = `
UPDATE jobs
SET status = CASE WHEN attempts >= 5 THEN 'failed' ELSE 'queued' END,
    run_after = now() + make_interval(secs => $4),
    error = $5,
    finished_at = CASE WHEN attempts >= 5 THEN now() END
WHERE tenant_id = $1 AND id = $2 AND status = 'running' AND attempts = $3`

// A release undoes the claim's attempt: the job did not run.
const releaseJobSQL = `
UPDATE jobs SET status = 'queued', attempts = attempts - 1, run_after = now() + make_interval(secs => $4), error = $5
WHERE tenant_id = $1 AND id = $2 AND status = 'running' AND attempts = $3`

const jobByIDSQL = `
SELECT id, kind, status, attempts, error, result, created_at, finished_at FROM jobs
WHERE tenant_id = $1 AND id = $2 AND ($3::text IS NULL OR subject_id = $3)`

// EnqueueJob queues a job of kind for subjectID in the tenant of tx, unless
// the subject has one of that kind with dedupeKey already, and returns the
// job's identifier either way.
func EnqueueJob(ctx context.Context, tx pgx.Tx, subjectID, kind, dedupeKey string, payload any) ([16]byte, error) {
	var id [16]byte
	b, err := json.Marshal(payload)
	if err != nil {
		return id, fmt.Errorf("enqueue %s job: %w", kind, err)
	}
	err = tx.QueryRow(ctx, enqueueJobSQL, subjectID, kind, dedupeKey, string(b)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, queuedJobSQL, subjectID, kind, dedupeKey).Scan(&id)
	}
	if err != nil {
		return id, fmt.Errorf("enqueue %s job: %w", kind, err)
	}
	return id, nil
}

// ClaimJob claims the next ready job of any tenant, taking turns between
// tenants, or returns nil if none is ready.
func ClaimJob(ctx context.Context, pool *pgxpool.Pool) (*Job, error) {
	conn, err := acquire(ctx, pool)
	if err != nil {
		return nil, wrapUnavailable(fmt.Errorf("claim job: %w", err))
	}
	defer conn.Release()
	var j Job
	err = conn.QueryRow(ctx, claimJobSQL).Scan(&j.ID, &j.TenantID, &j.SubjectID, &j.Kind, &j.Payload, &j.Attempt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, wrapUnavailable(fmt.Errorf("claim job: %w", err))
	}
	return &j, nil
}

// FinishJob runs apply and marks the job done with the result apply returns,
// in one transaction under the job's tenant, so the job's writes commit with
// its state or not at all. If another cycle claimed the job again, nothing
// commits and the error is ErrLeaseLost.
func FinishJob(ctx context.Context, pool *pgxpool.Pool, j Job, apply func(pgx.Tx) (any, error)) error {
	err := WithScope(ctx, pool, j.Scope(), func(tx pgx.Tx) error {
		result, err := apply(tx)
		if err != nil {
			return err
		}
		b, err := json.Marshal(result)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, finishJobSQL, j.TenantID, j.ID, j.Attempt, string(b))
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrLeaseLost
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("finish job: %w", err)
	}
	return nil
}

// RetryJob records that the job's attempt failed with errText: the job runs
// again after wait, or fails if it had its last attempt. It returns
// ErrLeaseLost if another cycle claimed the job again.
func RetryJob(ctx context.Context, pool *pgxpool.Pool, j Job, wait time.Duration, errText string) error {
	err := WithScope(ctx, pool, j.Scope(), func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, retryJobSQL, j.TenantID, j.ID, j.Attempt, wait.Seconds(), errText)
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrLeaseLost
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("retry job: %w", err)
	}
	return nil
}

// ReleaseJob puts back in the queue, after wait and without spending the
// attempt, a job that this worker cannot run, recording why in errText. It
// returns ErrLeaseLost if another cycle claimed the job again.
func ReleaseJob(ctx context.Context, pool *pgxpool.Pool, j Job, wait time.Duration, errText string) error {
	err := WithScope(ctx, pool, j.Scope(), func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, releaseJobSQL, j.TenantID, j.ID, j.Attempt, wait.Seconds(), errText)
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrLeaseLost
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("release job: %w", err)
	}
	return nil
}

// JobByID returns the job id of tenantID if it exists and, with subjectID
// set, belongs to that subject.
func JobByID(ctx context.Context, pool *pgxpool.Pool, tenantID [16]byte, subjectID *string, id [16]byte) (JobInfo, bool, error) {
	var j JobInfo
	found := false
	err := WithScope(ctx, pool, Scope{TenantID: tenantID}, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, jobByIDSQL, tenantID, id, subjectID).Scan(
			&j.ID, &j.Kind, &j.Status, &j.Attempts, &j.Error, &j.Result, &j.CreatedAt, &j.FinishedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		found = err == nil
		return err
	})
	if err != nil {
		return JobInfo{}, false, fmt.Errorf("job by id: %w", err)
	}
	// pgx returns timestamptz values in time.Local.
	j.CreatedAt, j.FinishedAt = j.CreatedAt.UTC(), inUTC(j.FinishedAt)
	return j, found, nil
}
