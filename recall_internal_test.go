package mnemo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/DrewGGM/mnemo/internal/provider"
	"github.com/DrewGGM/mnemo/internal/store"
)

// scriptedReranker scores each document with score, or fails with err, and
// keeps the documents of its calls.
type scriptedReranker struct {
	score func(doc string) float64
	err   error
	calls [][]string
}

func (r *scriptedReranker) Rerank(_ context.Context, _ string, docs []string) ([]float64, Usage, error) {
	r.calls = append(r.calls, docs)
	if r.err != nil {
		return nil, Usage{}, r.err
	}
	scores := make([]float64, len(docs))
	for i, d := range docs {
		scores[i] = r.score(d)
	}
	return scores, Usage{InputTokens: len(docs), Provider: "fake", Model: "fake"}, nil
}

func rerankScope(r Reranker) *Scope {
	m := &Memory{reranker: r, rerankTimeout: time.Second, rerankBreaker: provider.NewBreaker(time.Now), logger: slog.New(slog.DiscardHandler)}
	return &Scope{m: m}
}

// candidates returns n facts and n episodes in fused order, f0 and e0 first,
// with fused scores that go down.
func candidates(n int) ([]store.FoundFact, []store.FoundEpisode) {
	facts := make([]store.FoundFact, n)
	eps := make([]store.FoundEpisode, n)
	for i := range n {
		facts[i] = store.FoundFact{Statement: fmt.Sprintf("f%d", i), Score: 1 / float64(61+i)}
		eps[i] = store.FoundEpisode{Content: fmt.Sprintf("e%d", i), Score: 1 / float64(61+i)}
	}
	return facts, eps
}

func factTexts(facts []store.FoundFact) []string {
	out := make([]string, len(facts))
	for i, f := range facts {
		out[i] = f.Statement
	}
	return out
}

func episodeTexts(eps []store.FoundEpisode) []string {
	out := make([]string, len(eps))
	for i, e := range eps {
		out[i] = e.Content
	}
	return out
}

// lastFactFirst scores a fact by its number and an episode by minus its
// number, so the facts come back reversed and the episodes in order.
func lastFactFirst(doc string) float64 {
	var n float64
	_, _ = fmt.Sscanf(doc[1:], "%g", &n)
	if doc[0] == 'e' {
		return -n
	}
	return n
}

func TestRerank_ReordersTheFirst50OfEachList(t *testing.T) {
	r := &scriptedReranker{score: lastFactFirst}
	facts, eps := candidates(60)
	gotFacts, gotEps, rr := rerankScope(r).rerank(t.Context(), "q", facts, eps, true)
	if len(r.calls) != 1 {
		t.Fatalf("%d calls, want 1", len(r.calls))
	}
	fused := append(factTexts(facts[:50]), episodeTexts(eps[:50])...)
	if !slices.Equal(r.calls[0], fused) {
		t.Errorf("sent %q, want the first 50 facts and then the first 50 episodes", r.calls[0])
	}
	if len(gotFacts) != 50 || gotFacts[0].Statement != "f49" || gotFacts[49].Statement != "f0" || gotFacts[0].Score != 49 {
		t.Errorf("facts %q (first score %v), want f49 to f0 by the reranker's scores", factTexts(gotFacts), gotFacts[0].Score)
	}
	if len(gotEps) != 50 || gotEps[0].Content != "e0" || gotEps[49].Content != "e49" || gotEps[49].Score != -49 {
		t.Errorf("episodes %q (last score %v), want e0 to e49 by the reranker's scores", episodeTexts(gotEps), gotEps[49].Score)
	}
	if !rr.called || rr.degraded || rr.err != nil || rr.usage.InputTokens != 100 {
		t.Errorf("reranking %+v, want one call that did not degrade", rr)
	}
}

func TestRerank_EqualScoresKeepTheFusedOrder(t *testing.T) {
	// Even numbers score 1 and odd ones 0: the evens first and then the
	// odds, each in the fused order, which an unstable sort of 50 breaks.
	parity := func(doc string) float64 {
		var n int
		_, _ = fmt.Sscanf(doc[1:], "%d", &n)
		return float64(1 - n%2)
	}
	facts, eps := candidates(50)
	gotFacts, gotEps, _ := rerankScope(&scriptedReranker{score: parity}).rerank(t.Context(), "q", facts, eps, true)
	var want []string
	for _, odd := range []int{0, 1} {
		for i := odd; i < 50; i += 2 {
			want = append(want, fmt.Sprintf("f%d", i))
		}
	}
	if got := factTexts(gotFacts); !slices.Equal(got, want) {
		t.Errorf("facts %q, want %q", got, want)
	}
	if got := episodeTexts(gotEps); got[0] != "e0" || got[24] != "e48" || got[25] != "e1" || got[49] != "e49" {
		t.Errorf("episodes %q, want the evens and then the odds in fused order", got)
	}
}

func TestRerank_DegradesAndKeepsTheFusedLists(t *testing.T) {
	cases := map[string]Reranker{
		"error":        &scriptedReranker{err: errors.New("down")},
		"short answer": rerankerFunc(func([]string) []float64 { return []float64{1} }),
		"NaN":          rerankerFunc(func(docs []string) []float64 { return slices.Repeat([]float64{math.NaN()}, len(docs)) }),
		"infinite":     rerankerFunc(func(docs []string) []float64 { return slices.Repeat([]float64{math.Inf(1)}, len(docs)) }),
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			facts, eps := candidates(60)
			gotFacts, gotEps, rr := rerankScope(r).rerank(t.Context(), "q", facts, eps, true)
			if !rr.called || !rr.degraded || rr.err == nil {
				t.Errorf("reranking %+v, want a call that degraded", rr)
			}
			if !slices.Equal(factTexts(gotFacts), factTexts(facts)) || !slices.Equal(episodeTexts(gotEps), episodeTexts(eps)) {
				t.Error("the fused lists changed")
			}
		})
	}
}

// rerankerFunc answers with scores of the documents.
type rerankerFunc func(docs []string) []float64

func (f rerankerFunc) Rerank(_ context.Context, _ string, docs []string) ([]float64, Usage, error) {
	return f(docs), Usage{}, nil
}

func TestRerank_NotAskedOrNothingToRerank(t *testing.T) {
	r := &scriptedReranker{score: lastFactFirst}
	s := rerankScope(r)
	facts, eps := candidates(2)
	if f, e, rr := s.rerank(t.Context(), "q", facts, eps, false); rr != (reranking{}) || len(f) != 2 || len(e) != 2 {
		t.Errorf("not asked: reranking %+v", rr)
	}
	if _, _, rr := s.rerank(t.Context(), "q", nil, nil, true); rr != (reranking{}) {
		t.Errorf("no candidates: reranking %+v", rr)
	}
	if len(r.calls) != 0 {
		t.Errorf("%d calls, want none", len(r.calls))
	}
}

func TestRerank_WithoutRerankerDegrades(t *testing.T) {
	facts, eps := candidates(2)
	_, _, rr := rerankScope(nil).rerank(t.Context(), "q", facts, eps, true)
	if rr.called || !rr.degraded {
		t.Errorf("reranking %+v, want degraded without a call", rr)
	}
}

// blockingReranker answers when ctx is done.
type blockingReranker struct{}

func (blockingReranker) Rerank(ctx context.Context, _ string, _ []string) ([]float64, Usage, error) {
	<-ctx.Done()
	return nil, Usage{}, ctx.Err()
}

func TestRerank_TimeoutDegradesAndCountsAsFailure(t *testing.T) {
	s := rerankScope(blockingReranker{})
	s.m.rerankTimeout = 10 * time.Millisecond
	facts, eps := candidates(2)
	for range 5 {
		if _, _, rr := s.rerank(t.Context(), "q", facts, eps, true); !rr.degraded || !errors.Is(rr.err, context.DeadlineExceeded) {
			t.Fatalf("reranking %+v, want degraded by the deadline", rr)
		}
	}
	if s.m.rerankBreaker.Allow() {
		t.Error("five timeouts did not open the circuit breaker")
	}
}

func TestRerank_CallerCancelDoesNotCountAsFailure(t *testing.T) {
	s := rerankScope(blockingReranker{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	facts, eps := candidates(2)
	for range 5 {
		s.rerank(ctx, "q", facts, eps, true)
	}
	if !s.m.rerankBreaker.Allow() {
		t.Error("calls the caller cancelled opened the circuit breaker")
	}
}
