//go:build integration

package mnemo_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/DrewGGM/mnemo"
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
