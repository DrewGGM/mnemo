package mnemo

import (
	"context"

	"github.com/DrewGGM/mnemo/internal/jobs"
	"github.com/DrewGGM/mnemo/internal/store"
)

// JobRef names a queued job, whose state Memory.Job reads.
type JobRef struct {
	ID [16]byte
}

// Consolidate queues the consolidation of the subject's memory, or returns
// the one queued today (UTC): it archives the duplicates among its active
// facts, keeping the most recent one of each group with the sources of all
// (FR-13), and, if the subject's policy sets episode_retention_days,
// replaces the episodes of each session older than that by one summary
// written by the ChatModel, once no extraction of the session is pending or
// failed (FR-14). A worker with a ChatModel runs it.
func (s *Scope) Consolidate(ctx context.Context) (JobRef, error) {
	if err := validateID("subject", s.scope.SubjectID); err != nil {
		return JobRef{}, err
	}
	id, err := store.QueueDailyJob(ctx, s.m.pool, s.scope, "consolidate")
	if err != nil {
		return JobRef{}, err
	}
	s.m.queued.broadcast()
	return JobRef{ID: id}, nil
}

// Forget queues the decay pass of the subject's memory, or returns the one
// queued today (UTC): it archives the active facts whose decay score
// (policy.DecayScore) is under the threshold and whose last confirmation is
// older than the minimum age, 0.05 and 30 days unless the subject's policy
// sets decay_threshold and decay_min_age_days, with a half-life of 90 days
// or decay_half_life_days (FR-15). An archived fact is not recalled, and is
// active again once a write says it again. Forget never deletes: Purge does.
func (s *Scope) Forget(ctx context.Context) (JobRef, error) {
	if err := validateID("subject", s.scope.SubjectID); err != nil {
		return JobRef{}, err
	}
	id, err := store.QueueDailyJob(ctx, s.m.pool, s.scope, "forget")
	if err != nil {
		return JobRef{}, err
	}
	s.m.queued.broadcast()
	return JobRef{ID: id}, nil
}

// consolidateJob is the handler of consolidate jobs: like extraction, it
// waits while the tenant is over its daily extraction tokens, and charges
// the calls of its summaries to the job's scope.
func (m *Memory) consolidateJob(ctx context.Context, job store.Job) (jobs.Commit, error) {
	left, over, err := m.overQuota(ctx, job.TenantID)
	switch {
	case err != nil:
		return nil, err
	case over:
		return nil, jobs.Postpone(left, quotaReason)
	}
	c := call{scope: job.Scope(), op: "consolidate", job: &job.ID}
	return jobs.Consolidate(m.pool, extractChat{m: m, c: c}, m.embedFor(c))(ctx, job)
}
