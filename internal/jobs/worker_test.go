//go:build integration

package jobs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/provider"
	"github.com/DrewGGM/mnemo/internal/store"
	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

// queue is a database of the test's own, which only its workers claim
// from (ADR-0007, decision 2).
type queue struct {
	pool  *pgxpool.Pool
	admin *pgx.Conn
}

func newQueue(t *testing.T) queue {
	t.Helper()
	appURL, adminURL := storetest.IsolatedDB(t)
	pool, err := store.OpenPool(t.Context(), appURL)
	if err != nil {
		t.Fatalf("OpenPool: %v", err)
	}
	t.Cleanup(pool.Close)
	admin, err := pgx.Connect(t.Context(), adminURL)
	if err != nil {
		t.Fatalf("connect as mnemo_admin: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	return queue{pool: pool, admin: admin}
}

// asAdmin runs sql as mnemo_admin, which dates rows as no worker can.
func (q queue) asAdmin(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := q.admin.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("as mnemo_admin: %v", err)
	}
}

func (q queue) tenant(t *testing.T) [16]byte {
	t.Helper()
	var id [16]byte
	if err := q.admin.QueryRow(t.Context(), "INSERT INTO tenants (name) VALUES (gen_random_uuid()::text) RETURNING id").Scan(&id); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	return id
}

// write stores messages in session s-1 of s and queues their extraction,
// as Remember does, and returns the extract job.
func (q queue) write(t *testing.T, s store.Scope, contents ...string) [16]byte {
	t.Helper()
	w := store.Write{SessionID: "s-1", Extract: true}
	for _, c := range contents {
		w.Episodes = append(w.Episodes, store.NewEpisode{
			Role: "user", Content: c, Trust: "user", OccurredAt: time.Date(2026, 3, 10, 15, 4, 0, 0, time.UTC), Embedding: unitVector(),
		})
	}
	written, err := store.WriteEpisodes(t.Context(), q.pool, s, w)
	if err != nil || written.Job == nil {
		t.Fatalf("WriteEpisodes = %+v, %v; want an extract job", written, err)
	}
	return *written.Job
}

func (q queue) job(t *testing.T, s store.Scope, id [16]byte) store.JobInfo {
	t.Helper()
	j, found, err := store.JobByID(t.Context(), q.pool, s.TenantID, &s.SubjectID, id)
	if err != nil || !found {
		t.Fatalf("JobByID = %v, %v", found, err)
	}
	return j
}

func (q queue) factCount(t *testing.T, s store.Scope) int {
	t.Helper()
	var n int
	if err := q.admin.QueryRow(t.Context(), "SELECT count(*) FROM facts WHERE tenant_id = $1 AND subject_id = $2",
		s.TenantID, s.SubjectID).Scan(&n); err != nil {
		t.Fatalf("count facts: %v", err)
	}
	return n
}

func unitVector() []float32 {
	v := make([]float32, 1024)
	v[0] = 1
	return v
}

func embedUnit(_ context.Context, texts []string) ([][]float32, error) {
	vecs := make([][]float32, len(texts))
	for i := range vecs {
		vecs[i] = unitVector()
	}
	return vecs, nil
}

const oneFact = `{"facts":[{"subject":"user","predicate":"lives_in","object":"Medellin","object_is_entity":true,
	"statement":"The user lives in Medellin","valid_from":"","valid_to":"","confidence":0.9,"source_seq":[1]}]}`

// chatFunc is an extractor that answers with its function.
type chatFunc func(ctx context.Context) (string, error)

func (f chatFunc) Complete(ctx context.Context, _ provider.ChatRequest) (provider.ChatResponse, error) {
	text, err := f(ctx)
	return provider.ChatResponse{Text: text}, err
}

func answer(text string) chatFunc {
	return func(context.Context) (string, error) { return text, nil }
}

func (q queue) worker(handlers map[string]Handler) *Worker {
	return &Worker{Pool: q.pool, Handlers: handlers, Logger: slog.New(slog.DiscardHandler), Concurrency: 1}
}

func (q queue) extractor(chat chatFunc) *Worker {
	return q.worker(map[string]Handler{"extract": Extract(q.pool, chat, embedUnit)})
}

// step claims one job and runs it, and reports whether there was one.
func (w *Worker) step(t *testing.T, ctx context.Context) bool {
	t.Helper()
	job, err := store.ClaimJob(ctx, w.Pool)
	if err != nil {
		t.Fatalf("ClaimJob: %v", err)
	}
	if job == nil {
		return false
	}
	w.run(ctx, *job)
	return true
}

func TestJobs_ExtractStoresFactsAndResult(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	id := q.write(t, s, "I moved to Medellin")
	if !q.extractor(answer(oneFact)).step(t, t.Context()) {
		t.Fatal("no job was claimed")
	}
	if j := q.job(t, s, id); j.Status != "done" || j.Attempts != 1 || string(j.Result) != `{"facts": 1}` || j.Error != nil {
		t.Errorf("job = %s, %d attempts, result %s, error %v; want done after 1 with one fact", j.Status, j.Attempts, j.Result, j.Error)
	}
	if n := q.factCount(t, s); n != 1 {
		t.Errorf("%d facts, want 1", n)
	}
}

func TestJobs_FailedAfterMaxAttempts(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	id := q.write(t, s, "I moved to Medellin")
	w := q.extractor(func(context.Context) (string, error) { return "", errors.New("HTTP 503 from http://model.internal") })
	for attempt := 1; attempt <= 5; attempt++ {
		if !w.step(t, t.Context()) {
			t.Fatalf("attempt %d: no job was claimed", attempt)
		}
		j := q.job(t, s, id)
		want := "queued"
		if attempt == 5 {
			want = "failed"
		}
		if j.Status != want || j.Attempts != attempt || j.Error == nil || *j.Error != "the extraction failed" {
			t.Fatalf("after attempt %d: %s with %d attempts and error %v, want %s with the stage of the failure",
				attempt, j.Status, j.Attempts, j.Error, want)
		}
		var waits bool
		if err := q.admin.QueryRow(t.Context(), "SELECT run_after > now() + interval '1 second' FROM jobs WHERE id = $1", id).Scan(&waits); err != nil || !waits {
			t.Fatalf("after attempt %d the retry does not wait: %v, %v", attempt, waits, err)
		}
		// The database clock dates the retry, so only the database moves it.
		q.asAdmin(t, "UPDATE jobs SET run_after = now() WHERE id = $1", id)
	}
	if w.step(t, t.Context()) {
		t.Error("a failed job was claimed again")
	}
}

// blocked is an extractor that answers only once done is closed, and
// closes started when it is first called.
type blocked struct{ started, done chan struct{} }

func (b blocked) chat(ctx context.Context) (string, error) {
	close(b.started)
	select {
	case <-b.done:
		return oneFact, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func claim(t *testing.T, pool *pgxpool.Pool) store.Job {
	t.Helper()
	job, err := store.ClaimJob(t.Context(), pool)
	if err != nil || job == nil {
		t.Fatalf("ClaimJob = %v, %v; want a job", job, err)
	}
	return *job
}

func TestJobs_LostLeaseIgnored(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	id := q.write(t, s, "I moved to Medellin")
	b := blocked{started: make(chan struct{}), done: make(chan struct{})}
	first, job := q.extractor(b.chat), claim(t, q.pool)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		first.run(t.Context(), job)
	}()
	<-b.started

	q.asAdmin(t, "UPDATE jobs SET locked_at = now() - interval '6 minutes' WHERE id = $1", id)
	if !q.extractor(answer(oneFact)).step(t, t.Context()) {
		t.Fatal("the job whose lease ran out was not claimed again")
	}
	close(b.done)
	<-finished

	if j := q.job(t, s, id); j.Status != "done" || j.Attempts != 2 || string(j.Result) != `{"facts": 1}` {
		t.Errorf("job = %s with %d attempts and result %s, want the second run's: done with 2", j.Status, j.Attempts, j.Result)
	}
	if n := q.factCount(t, s); n != 1 {
		t.Errorf("%d facts after two runs of the job, want 1", n)
	}
}

func TestJobs_ReclaimedAfterCancelDoesNotDuplicateFacts(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	id := q.write(t, s, "I moved to Medellin")
	// The first worker stops halfway: its facts are written in the
	// transaction that would mark the job done, and then its context ends.
	ctx, cancel := context.WithCancel(t.Context())
	extractFacts := Extract(q.pool, answer(oneFact), embedUnit)
	first := q.worker(map[string]Handler{"extract": func(ctx context.Context, job store.Job) (Commit, error) {
		commit, err := extractFacts(ctx, job)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, tx pgx.Tx) (any, error) {
			result, err := commit(ctx, tx)
			cancel()
			return result, err
		}, nil
	}})
	if !first.step(t, ctx) {
		t.Fatal("no job was claimed")
	}
	if j := q.job(t, s, id); j.Status != "running" || j.Attempts != 1 {
		t.Fatalf("after the stop the job is %s with %d attempts, want still running with 1", j.Status, j.Attempts)
	}
	if q.extractor(answer(oneFact)).step(t, t.Context()) {
		t.Fatal("a running job was claimed again before its lease ran out")
	}

	q.asAdmin(t, "UPDATE jobs SET locked_at = now() - interval '6 minutes' WHERE id = $1", id)
	if !q.extractor(answer(oneFact)).step(t, t.Context()) {
		t.Fatal("the job whose lease ran out was not claimed again")
	}
	if j := q.job(t, s, id); j.Status != "done" || j.Attempts != 2 {
		t.Errorf("job = %s with %d attempts, want done with 2", j.Status, j.Attempts)
	}
	if n := q.factCount(t, s); n != 1 {
		t.Errorf("%d facts, want 1", n)
	}
}

func TestJobs_AbandonedNotReclaimed(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	id := q.write(t, s, "I moved to Medellin")
	q.asAdmin(t, "UPDATE jobs SET status = 'running', attempts = 5, locked_at = now() - interval '6 minutes' WHERE id = $1", id)
	if q.extractor(answer(oneFact)).step(t, t.Context()) {
		t.Error("a job that ran out of attempts was claimed again")
	}
	j := q.job(t, s, id)
	if j.Status != "failed" || j.Error == nil || *j.Error != "abandoned" || j.FinishedAt == nil {
		t.Errorf("job = %s, error %v, finished %v; want failed and abandoned", j.Status, j.Error, j.FinishedAt)
	}
}

func TestJobs_DedupeScopedBySubject(t *testing.T) {
	q := newQueue(t)
	tenant := q.tenant(t)
	a, b := store.Scope{TenantID: tenant, SubjectID: "a"}, store.Scope{TenantID: tenant, SubjectID: "b"}
	jobA, jobB := q.write(t, a, "I moved to Medellin"), q.write(t, b, "I moved to Medellin")
	if jobA == jobB {
		t.Fatal("two subjects with the same session and rounds share one job")
	}
	// The same batch queued again gets the job it has.
	var again [16]byte
	err := store.WithScope(t.Context(), q.pool, a, func(tx pgx.Tx) error {
		var err error
		again, err = store.EnqueueJob(t.Context(), tx, "a", "extract", "s-1:1-1", store.Batch{SessionID: "s-1"})
		return err
	})
	if err != nil || again != jobA {
		t.Errorf("EnqueueJob of the same batch = %x, %v; want the existing job %x", again, err, jobA)
	}
	var n int
	if err := q.admin.QueryRow(t.Context(), "SELECT count(*) FROM jobs").Scan(&n); err != nil || n != 2 {
		t.Errorf("%d jobs, %v; want 2", n, err)
	}
}

func TestJobs_ClaimTakesTurns(t *testing.T) {
	q := newQueue(t)
	a, b := q.tenant(t), q.tenant(t)
	// A was claimed before and B never, so B's turn comes first whatever
	// the order of the two tenant identifiers.
	q.asAdmin(t, "INSERT INTO subjects (tenant_id, id) VALUES ($1, 'before')", a)
	q.asAdmin(t, `INSERT INTO jobs (tenant_id, subject_id, kind, dedupe_key, payload, status, attempts, locked_at, finished_at)
		VALUES ($1, 'before', 'extract', 's-1:1-1', '{}', 'done', 1, now() - interval '1 hour', now())`, a)
	for i := range 10 {
		q.write(t, store.Scope{TenantID: a, SubjectID: "s" + string(rune('0'+i))}, "I moved to Medellin")
	}
	jobB := q.write(t, store.Scope{TenantID: b, SubjectID: "s"}, "I moved to Medellin")
	var claimed [][16]byte
	for range 2 {
		job, err := store.ClaimJob(t.Context(), q.pool)
		if err != nil || job == nil {
			t.Fatalf("ClaimJob = %v, %v", job, err)
		}
		claimed = append(claimed, job.ID)
	}
	if claimed[0] != jobB {
		t.Error("tenant B, never claimed, did not get the first turn")
	}
	if slices.Contains(claimed[1:], jobB) {
		t.Error("tenant B's job was claimed twice")
	}
}

func TestJobs_EmbedFillsMissingVectors(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	w := store.Write{SessionID: "s-1", Episodes: []store.NewEpisode{
		{Role: "user", Content: "I moved to Medellin", Trust: "user", OccurredAt: time.Now()},
	}}
	if _, err := store.WriteEpisodes(t.Context(), q.pool, s, w); err != nil {
		t.Fatalf("WriteEpisodes: %v", err)
	}
	if found, err := store.SearchEpisodesByVector(t.Context(), q.pool, s, unitVector(), 40); err != nil || len(found) != 0 {
		t.Fatalf("before the embed job: %d episodes found by vector, %v; want 0", len(found), err)
	}
	if !q.worker(map[string]Handler{"embed": EmbedEpisodes(q.pool, embedUnit)}).step(t, t.Context()) {
		t.Fatal("the write queued no embed job")
	}
	if found, err := store.SearchEpisodesByVector(t.Context(), q.pool, s, unitVector(), 40); err != nil || len(found) != 1 {
		t.Errorf("after the embed job: %d episodes found by vector, %v; want 1", len(found), err)
	}
}

func TestJobs_FailureLogsTheCauseAndKeepsThePhrase(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	id := q.write(t, s, "I moved to Medellin")
	var log bytes.Buffer
	w := q.extractor(func(context.Context) (string, error) { return "", errors.New("HTTP 503 from http://model.internal") })
	w.Logger = slog.New(slog.NewJSONHandler(&log, nil))
	w.step(t, t.Context())
	if j := q.job(t, s, id); j.Error == nil || *j.Error != "the extraction failed" {
		t.Errorf("error = %v, want only the stage that failed", j.Error)
	}
	if !bytes.Contains(log.Bytes(), []byte("http://model.internal")) {
		t.Errorf("the log does not hold the cause:\n%s", log.Bytes())
	}
}

// A worker without the handler of a job's kind puts it back without
// spending an attempt, for another process's worker.
func TestJobs_KindWithoutHandlerIsReleased(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	id := q.write(t, s, "I moved to Medellin")
	w := q.worker(map[string]Handler{"embed": EmbedEpisodes(q.pool, embedUnit)})
	for range 6 {
		if !w.step(t, t.Context()) {
			t.Fatal("no job was claimed")
		}
		q.asAdmin(t, "UPDATE jobs SET run_after = now() WHERE id = $1", id)
	}
	j := q.job(t, s, id)
	if j.Status != "queued" || j.Attempts != 0 || j.Error == nil || *j.Error != "no handler runs extract jobs" {
		t.Errorf("job = %s with %d attempts and error %v, want queued with none spent and the reason", j.Status, j.Attempts, j.Error)
	}
	if !q.extractor(answer(oneFact)).step(t, t.Context()) || q.job(t, s, id).Status != "done" {
		t.Error("a worker with the handler did not run the released job")
	}
}

func TestJobs_RunStopsWhenContextEnds(t *testing.T) {
	q := newQueue(t)
	s := store.Scope{TenantID: q.tenant(t), SubjectID: "s"}
	id := q.write(t, s, "I moved to Medellin")
	ctx, cancel := context.WithCancel(t.Context())
	w := q.extractor(answer(oneFact))
	w.Idle = func(ctx context.Context, _ time.Duration) {
		// The job is done by the first idle wait: only one is queued.
		cancel()
		<-ctx.Done()
	}
	w.Run(ctx)
	if j := q.job(t, s, id); j.Status != "done" {
		t.Errorf("job = %s after Run, want done", j.Status)
	}
}
