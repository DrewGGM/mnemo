// Package jobs runs the job queue of PostgreSQL (ADR-0005): the worker
// claims jobs of every tenant in turn and runs the handler of each kind.
package jobs

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/store"
)

const (
	// handlerTimeout is shorter than the 5-minute lease of a claim, so a
	// handler ends before another cycle may claim its job again (ADR-0007,
	// decision 2).
	handlerTimeout = 4 * time.Minute
	// pollInterval is how long the worker waits for a job to be ready
	// when none is.
	pollInterval = time.Second
	// firstBackoff is the wait before the second attempt; each later one
	// doubles it.
	firstBackoff = 2 * time.Second
	// recordTimeout bounds recording a failed attempt, which runs after the
	// handler's deadline may have passed.
	recordTimeout = 5 * time.Second
	// unhandledWait is how long a job of a kind without handler waits
	// before a worker claims it again.
	unhandledWait = time.Minute
	// DefaultConcurrency is how many jobs a worker runs at once (ADR-0005),
	// which also bounds the concurrent calls to the models.
	DefaultConcurrency = 4
	// busyWait is the least an extract job waits, plus up to as much again
	// at random, before a worker claims it again while the worker runs
	// another extraction of its subject: long enough that a subject with
	// many queued jobs does not keep the worker claiming and releasing them.
	busyWait = 5 * time.Second
)

// Handler runs the slow part of a job, such as a model call, outside any
// transaction, and returns the Commit that stores its outcome.
type Handler func(ctx context.Context, job store.Job) (Commit, error)

// Commit stores the outcome of a job in tx, the transaction that marks the
// job done, and returns the job's result: a job's writes and its state
// commit together, so a job claimed again after its lease ran out never
// stores its outcome twice. A failure is recorded as "storing the result
// failed" unless the Commit names its stage with stageFailed.
type Commit func(ctx context.Context, tx pgx.Tx) (result any, err error)

// Worker claims jobs and runs them with the handler of their kind.
type Worker struct {
	Pool     *pgxpool.Pool
	Handlers map[string]Handler
	// Logger records why attempts fail; the job keeps only a phrase that a
	// client may read.
	Logger *slog.Logger
	// Concurrency is the most jobs run at once.
	Concurrency int
	// Idle waits up to d before the worker claims again when no job was
	// ready; it may return early, when a job is queued.
	Idle func(ctx context.Context, d time.Duration)
	// Changed, if not nil, is called after each change of a job's state.
	Changed func()
	// Ran, if not nil, receives how each attempt ended, once its state is
	// recorded: done, error, postponed or lease_lost, and how long it took
	// from its claim.
	Ran func(kind, outcome string, d time.Duration)

	// extracting holds the scopes whose extraction runs, so that the jobs of
	// a subject see each other's facts (Extract) instead of finding them
	// changed at commit and paying for the extraction again.
	extracting sync.Map
}

// Postpone returns the error with which a Handler puts its job back in the
// queue for wait, without spending the attempt, recording reason as the
// job's error: the job cannot run yet, as when its tenant is over its daily
// quota.
func Postpone(wait time.Duration, reason string) error {
	return &postponed{wait: wait, reason: reason}
}

type postponed struct {
	wait   time.Duration
	reason string
}

func (p *postponed) Error() string { return "postponed: " + p.reason }

// Run claims and runs jobs until ctx ends, and then waits for the jobs it
// is running, whose handlers see ctx end too.
func (w *Worker) Run(ctx context.Context) {
	slots := make(chan struct{}, max(w.Concurrency, 1))
	var running sync.WaitGroup
	defer running.Wait()
	for {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		job, err := store.ClaimJob(ctx, w.Pool)
		if err != nil || job == nil {
			<-slots
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				w.Logger.Error("claim job", "error", err)
			}
			w.Idle(ctx, pollInterval)
			continue
		}
		running.Go(func() {
			defer func() { <-slots }()
			w.run(ctx, *job)
		})
	}
}

// run runs a claimed job and records its outcome. If ctx ends first, as
// when the process stops, it records nothing: the job is claimed again
// when its lease runs out. A job of a kind without handler goes back to
// the queue without spending an attempt, for a worker that has one: several
// processes may share the database with different models configured. So
// does an extract job of a subject whose extraction this worker runs.
func (w *Worker) run(ctx context.Context, job store.Job) {
	log := w.Logger.With("job", job.ID, "kind", job.Kind, "attempt", job.Attempt)
	handle, ok := w.Handlers[job.Kind]
	if !ok {
		log.Warn("no handler for the job's kind; it is released for a worker that has one")
		w.release(ctx, log, job, &postponed{wait: unhandledWait, reason: "no handler runs " + job.Kind + " jobs"})
		return
	}
	start := time.Now()
	if job.Kind == "extract" {
		if _, busy := w.extracting.LoadOrStore(job.Scope(), true); busy {
			w.release(ctx, log, job, &postponed{wait: busyWait + rand.N(busyWait), reason: "another extraction of the subject is running"})
			w.ran(job, "postponed", start)
			return
		}
		defer w.extracting.Delete(job.Scope())
	}
	err := w.attempt(ctx, job, handle)
	var p *postponed
	switch {
	case err == nil:
		w.ran(job, "done", start)
		w.changed()
		return
	case errors.Is(err, store.ErrLeaseLost):
		w.ran(job, "lease_lost", start)
		log.Warn("job claimed again before it finished; its outcome is discarded")
		return
	case ctx.Err() != nil:
		return
	case errors.As(err, &p):
		log.Info("job postponed", "reason", p.reason, "wait", p.wait)
		w.release(ctx, log, job, p)
		w.ran(job, "postponed", start)
		return
	}
	log.Warn("job attempt failed", "error", err)
	w.record(ctx, log, func(ctx context.Context) error {
		return store.RetryJob(ctx, w.Pool, job, backoff(job.Attempt), publicError(err))
	})
	w.ran(job, "error", start)
}

// release puts the job back in the queue as p says.
func (w *Worker) release(ctx context.Context, log *slog.Logger, job store.Job, p *postponed) {
	w.record(ctx, log, func(ctx context.Context) error {
		return store.ReleaseJob(ctx, w.Pool, job, p.wait, p.reason)
	})
}

func (w *Worker) ran(job store.Job, outcome string, start time.Time) {
	if w.Ran != nil {
		w.Ran(job.Kind, outcome, time.Since(start))
	}
}

// record changes the job's state with change, in a context of its own: the
// handler's deadline may have passed.
func (w *Worker) record(ctx context.Context, log *slog.Logger, change func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	switch err := change(ctx); {
	case err == nil:
		w.changed()
	case errors.Is(err, store.ErrLeaseLost):
		log.Warn("job claimed again before its state was recorded")
	default:
		log.Error("record the job's state", "error", err)
	}
}

func (w *Worker) attempt(ctx context.Context, job store.Job, handle Handler) error {
	ctx, cancel := context.WithTimeout(ctx, handlerTimeout)
	defer cancel()
	commit, err := handle(ctx, job)
	if err != nil {
		return err
	}
	return store.FinishJob(ctx, w.Pool, job, func(tx pgx.Tx) (any, error) {
		result, err := commit(ctx, tx)
		var named *stageError
		if err != nil && !errors.As(err, &named) {
			return nil, stageFailed("storing the result failed", err)
		}
		return result, err
	})
}

func (w *Worker) changed() {
	if w.Changed != nil {
		w.Changed()
	}
}

// backoff is the wait after a failed attempt: 2 s, then twice the last.
func backoff(attempt int) time.Duration {
	return firstBackoff << (attempt - 1)
}

// stageError says which stage of a job failed. That phrase is what the
// job's error column keeps, because clients read it (GET /v1/jobs/{id}) and
// the cause may hold SQL or the address of a model; the cause goes to the
// log.
type stageError struct {
	stage string
	err   error
}

func (e *stageError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *stageError) Unwrap() error { return e.err }

func stageFailed(stage string, err error) error { return &stageError{stage: stage, err: err} }

// publicError is what a client may read of err.
func publicError(err error) string {
	var se *stageError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.As(err, &se):
		return se.stage
	}
	return "internal error"
}
