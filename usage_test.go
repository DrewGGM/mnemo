//go:build integration

package mnemo_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

// meteredChat answers every call with answer, or with summary a request
// for a summary, and reports fixed usage.
type meteredChat struct {
	answer  string
	summary string
	mu      sync.Mutex
	n       int
}

func (c *meteredChat) Complete(_ context.Context, req mnemo.ChatRequest) (mnemo.ChatResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	text := c.answer
	if strings.Contains(string(req.JSONSchema), `"summary"`) {
		text = c.summary
	}
	return mnemo.ChatResponse{Text: text, Usage: mnemo.Usage{InputTokens: 300, OutputTokens: 40, Provider: "fake", Model: "fake-chat"}}, nil
}

func (c *meteredChat) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// countingEmbedder is the fake embedder, counting its calls.
type countingEmbedder struct {
	mnemo.Embedder
	mu sync.Mutex
	n  int
}

func (e *countingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, mnemo.Usage, error) {
	e.mu.Lock()
	e.n++
	e.mu.Unlock()
	return e.Embedder.Embed(ctx, texts)
}

func (e *countingEmbedder) calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.n
}

// metered is a Memory over a database of its own whose worker runs until the
// test ends, with the models it counts.
type metered struct {
	mem      *mnemo.Memory
	chat     *meteredChat
	embedder *countingEmbedder
	adminURL string
	tenant   [16]byte
}

func openMetered(t *testing.T, dailyTokens int64, observer mnemo.Observer) metered {
	t.Helper()
	appURL, adminURL := storetest.IsolatedDB(t)
	pool, err := pgxpool.New(t.Context(), appURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	m := metered{
		chat:     &meteredChat{answer: recordedAnswer(t, answerFact("The user lives in Medellin", "", 1))},
		embedder: &countingEmbedder{Embedder: mnemo.FakeEmbedder(1024)},
		adminURL: adminURL, tenant: storetest.TenantIn(t, adminURL),
	}
	m.mem, err = mnemo.Open(t.Context(), pool, mnemo.Config{
		Chat: m.chat, Embedder: m.embedder, DailyExtractionTokens: dailyTokens, Observer: observer,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = m.mem.RunWorker(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	return m
}

type usageRow struct {
	Operation, Provider, Model string
	InputTokens, OutputTokens  int
	HasJob                     bool
}

// usageRows reads the usage events of the tenant as mnemo_admin.
func (m metered) usageRows(t *testing.T) []usageRow {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), m.adminURL)
	if err != nil {
		t.Fatalf("connect as mnemo_admin: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	rows, err := conn.Query(t.Context(), `SELECT operation, provider, model, input_tokens, output_tokens, job_id IS NOT NULL
		FROM usage_events WHERE tenant_id = $1 ORDER BY id`, m.tenant)
	if err != nil {
		t.Fatalf("read usage_events: %v", err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[usageRow])
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	return got
}

func TestUsage_EveryProviderCallRecorded(t *testing.T) {
	m := openMetered(t, 0, nil)
	s := m.mem.Scope(m.tenant, newSubject(t))
	if _, err := rememberSession(t, s); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	recallFacts(t, s)

	rows := m.usageRows(t)
	if calls := m.chat.calls() + m.embedder.calls(); len(rows) != calls {
		t.Fatalf("usage_events has %d rows for %d model calls: %+v", len(rows), calls, rows)
	}
	// Embedding the episodes, the extractor's call, embedding its fact and
	// embedding the query; the fake embedder counts a token per 4 characters.
	want := []usageRow{
		{"remember", "fake", "fake", 0, 0, false},
		{"extract", "fake", "fake-chat", 300, 40, true},
		{"extract", "fake", "fake", 0, 0, true},
		{"recall", "fake", "fake", 0, 0, false},
	}
	for i, r := range rows {
		w := want[i]
		if w.InputTokens == 0 && r.InputTokens > 0 {
			w.InputTokens = r.InputTokens
		}
		if r != w {
			t.Errorf("row %d = %+v, want %+v", i, r, w)
		}
	}
}

// jobOutcomes is an Observer that passes on how each job's attempt ended.
type jobOutcomes chan string

func (jobOutcomes) ProviderCall(string, mnemo.Usage, time.Duration, error) {}
func (jobOutcomes) Stage(string, string, time.Duration)                    {}
func (jobOutcomes) Degraded(string, string)                                {}
func (o jobOutcomes) Job(_, outcome string, _ time.Duration)               { o <- outcome }

func TestUsage_QuotaPostponesExtraction(t *testing.T) {
	outcomes := make(jobOutcomes, 8)
	// The first extraction's call alone spends 340 tokens.
	m := openMetered(t, 300, outcomes)
	s := m.mem.Scope(m.tenant, newSubject(t))
	if _, err := rememberSession(t, s); err != nil {
		t.Fatalf("first Remember: %v", err)
	}
	if outcome := <-outcomes; outcome != "done" {
		t.Fatalf("first extraction: %s, want done", outcome)
	}
	calls := m.chat.calls()

	res, err := s.Remember(t.Context(), []mnemo.Message{{Role: "user", Content: "I moved to Bogota", OccurredAt: secondAt}},
		mnemo.WithSession("s-2"), mnemo.WaitForExtraction(time.Minute))
	if err != nil || !res.ExtractionPostponed || res.ExtractionDone || res.JobID == nil {
		t.Fatalf("Remember over the quota = %+v, %v; want stored, postponed and not done", res, err)
	}
	if outcome := <-outcomes; outcome != "postponed" {
		t.Fatalf("extraction over the quota: %s, want postponed", outcome)
	}
	job, err := m.mem.Job(t.Context(), mnemo.Principal{TenantID: m.tenant}, *res.JobID)
	if err != nil || job.Status != "queued" || job.Attempts != 0 || !strings.Contains(job.Error, "quota") {
		t.Errorf("job over the quota = %+v, %v; want queued, no attempt spent, and the quota as its error", job, err)
	}
	if got := m.chat.calls(); got != calls {
		t.Errorf("extractor calls over the quota = %d, want %d", got, calls)
	}
	if eps := recall(t, s, "Bogota"); len(eps) == 0 {
		t.Error("the episode over the quota is not recallable")
	}
}
