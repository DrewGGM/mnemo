package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/store"
)

const (
	// cleanupEvery is how often the worker deletes what outlived its
	// retention (docs/architecture.md §6).
	cleanupEvery = 24 * time.Hour
	// cleanupTimeout bounds one cleanup.
	cleanupTimeout = time.Minute
)

// Cleanup deletes what outlived its retention when it starts and then once a
// day, until ctx ends. It is a periodic task of the worker and not a job,
// because it runs over every tenant and a job belongs to one.
func Cleanup(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) {
	for {
		cleanOnce(ctx, pool, logger)
		t := time.NewTimer(cleanupEvery)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// cleanOnce logs the failure of a cleanup unless ctx ended, as when the
// process stops.
func cleanOnce(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) {
	runCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	r, err := store.Cleanup(runCtx, pool)
	switch {
	case err == nil:
		logger.Info("cleanup", "jobs", r.Jobs, "idempotency_keys", r.IdempotencyKeys, "usage_events", r.UsageEvents)
	case ctx.Err() == nil:
		logger.Error("cleanup", "error", err)
	}
}
