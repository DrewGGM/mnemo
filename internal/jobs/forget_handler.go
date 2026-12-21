package jobs

import (
	"context"
	"errors"
	"math"

	"github.com/jackc/pgx/v5"

	"github.com/DrewGGM/mnemo/internal/policy"
	"github.com/DrewGGM/mnemo/internal/store"
)

// errDecayPolicy is a subject policy whose decay values the forget job
// cannot follow.
var errDecayPolicy = errors.New("decay_half_life_days must be over 0, decay_threshold 0 or more and decay_min_age_days a whole number from 0 to 36500")

// Forget returns the handler of forget jobs (FR-15): under the subject's
// lock, in the transaction that marks the job done, it archives the active
// facts that policy.Decayed says decayed at the database's clock, with the
// decay of policy.DefaultPolicy unless the subject's policy sets
// decay_half_life_days, decay_threshold or decay_min_age_days. An archived
// fact is no longer recalled, and comes back when a candidate says it again.
func Forget() Handler {
	return func(_ context.Context, job store.Job) (Commit, error) {
		s := job.Scope()
		return func(ctx context.Context, tx pgx.Tx) (any, error) {
			if err := store.LockSubject(ctx, tx, s); err != nil {
				return nil, err
			}
			p, err := decayPolicy(ctx, tx, s)
			if err != nil {
				return nil, err
			}
			now, facts, err := store.DecayStats(ctx, tx, s)
			if err != nil {
				return nil, err
			}
			var decayed [][16]byte
			for _, f := range facts {
				if policy.Decayed(f.FactStats, now, p) {
					decayed = append(decayed, f.ID)
				}
			}
			if len(decayed) > 0 {
				if err := store.ArchiveDecayed(ctx, tx, s, decayed); err != nil {
					return nil, err
				}
			}
			return map[string]int{"archived": len(decayed)}, nil
		}, nil
	}
}

// decayPolicy is policy.DefaultPolicy with the values the subject's policy
// sets.
func decayPolicy(ctx context.Context, tx pgx.Tx, s store.Scope) (policy.Policy, error) {
	d := policy.DefaultPolicy()
	v := struct {
		HalfLifeDays float64 `json:"decay_half_life_days"`
		Threshold    float64 `json:"decay_threshold"`
		MinAgeDays   float64 `json:"decay_min_age_days"`
	}{d.HalfLifeDays, d.Threshold, float64(d.MinAgeDays)}
	if err := readPolicy(ctx, tx, s, &v); err != nil {
		return d, err
	}
	if v.HalfLifeDays <= 0 || v.Threshold < 0 || v.MinAgeDays < 0 || v.MinAgeDays != math.Trunc(v.MinAgeDays) || v.MinAgeDays > 36500 {
		return d, stageFailed("the subject's policy is not valid", errDecayPolicy)
	}
	return policy.Policy{HalfLifeDays: v.HalfLifeDays, Threshold: v.Threshold, MinAgeDays: int(v.MinAgeDays)}, nil
}
