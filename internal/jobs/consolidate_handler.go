package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/extract"
	"github.com/DrewGGM/mnemo/internal/policy"
	"github.com/DrewGGM/mnemo/internal/store"
)

// mergeSimilarity is the cosine similarity at which two active facts of the
// same subject entity are duplicates (docs/architecture.md §9).
const mergeSimilarity = 0.92

// summaryJob is the payload of the consolidate job that summarizes one
// session: the session and its last seq when the job was queued. The daily
// consolidate job of a subject has neither.
type summaryJob struct {
	SessionID string `json:"session_id,omitempty"`
	LastSeq   int    `json:"last_seq,omitempty"`
}

// Consolidate returns the handler of consolidate jobs (FR-13, FR-14). The
// daily job of a subject merges its duplicate facts and, when the subject's
// policy sets episode_retention_days, queues a summary job for each session
// older than that; each summary job asks chat for the summary of its
// session and replaces the session's episodes by it. A session that a later
// write extends is summarized again once it is old.
func Consolidate(pool *pgxpool.Pool, chat extract.ChatModel, embed Embed) Handler {
	return func(ctx context.Context, job store.Job) (Commit, error) {
		var p summaryJob
		if err := json.Unmarshal(job.Payload, &p); err != nil {
			return nil, stageFailed("the job's payload is not valid", err)
		}
		if p.SessionID == "" {
			return consolidation{scope: job.Scope(), job: job.ID}.commit, nil
		}
		return summarize(ctx, pool, chat, embed, job.Scope(), p)
	}
}

// consolidation is the daily job of a subject.
type consolidation struct {
	scope store.Scope
	job   [16]byte
}

// commit merges and queues in the transaction that marks the job done, under
// the subject's lock, so the facts it compares are the ones it changes.
func (c consolidation) commit(ctx context.Context, tx pgx.Tx) (any, error) {
	if err := store.LockSubject(ctx, tx, c.scope); err != nil {
		return nil, err
	}
	facts, err := store.ActiveFactVectors(ctx, tx, c.scope)
	if err != nil {
		return nil, err
	}
	merged := 0
	for _, g := range policy.MergeGroups(facts, mergeSimilarity) {
		if err := store.MergeFacts(ctx, tx, c.scope, g[0], g[1:]); err != nil {
			return nil, err
		}
		merged += len(g) - 1
	}
	queued, err := c.queueSummaries(ctx, tx)
	if err != nil {
		return nil, err
	}
	return map[string]int{"archived": merged, "summaries_queued": queued}, nil
}

func (c consolidation) queueSummaries(ctx context.Context, tx pgx.Tx) (int, error) {
	days, ok, err := retentionDays(ctx, tx, c.scope)
	if err != nil || !ok {
		return 0, err
	}
	sessions, err := store.OldSessions(ctx, tx, c.scope, days)
	if err != nil {
		return 0, err
	}
	for _, s := range sessions {
		// A key per daily job: a session whose summary job ended without
		// summarizing it gets another one on a later day.
		key := fmt.Sprintf("summary:%x:%s", c.job, s.SessionID)
		if _, err := store.EnqueueJob(ctx, tx, c.scope.SubjectID, "consolidate", key, summaryJob{SessionID: s.SessionID, LastSeq: s.LastSeq}); err != nil {
			return 0, err
		}
	}
	return len(sessions), nil
}

// errPolicy is a subject policy that consolidation cannot follow.
var errPolicy = errors.New("episode_retention_days must be a whole number of days, 1 or more")

// readPolicy decodes the subject's policy into v, which keeps its values
// for the keys the policy does not set, or all of them without a subject.
func readPolicy(ctx context.Context, tx pgx.Tx, s store.Scope, v any) error {
	raw, err := store.SubjectPolicy(ctx, tx, s)
	if err != nil || raw == nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return stageFailed("the subject's policy is not valid", err)
	}
	return nil
}

// retentionDays returns the episode_retention_days of the subject's policy,
// or false if the policy does not set it.
func retentionDays(ctx context.Context, tx pgx.Tx, s store.Scope) (int, bool, error) {
	var p struct {
		Days *json.Number `json:"episode_retention_days"`
	}
	if err := readPolicy(ctx, tx, s, &p); err != nil || p.Days == nil {
		return 0, false, err
	}
	// A century at most, a number of days that make_interval holds.
	days, err := p.Days.Int64()
	if err != nil || days < 1 || days > 36500 {
		return 0, false, stageFailed("the subject's policy is not valid", errPolicy)
	}
	return int(days), true, nil
}

// summarize reads the session of p, asks chat for its summary and embeds
// it, and returns the Commit that replaces the session's episodes by it. A
// session that changed since the job was queued is left as it is.
func summarize(ctx context.Context, pool *pgxpool.Pool, chat extract.ChatModel, embed Embed, s store.Scope, p summaryJob) (Commit, error) {
	eps, err := store.SessionEpisodes(ctx, pool, s, p.SessionID)
	if err != nil {
		return nil, stageFailed("reading the episodes failed", err)
	}
	if len(eps) == 0 || eps[len(eps)-1].Seq != p.LastSeq {
		return noSummary, nil
	}
	text, _, err := extract.Summarize(ctx, chat, extractMessages(eps))
	if err != nil {
		return nil, stageFailed("the summary failed", err)
	}
	vecs, err := embed(ctx, []string{text})
	if err != nil {
		return nil, stageFailed("embedding the summary failed", err)
	}
	last := eps[len(eps)-1]
	summary := store.NewEpisode{Role: "summary", Content: text, Trust: leastTrusted(eps), OccurredAt: last.OccurredAt, Embedding: vecs[0]}
	ids := make([][16]byte, len(eps))
	for i, e := range eps {
		ids[i] = e.ID
	}
	return func(ctx context.Context, tx pgx.Tx) (any, error) {
		done, err := store.ReplaceSession(ctx, tx, s, p.SessionID, ids, summary)
		switch {
		case err != nil:
			return nil, err
		case !done:
			return noSummary(ctx, tx)
		}
		return map[string]int{"summarized": len(ids)}, nil
	}, nil
}

// noSummary is the Commit of a summary job whose session changed since it
// was queued.
func noSummary(context.Context, pgx.Tx) (any, error) { return map[string]int{"summarized": 0}, nil }

// leastTrusted is the trust of the least trusted episode of eps: a summary
// is never trusted more than what it summarizes.
func leastTrusted(eps []store.SessionEpisode) string {
	trust := "user"
	for _, e := range eps {
		trust = lowerTrust(trust, e.Trust)
	}
	return trust
}
