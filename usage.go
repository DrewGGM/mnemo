package mnemo

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/DrewGGM/mnemo/internal/jobs"
	"github.com/DrewGGM/mnemo/internal/provider"
	"github.com/DrewGGM/mnemo/internal/store"
)

// usageTimeout bounds recording a model call, which runs after the call and
// so may outlive the caller's context.
const usageTimeout = 5 * time.Second

// quotaReason is the error a job postponed by its tenant's quota shows.
const quotaReason = "the tenant's daily extraction quota is spent"

// Observer receives what a Memory measures, for the metrics of a service.
// Its methods are called from several goroutines at once and must not block.
type Observer interface {
	// ProviderCall reports a model call made for op (remember, recall,
	// extract, embed or consolidate): what it consumed, how long it took,
	// and err if it failed.
	ProviderCall(op string, u Usage, d time.Duration, err error)
	// Stage reports how long a stage of op took: embed, candidates,
	// fuse, rerank, assemble or total for recall.
	Stage(op, stage string, d time.Duration)
	// Degraded reports a part of op that failed and was skipped: vector
	// or rerank for recall.
	Degraded(op, part string)
	// Job reports how an attempt of a job of kind ended (done, error,
	// postponed or lease_lost) and how long it ran.
	Job(kind, outcome string, d time.Duration)
}

// UsageGroup is the model calls of one operation or model and the tokens
// they consumed.
type UsageGroup struct {
	Key          string
	Calls        int64
	InputTokens  int64
	OutputTokens int64
}

// Stats is the saturation of the queue, over every tenant, and of the pool.
type Stats struct {
	// QueuedJobs counts the jobs waiting to run, ready or not.
	QueuedJobs int64
	// OldestJobWait is how long the ready job that has waited longest has
	// waited.
	OldestJobWait time.Duration
	// ConnsInUse counts the connections of the pool taken at the moment.
	ConnsInUse int32
}

// call is who a model call is for: the scope that pays for it, the
// operation, and the job that makes it, if any.
type call struct {
	scope store.Scope
	op    string
	job   *[16]byte
}

// UsageReport returns the model calls made for the tenant of p in
// [from, to), and only those of its subject when p is bound to one, grouped
// by "operation" or by "model".
func (m *Memory) UsageReport(ctx context.Context, p Principal, from, to time.Time, groupBy string) ([]UsageGroup, error) {
	switch {
	case groupBy != "operation" && groupBy != "model":
		return nil, fmt.Errorf("%w: group_by must be operation or model", ErrInvalidInput)
	case !from.Before(to):
		return nil, fmt.Errorf("%w: from must be before to", ErrInvalidInput)
	}
	groups, err := store.UsageGroups(ctx, m.pool, p.TenantID, p.SubjectID, from, to, groupBy == "model")
	if err != nil {
		return nil, err
	}
	out := make([]UsageGroup, len(groups))
	for i, g := range groups {
		out[i] = UsageGroup(g)
	}
	return out, nil
}

// Stats reads the saturation of the queue and of the pool.
func (m *Memory) Stats(ctx context.Context) (Stats, error) {
	q, err := store.ReadQueueStats(ctx, m.pool)
	if err != nil {
		return Stats{}, err
	}
	return Stats{QueuedJobs: q.Queued, OldestJobWait: q.OldestWait, ConnsInUse: m.pool.Stat().AcquiredConns()}, nil
}

// embed embeds texts for c and records the call.
func (m *Memory) embed(ctx context.Context, c call, texts []string) ([][]float32, error) {
	vecs, u, d, err := m.embedNow(ctx, m.embedder, texts)
	m.charge(ctx, c, u, d, err)
	return vecs, err
}

// embedFor is embed for the handlers of jobs.
func (m *Memory) embedFor(c call) jobs.Embed {
	return func(ctx context.Context, texts []string) ([][]float32, error) { return m.embed(ctx, c, texts) }
}

// embedNow calls e and checks its vectors, without recording
// the call.
func (m *Memory) embedNow(ctx context.Context, e Embedder, texts []string) ([][]float32, Usage, time.Duration, error) {
	start := time.Now()
	vecs, u, err := e.Embed(ctx, texts)
	d := time.Since(start)
	if err == nil {
		err = checkVectors(vecs, len(texts))
	}
	if err != nil {
		return nil, u, d, fmt.Errorf("embed: %w", err)
	}
	return vecs, u, d, nil
}

// checkVectors rejects a vector that pgvector cannot compare: it gives NaN
// as the cosine distance of a zero vector, and a NaN score cannot be written
// as JSON.
func checkVectors(vecs [][]float32, texts int) error {
	if len(vecs) != texts {
		return fmt.Errorf("got %d vectors for %d texts", len(vecs), texts)
	}
	for i, v := range vecs {
		if len(v) != embedDim || !slices.ContainsFunc(v, func(x float32) bool { return x != 0 }) {
			return fmt.Errorf("vector %d has %d dimensions or is all zeros, want %d nonzero", i, len(v), embedDim)
		}
	}
	return nil
}

// charge reports a model call to the observer and stores what it consumed
// in usage_events. A failed call stores a row only if it reports usage, as
// one whose answer was invalid does. Failing to store it is logged and not
// returned: the call's result is good.
func (m *Memory) charge(ctx context.Context, c call, u Usage, d time.Duration, err error) {
	if m.observer != nil {
		m.observer.ProviderCall(c.op, u, d, err)
	}
	if err != nil && u == (Usage{}) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageTimeout)
	defer cancel()
	ev := store.UsageEvent{
		Scope: c.scope, Operation: c.op, Provider: u.Provider, Model: u.Model,
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, Duration: d, JobID: c.job,
	}
	if err := store.RecordUsage(ctx, m.pool, ev); err != nil {
		m.logger.Warn("record the usage of a model call", "operation", c.op, "error", err)
	}
}

// overQuota reports whether the tenant spent its daily extraction tokens,
// and how long until they renew. Without a quota it is never over.
func (m *Memory) overQuota(ctx context.Context, tenantID [16]byte) (time.Duration, bool, error) {
	if m.dailyExtractionTokens <= 0 {
		return 0, false, nil
	}
	spent, left, err := store.ExtractionTokensToday(ctx, m.pool, tenantID)
	if err != nil {
		return 0, false, err
	}
	return left, spent >= m.dailyExtractionTokens, nil
}

// extractJob is the handler of extract jobs: it postpones the job of a
// tenant over its quota to the next day, and charges the calls of the
// extraction to the job's scope.
func (m *Memory) extractJob(ctx context.Context, job store.Job) (jobs.Commit, error) {
	left, over, err := m.overQuota(ctx, job.TenantID)
	switch {
	case err != nil:
		return nil, err
	case over:
		return nil, jobs.Postpone(left, quotaReason)
	}
	c := call{scope: job.Scope(), op: "extract", job: &job.ID}
	return jobs.Extract(m.pool, extractChat{m: m, c: c}, m.embedFor(c))(ctx, job)
}

// embedJob is the handler of embed jobs.
func (m *Memory) embedJob(ctx context.Context, job store.Job) (jobs.Commit, error) {
	return jobs.EmbedEpisodes(m.pool, m.embedFor(call{scope: job.Scope(), op: "embed", job: &job.ID}))(ctx, job)
}

// extractChat lets the extractor call the ChatModel with the request types
// of internal/provider, which internal/extract cannot import from this
// package, and records each call for c.
type extractChat struct {
	m *Memory
	c call
}

func (x extractChat) Complete(ctx context.Context, req provider.ChatRequest) (provider.ChatResponse, error) {
	start := time.Now()
	resp, err := x.m.chat.Complete(ctx, ChatRequest(req))
	x.m.charge(ctx, x.c, resp.Usage, time.Since(start), err)
	return provider.ChatResponse{Text: resp.Text, Usage: provider.Usage(resp.Usage)}, err
}
