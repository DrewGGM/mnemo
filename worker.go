package mnemo

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/DrewGGM/mnemo/internal/jobs"
	"github.com/DrewGGM/mnemo/internal/store"
)

// jobPollInterval is how often a write waiting for its job reads the job's
// state when no worker of this process says it changed: the worker may be
// another process's.
const jobPollInterval = time.Second

// Job is a job of the queue: the extraction of a write's facts, or another
// task the service runs after answering.
type Job struct {
	ID [16]byte
	// Kind is extract, embed, consolidate, forget or purge.
	Kind string
	// Status is queued, running, done, failed or cancelled.
	Status   string
	Attempts int
	// Error says which stage of the last failed attempt failed; "" if none
	// failed since it last ran.
	Error string
	// Result is the JSON the job returned when done, such as {"facts": 2};
	// nil until then.
	Result     json.RawMessage
	CreatedAt  time.Time
	FinishedAt *time.Time
}

// RunWorker runs the jobs that writes queue, up to four at once, taking
// turns between tenants, until ctx ends; then it waits for the jobs it is
// running, which see ctx end too, and returns nil. A failed attempt is
// retried with a growing wait, up to five attempts. Without a ChatModel,
// extract and consolidate jobs go back to the queue without spending an
// attempt, for the worker of a process that has one; so do, until the next
// UTC day, those of a tenant over its daily extraction tokens. Once a day, starting now, it
// also deletes what outlived its retention, over every tenant: ended jobs
// after 30 days, except failed extract jobs, idempotency keys after 24 hours
// and usage events after 180 days.
func (m *Memory) RunWorker(ctx context.Context) error {
	handlers := map[string]jobs.Handler{"embed": m.embedJob, "forget": jobs.Forget()}
	if m.chat != nil {
		handlers["extract"], handlers["consolidate"] = m.extractJob, m.consolidateJob
	}
	w := jobs.Worker{
		Pool: m.pool, Handlers: handlers, Logger: m.logger, Concurrency: jobs.DefaultConcurrency,
		Idle: m.idle, Changed: m.finished.broadcast,
	}
	if m.observer != nil {
		w.Ran = m.observer.Job
	}
	var wg sync.WaitGroup
	wg.Go(func() { jobs.Cleanup(ctx, m.pool, m.logger) })
	w.Run(ctx)
	wg.Wait()
	return nil
}

// Job returns the job id if it belongs to the tenant of p and, when p is
// bound to a subject, to that subject; otherwise ErrNotFound.
func (m *Memory) Job(ctx context.Context, p Principal, id [16]byte) (Job, error) {
	j, found, err := store.JobByID(ctx, m.pool, p.TenantID, p.SubjectID, id)
	switch {
	case err != nil:
		return Job{}, err
	case !found:
		return Job{}, ErrNotFound
	}
	return toJob(j), nil
}

func toJob(j store.JobInfo) Job {
	job := Job{ID: j.ID, Kind: j.Kind, Status: j.Status, Attempts: j.Attempts, Result: j.Result, CreatedAt: j.CreatedAt, FinishedAt: j.FinishedAt}
	if j.Error != nil {
		job.Error = *j.Error
	}
	return job
}

// idle waits up to d, or until a write of this process queues a job.
func (m *Memory) idle(ctx context.Context, d time.Duration) {
	queued := m.queued.next()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	case <-queued:
	}
}

// waitForJob waits up to d for the job id of scope to end, and returns it
// with ended true if it did. A failure to read the job's state is logged
// and ends the wait without an answer: the write is stored already, and an
// error would invite the caller to store it again.
func (m *Memory) waitForJob(ctx context.Context, scope store.Scope, id [16]byte, d time.Duration) (Job, bool) {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	for {
		// Taken before reading the state, so a change in between wakes it.
		changed := m.finished.next()
		j, found, err := store.JobByID(ctx, m.pool, scope.TenantID, &scope.SubjectID, id)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				m.logger.Warn("read the state of a job", "job", id, "error", err)
			}
			return Job{}, false
		case !found:
			m.logger.Warn("a write's job does not exist", "job", id)
			return Job{}, false
		case j.Status == "done" || j.Status == "failed" || j.Status == "cancelled":
			return toJob(j), true
		}
		t := time.NewTimer(jobPollInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return Job{}, false
		case <-changed:
		case <-t.C:
		}
		t.Stop()
	}
}

// signal wakes every goroutine waiting on it at once.
type signal struct {
	mu sync.Mutex
	ch chan struct{}
}

// next returns a channel that is closed at the next broadcast.
func (s *signal) next() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch == nil {
		s.ch = make(chan struct{})
	}
	return s.ch
}

func (s *signal) broadcast() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch != nil {
		close(s.ch)
		s.ch = nil
	}
}
