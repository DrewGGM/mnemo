//go:build integration

package mnemo_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo"
)

// countingReranker counts its calls; it scores each document higher than
// the one before, so it reverses the fused order, or answers with err, or,
// with block, waits until ctx is done.
type countingReranker struct {
	calls atomic.Int32
	err   error
	block bool
}

func (r *countingReranker) Rerank(ctx context.Context, _ string, docs []string) ([]float64, mnemo.Usage, error) {
	r.calls.Add(1)
	switch {
	case r.block:
		<-ctx.Done()
		return nil, mnemo.Usage{}, ctx.Err()
	case r.err != nil:
		return nil, mnemo.Usage{}, r.err
	}
	scores := make([]float64, len(docs))
	for i := range docs {
		scores[i] = float64(i + 1)
	}
	return scores, mnemo.Usage{InputTokens: 7, Provider: "fake", Model: "fake"}, nil
}

// openReranked opens a Memory over the shared database that keeps episodes
// only and reranks with r.
func openReranked(t *testing.T, r mnemo.Reranker) *mnemo.Memory {
	t.Helper()
	openMemory(t) // migrates the shared database
	pool, err := pgxpool.New(t.Context(), testURL("MNEMO_TEST_DATABASE_URL", "mnemo_app"))
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	mem, err := mnemo.Open(t.Context(), pool, mnemo.Config{Embedder: mnemo.FakeEmbedder(1024), Reranker: r})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return mem
}

// threeNotes stores three episodes that the query "tea" finds and returns
// the recall without reranking.
func threeNotes(t *testing.T, s *mnemo.Scope) []string {
	t.Helper()
	remember(t, s, "", "green tea in the morning", "black tea after lunch", "tea with Laura")
	return episodeContents(recall(t, s, "tea"))
}

func TestFR10_RerankReordersFusedCandidates(t *testing.T) {
	r := &countingReranker{}
	s := openReranked(t, r).Scope(devTenant, newSubject(t))
	fused := threeNotes(t, s)
	res, err := s.Recall(t.Context(), "tea", mnemo.WithRerank())
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	want := slices.Clone(fused)
	slices.Reverse(want)
	if got := episodeContents(res.Episodes); len(fused) != 3 || !slices.Equal(got, want) {
		t.Errorf("episodes %q, want the fused order %q reversed", got, fused)
	}
	if res.Episodes[0].Score != 3 || len(res.Degraded) != 0 || res.Usage.RerankTokens != 7 || r.calls.Load() != 1 {
		t.Errorf("first score %v, degraded %v, rerank tokens %d, %d calls; want 3, none, 7 and 1",
			res.Episodes[0].Score, res.Degraded, res.Usage.RerankTokens, r.calls.Load())
	}
}

func TestFR10_RerankTimeoutDegrades(t *testing.T) {
	mem := openReranked(t, &countingReranker{block: true})
	mnemo.SetRerankClock(mem, 50*time.Millisecond, time.Now)
	s := mem.Scope(devTenant, newSubject(t))
	fused := threeNotes(t, s)
	res, err := s.Recall(t.Context(), "tea", mnemo.WithRerank())
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if got := episodeContents(res.Episodes); !slices.Equal(got, fused) || !slices.Equal(res.Degraded, []string{"rerank"}) {
		t.Errorf("episodes %q, degraded %v; want the fused order %q and rerank", got, res.Degraded, fused)
	}
}

func TestFR10_WithoutRerankerDegrades(t *testing.T) {
	s := openMemory(t).Scope(devTenant, newSubject(t))
	fused := threeNotes(t, s)
	res, err := s.Recall(t.Context(), "tea", mnemo.WithRerank())
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if got := episodeContents(res.Episodes); !slices.Equal(got, fused) || !slices.Equal(res.Degraded, []string{"rerank"}) {
		t.Errorf("episodes %q, degraded %v; want the fused order and rerank", got, res.Degraded)
	}
}

func TestFR10_BreakerOpensAfterFiveFailures(t *testing.T) {
	r := &countingReranker{err: errors.New("reranker down")}
	mem := openReranked(t, r)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	mnemo.SetRerankClock(mem, time.Second, func() time.Time { return now })
	s := mem.Scope(devTenant, newSubject(t))
	threeNotes(t, s)
	rerank := func() {
		t.Helper()
		res, err := s.Recall(t.Context(), "tea", mnemo.WithRerank())
		if err != nil || !slices.Equal(res.Degraded, []string{"rerank"}) {
			t.Fatalf("Recall: degraded %v, error %v; want rerank and no error", res.Degraded, err)
		}
	}
	for range 6 {
		rerank()
	}
	if n := r.calls.Load(); n != 5 {
		t.Errorf("%d calls, want 5: the sixth recall finds the breaker open", n)
	}
	now = now.Add(30 * time.Second)
	rerank()
	if n := r.calls.Load(); n != 6 {
		t.Errorf("%d calls after 30 s, want 6", n)
	}
}
