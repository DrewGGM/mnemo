//go:build integration

package mnemo_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

// After its session is summarized, a fact still recalls the message it came
// from, now pointing to the summary (FR-11, FR-14).
func TestFR14_RecallKeepsProvenanceAfterSummary(t *testing.T) {
	outcomes := make(jobOutcomes, 8)
	m := openMetered(t, 0, outcomes)
	m.chat.mu.Lock()
	m.chat.summary = `{"summary": "The user moved to Medellin and works as a nurse."}`
	m.chat.mu.Unlock()
	subject := newSubject(t)
	s := m.mem.Scope(m.tenant, subject)
	if _, err := rememberSession(t, s); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if outcome := <-outcomes; outcome != "done" {
		t.Fatalf("extraction: %s, want done", outcome)
	}
	conn, err := pgx.Connect(t.Context(), m.adminURL)
	if err != nil {
		t.Fatalf("connect as mnemo_admin: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	for _, sql := range []string{
		`UPDATE subjects SET policy = '{"episode_retention_days": 30}' WHERE tenant_id = $1 AND id = $2`,
		`UPDATE episodes SET recorded_at = recorded_at - interval '1 year' WHERE tenant_id = $1 AND subject_id = $2`,
	} {
		if _, err := conn.Exec(t.Context(), sql, m.tenant, subject); err != nil {
			t.Fatalf("set the policy and age the episodes: %v", err)
		}
	}

	first, err := s.Consolidate(t.Context())
	if err != nil {
		t.Fatalf("Consolidate: %v", err)
	}
	if again, err := s.Consolidate(t.Context()); err != nil || again != first {
		t.Errorf("second Consolidate = %x, %v; want the job of the day, %x", again.ID, err, first.ID)
	}
	for _, job := range []string{"consolidation", "summary"} {
		if outcome := <-outcomes; outcome != "done" {
			t.Fatalf("%s job: %s, want done", job, outcome)
		}
	}

	res, err := s.Recall(t.Context(), "Medellin")
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(res.Episodes) != 1 || res.Episodes[0].Role != "summary" {
		t.Fatalf("episodes = %+v, want the summary alone", res.Episodes)
	}
	if len(res.Facts) != 1 || len(res.Facts[0].Sources) != 1 {
		t.Fatalf("facts = %+v, want one fact with one source", res.Facts)
	}
	src := res.Facts[0].Sources[0]
	if src.EpisodeID == nil || *src.EpisodeID != res.Episodes[0].ID || src.SessionID != "s-1" || src.Seq != 1 ||
		src.Role != "user" || !src.OccurredAt.Equal(firstAt) {
		t.Errorf("source = %+v; want the summary's id with the original message's session, seq, role and date", src)
	}
	// A client that resends the summarized messages with their seqs gets a
	// conflict, not an internal error.
	_, err = s.Remember(t.Context(), []mnemo.Message{
		{Role: "user", Content: "I moved to Medellin", OccurredAt: firstAt, Seq: 1},
		{Role: "user", Content: "I started working as a nurse", OccurredAt: secondAt, Seq: 2},
	}, mnemo.WithSession("s-1"))
	if !errors.Is(err, mnemo.ErrEpisodeConflict) {
		t.Errorf("Remember of the summarized seqs: %v, want ErrEpisodeConflict", err)
	}
}

func TestConsolidate_RejectsInvalidSubject(t *testing.T) {
	_, err := openMemory(t).Scope(devTenant, "").Consolidate(t.Context())
	if !errors.Is(err, mnemo.ErrInvalidInput) {
		t.Errorf("Consolidate with an empty subject: %v, want ErrInvalidInput", err)
	}
}

// The tokens of a summary count in the daily quota of extraction (TH-12).
func TestUsage_QuotaCountsSummaries(t *testing.T) {
	outcomes := make(jobOutcomes, 8)
	// An extraction or a summary spends 340 tokens of the chat model.
	m := openMetered(t, 500, outcomes)
	m.chat.mu.Lock()
	m.chat.summary = `{"summary": "The user moved to Medellin."}`
	m.chat.mu.Unlock()
	subject := newSubject(t)
	s := m.mem.Scope(m.tenant, subject)
	if _, err := rememberSession(t, s); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	conn, err := pgx.Connect(t.Context(), m.adminURL)
	if err != nil {
		t.Fatalf("connect as mnemo_admin: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(t.Context(), `UPDATE subjects SET policy = '{"episode_retention_days": 30}' WHERE tenant_id = $1 AND id = $2`,
		m.tenant, subject); err != nil {
		t.Fatalf("set the policy: %v", err)
	}
	if _, err := conn.Exec(t.Context(), `UPDATE episodes SET recorded_at = recorded_at - interval '1 year' WHERE tenant_id = $1`, m.tenant); err != nil {
		t.Fatalf("age the episodes: %v", err)
	}
	if _, err := s.Consolidate(t.Context()); err != nil {
		t.Fatalf("Consolidate: %v", err)
	}
	for _, job := range []string{"extraction", "consolidation", "summary"} {
		if outcome := <-outcomes; outcome != "done" {
			t.Fatalf("%s job: %s, want done", job, outcome)
		}
	}
	res, err := s.Remember(t.Context(), []mnemo.Message{{Role: "user", Content: "I moved to Bogota", OccurredAt: secondAt}},
		mnemo.WithSession("s-2"))
	if err != nil || !res.ExtractionPostponed {
		t.Errorf("Remember after the summary = %+v, %v; want its extraction postponed: the summary spent the quota", res, err)
	}
}

// factsDump is every row of facts of the tenant, as text.
func factsDump(t *testing.T, adminURL string, tenant [16]byte) string {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), adminURL)
	if err != nil {
		t.Fatalf("connect as mnemo_admin: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var dump string
	if err := conn.QueryRow(t.Context(), `SELECT coalesce(string_agg(f::text, E'\n' ORDER BY f.id), '') FROM facts f WHERE tenant_id = $1`,
		tenant).Scan(&dump); err != nil {
		t.Fatalf("dump facts: %v", err)
	}
	return dump
}

func TestRecall_NoWritesWithoutTracking(t *testing.T) {
	outcomes := make(jobOutcomes, 8)
	m := openMetered(t, 0, outcomes)
	s := m.mem.Scope(m.tenant, newSubject(t))
	if _, err := rememberSession(t, s); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	<-outcomes
	before := factsDump(t, m.adminURL, m.tenant)
	res, err := s.Recall(t.Context(), "Medellin", mnemo.WithoutAccessTracking())
	if err != nil || len(res.Facts) == 0 {
		t.Fatalf("Recall = %d facts, %v; want the fact", len(res.Facts), err)
	}
	if after := factsDump(t, m.adminURL, m.tenant); after != before {
		t.Errorf("facts changed by a recall without tracking:\nbefore %s\nafter  %s", before, after)
	}
}

func TestRecall_TracksAccess(t *testing.T) {
	outcomes := make(jobOutcomes, 8)
	m := openMetered(t, 0, outcomes)
	s := m.mem.Scope(m.tenant, newSubject(t))
	if _, err := rememberSession(t, s); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	<-outcomes
	for range 2 {
		if res, err := s.Recall(t.Context(), "Medellin"); err != nil || len(res.Facts) != 1 {
			t.Fatalf("Recall = %d facts, %v; want the fact", len(res.Facts), err)
		}
	}
	n := countAsAdmin(t, m.adminURL, `SELECT count(*) FROM facts WHERE tenant_id = $1 AND access_count = 2 AND last_accessed_at IS NOT NULL`, m.tenant)
	if n != 1 {
		t.Errorf("%d facts with two accesses dated, want 1", n)
	}
}

func TestForget_RejectsInvalidSubject(t *testing.T) {
	_, err := openMemory(t).Scope(devTenant, "").Forget(t.Context())
	if !errors.Is(err, mnemo.ErrInvalidInput) {
		t.Errorf("Forget with an empty subject: %v, want ErrInvalidInput", err)
	}
}

// Forget runs without a ChatModel: a decay pass calls no model.
func TestFR15_ForgetRunsWithoutChat(t *testing.T) {
	outcomes := make(jobOutcomes, 8)
	appURL, adminURL := storetest.IsolatedDB(t)
	pool, err := pgxpool.New(t.Context(), appURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	mem, err := mnemo.Open(t.Context(), pool, mnemo.Config{Embedder: mnemo.FakeEmbedder(1024), Observer: outcomes})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = mem.RunWorker(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	tenant := storetest.TenantIn(t, adminURL)
	ref, err := mem.Scope(tenant, newSubject(t)).Forget(t.Context())
	if err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if outcome := <-outcomes; outcome != "done" {
		t.Fatalf("forget job: %s, want done", outcome)
	}
	job, err := mem.Job(t.Context(), mnemo.Principal{TenantID: tenant}, ref.ID)
	if err != nil || job.Kind != "forget" || string(job.Result) != `{"archived": 0}` {
		t.Errorf("job = %+v, %v; want a done forget job that archived nothing", job, err)
	}
}

func TestFR15_RecallSkipsArchivedUntilSaidAgain(t *testing.T) {
	outcomes := make(jobOutcomes, 8)
	m := openMetered(t, 0, outcomes)
	s := m.mem.Scope(m.tenant, newSubject(t))
	if _, err := rememberSession(t, s); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	<-outcomes
	first, err := s.Recall(t.Context(), "Medellin", mnemo.WithoutAccessTracking())
	if err != nil || len(first.Facts) != 1 {
		t.Fatalf("Recall = %d facts, %v; want the fact", len(first.Facts), err)
	}
	conn, err := pgx.Connect(t.Context(), m.adminURL)
	if err != nil {
		t.Fatalf("connect as mnemo_admin: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(t.Context(), `UPDATE facts SET last_confirmed_at = now() - interval '300 days' WHERE tenant_id = $1`, m.tenant); err != nil {
		t.Fatalf("age the fact: %v", err)
	}
	if _, err := s.Forget(t.Context()); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if outcome := <-outcomes; outcome != "done" {
		t.Fatalf("forget job: %s, want done", outcome)
	}
	if res, err := s.Recall(t.Context(), "Medellin", mnemo.WithoutAccessTracking()); err != nil || len(res.Facts) != 0 {
		t.Fatalf("Recall after forgetting = %+v, %v; want no fact", res.Facts, err)
	}
	if _, err := s.Remember(t.Context(), []mnemo.Message{{Role: "user", Content: "I live in Medellin", OccurredAt: secondAt}},
		mnemo.WithSession("s-2"), mnemo.WaitForExtraction(time.Minute)); err != nil {
		t.Fatalf("Remember again: %v", err)
	}
	res, err := s.Recall(t.Context(), "Medellin", mnemo.WithoutAccessTracking())
	if err != nil || len(res.Facts) != 1 || res.Facts[0].ID != first.Facts[0].ID || res.Facts[0].Status != "active" {
		t.Errorf("Recall after saying it again = %+v, %v; want the same fact, active", res.Facts, err)
	}
}
