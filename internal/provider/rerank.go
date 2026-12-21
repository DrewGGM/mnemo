package provider

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

// RerankTimeout bounds a rerank call, which runs inside every recall that
// asks for it (docs/quality-baseline.md §4).
const RerankTimeout = 1500 * time.Millisecond

// The circuit breaker of the reranker: this many failures in a row keep it
// from being called for breakerPause (ADR-0006).
const (
	breakerFailures = 5
	breakerPause    = 30 * time.Second
)

// Reranker calls a reranker at one URL, without retries, within
// RerankTimeout. It speaks mnemo's own contract, POST {query, documents[]}
// → {scores[]} (ADR-0006), unless the URL names a Workers AI model, whose
// path holds "/@cf/": then POST {query, contexts[{text}]} →
// {result: {response[{id, score}]}}. Usage.Model is the Workers AI model,
// and empty for the own contract.
type Reranker struct {
	ep endpoint
	// workersAI is true for a URL of a Workers AI model.
	workersAI bool
}

// NewReranker checks rawURL; apiKey may be empty for a local server.
func NewReranker(rawURL, apiKey string) (*Reranker, error) {
	ep, err := newEndpoint(rawURL, "", apiKey, "", RerankTimeout)
	if err != nil {
		return nil, err
	}
	ep.retries = 0
	r := &Reranker{ep: ep}
	u, _ := url.Parse(ep.url) // newEndpoint parsed it
	if i := strings.Index(u.Path, "/@cf/"); i >= 0 {
		r.workersAI, r.ep.model = true, u.Path[i+1:]
	}
	return r, nil
}

type rerankBody struct {
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
}

type rerankAnswer struct {
	Scores []float64 `json:"scores"`
}

type workersAIContext struct {
	Text string `json:"text"`
}

type workersAIBody struct {
	Query    string             `json:"query"`
	Contexts []workersAIContext `json:"contexts"`
}

type workersAIAnswer struct {
	Result struct {
		Response []struct {
			ID    int     `json:"id"`
			Score float64 `json:"score"`
		} `json:"response"`
	} `json:"result"`
}

// Rerank returns the scores of docs for query, higher for a document
// closer to it. The own contract answers them in the order of docs, and its
// caller checks there is one per document; a Workers AI answer that misses
// a document or repeats one is an error. The answer reports no tokens:
// Usage only names the provider and the model.
func (r *Reranker) Rerank(ctx context.Context, query string, docs []string) ([]float64, Usage, error) {
	u := Usage{Provider: r.ep.provider, Model: r.ep.model}
	if !r.workersAI {
		var ans rerankAnswer
		if err := r.ep.post(ctx, "rerank", rerankBody{Query: query, Documents: docs}, &ans); err != nil {
			return nil, Usage{}, err
		}
		return ans.Scores, u, nil
	}
	body := workersAIBody{Query: query, Contexts: make([]workersAIContext, len(docs))}
	for i, d := range docs {
		body.Contexts[i].Text = d
	}
	var ans workersAIAnswer
	if err := r.ep.post(ctx, "rerank", body, &ans); err != nil {
		return nil, Usage{}, err
	}
	if len(ans.Result.Response) != len(docs) {
		return nil, Usage{}, fmt.Errorf("rerank: got %d scores for %d documents", len(ans.Result.Response), len(docs))
	}
	scores := make([]float64, len(docs))
	seen := make([]bool, len(docs))
	for _, s := range ans.Result.Response {
		if s.ID < 0 || s.ID >= len(docs) || seen[s.ID] {
			return nil, Usage{}, fmt.Errorf("rerank: document id %d is out of range or repeated", s.ID)
		}
		seen[s.ID] = true
		scores[s.ID] = s.Score
	}
	return scores, u, nil
}

// Breaker is a circuit breaker: after 5 failures in a row it stays open for
// 30 s, and then lets calls through again; one more failure opens it again,
// a success closes it. It is safe for concurrent use.
type Breaker struct {
	mu        sync.Mutex
	now       func() time.Time
	failures  int
	openUntil time.Time
}

// NewBreaker returns a closed Breaker that reads the time from now.
func NewBreaker(now func() time.Time) *Breaker {
	return &Breaker{now: now}
}

// Allow reports whether a call may be made.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.now().Before(b.openUntil)
}

// Record counts how a call that Allow let through ended.
func (b *Breaker) Record(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		b.failures = 0
		return
	}
	if b.failures++; b.failures >= breakerFailures {
		b.openUntil = b.now().Add(breakerPause)
	}
}
