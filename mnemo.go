// Package mnemo is long-term memory for LLM agents, stored in PostgreSQL:
// it keeps every message of a subject as an episode, extracts the facts the
// messages state, and recalls the facts and episodes closest to a query.
package mnemo

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/provider"
	"github.com/DrewGGM/mnemo/internal/retrieve"
	"github.com/DrewGGM/mnemo/internal/store"
)

// embedDim is fixed by the vector(1024) columns of the schema (ADR-0006).
const embedDim = 1024

// recallCandidates is the most candidates each source returns
// (docs/architecture.md §9).
const (
	recallCandidates = 40
	defaultMaxTokens = 1500
)

// recallRRFK is the k of reciprocal rank fusion (docs/architecture.md §9).
const recallRRFK = 60

// defaultEvidenceSimilarity is the cosine similarity under which a vector
// candidate is no evidence (docs/architecture.md §9).
const defaultEvidenceSimilarity = 0.25

// rerankCandidates is how many of the first fused facts, and of the first
// fused episodes, WithRerank sends to the reranker (docs/architecture.md §4
// and §9).
const rerankCandidates = 50

// recallSources are the sources Recall can search, and searches without the
// Sources option.
var recallSources = []Source{SourceFactsVector, SourceFactsFTS, SourceFactsGraph, SourceEpisodesVector, SourceEpisodesFTS}

// The page sizes of Scope.Facts (docs/architecture.md §7).
const (
	defaultFactsPage = 50
	maxFactsPage     = 200
)

// statuses are the statuses of a fact.
var statuses = []string{"active", "superseded", "retracted", "archived", "quarantined"}

// maxContentBytes matches the CHECK on episodes.content in 0001_init.sql.
const maxContentBytes = 32768

// maxIDBytes bounds subject and session identifiers, which are keys of
// btree indexes with a size limit per entry.
const maxIDBytes = 256

// maxMessages is the most messages one Remember call takes (TH-11).
const maxMessages = 200

// ErrInvalidInput reports arguments that Remember or Recall reject before
// touching storage; the error text names the offending field.
var ErrInvalidInput = errors.New("invalid input")

// ErrExtraction reports that Remember stored the messages but their
// extraction job failed for good; the episodes are kept and recallable.
var ErrExtraction = errors.New("fact extraction failed")

// ErrUnavailable reports that the database could not be reached or did not
// answer in time; retrying later may succeed.
var ErrUnavailable = store.ErrUnavailable

// ErrConflict reports a write that contradicts an earlier one; the two
// errors below wrap it.
var ErrConflict = store.ErrConflict

// ErrIdempotencyConflict reports an idempotency key that the subject used
// in the last 24 hours with other messages.
var ErrIdempotencyConflict = store.ErrIdempotencyConflict

// ErrEpisodeConflict reports a message whose session and seq are stored
// with another role or content, or were replaced by a summary (FR-14).
var ErrEpisodeConflict = store.ErrEpisodeConflict

// Config holds the models Memory uses.
type Config struct {
	// Chat extracts facts. Without it the memory keeps episodes only.
	Chat ChatModel
	// Embedder embeds episodes, facts and queries. Required; its Dim must
	// be 1024.
	Embedder Embedder
	// RecallEmbedder, if not nil, embeds the queries of Recall instead of
	// Embedder: the same model with fewer retries, such as
	// OpenAICompatibleRecallEmbedder, so that a provider that is down
	// degrades recall quickly instead of slowing it. Its Dim must be 1024.
	RecallEmbedder Embedder
	// Reranker, if not nil, reorders the fused candidates of Recall with
	// WithRerank.
	Reranker Reranker
	// Logger records what a caller does not see: the failed attempts of
	// jobs, the writes stored without embeddings, the model calls whose
	// usage could not be stored and the daily cleanup. Nil discards it.
	Logger *slog.Logger
	// Observer, if not nil, receives the model calls, the stages of recall
	// and the jobs' attempts, for metrics.
	Observer Observer
	// DailyExtractionTokens caps the tokens that the extraction and the
	// session summaries of one tenant consume in a UTC day (TH-12). Past it,
	// writes are stored and their extraction, like consolidation, waits for
	// the next day. Zero or less is no cap.
	DailyExtractionTokens int64
	// EvidenceSimilarity is the cosine similarity to the query that the
	// nearest vector candidate of Recall must reach to count as evidence
	// when no lexical or graph source finds anything (FR-12); zero takes
	// 0.25.
	EvidenceSimilarity float64
}

// Memory stores and recalls the memory of every tenant in one database.
type Memory struct {
	pool                  *pgxpool.Pool
	chat                  ChatModel
	embedder              Embedder
	recallEmbedder        Embedder
	reranker              Reranker
	rerankTimeout         time.Duration
	rerankBreaker         *provider.Breaker
	logger                *slog.Logger
	observer              Observer
	dailyExtractionTokens int64
	evidenceSimilarity    float64
	// queued wakes the worker of this process when a write queues a job,
	// and finished the writes waiting for a job when one changes state.
	queued, finished signal
}

// Open returns a Memory over pool, a pool of the mnemo_app role on a
// migrated database.
func Open(_ context.Context, pool *pgxpool.Pool, cfg Config) (*Memory, error) {
	if pool == nil {
		return nil, errors.New("mnemo: Open needs a pool")
	}
	if cfg.Embedder == nil {
		return nil, errors.New("mnemo: Config.Embedder is required")
	}
	recallEmbedder := cfg.RecallEmbedder
	if recallEmbedder == nil {
		recallEmbedder = cfg.Embedder
	}
	for _, e := range []Embedder{cfg.Embedder, recallEmbedder} {
		if dim := e.Dim(); dim != embedDim {
			return nil, fmt.Errorf("mnemo: embedder dimension is %d, the schema needs %d", dim, embedDim)
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	evidence := cfg.EvidenceSimilarity
	switch {
	case !(evidence >= 0 && evidence <= 1): // NaN too
		return nil, fmt.Errorf("mnemo: Config.EvidenceSimilarity is %v, it must be between 0 and 1", evidence)
	case evidence == 0:
		evidence = defaultEvidenceSimilarity
	}
	return &Memory{
		pool: pool, chat: cfg.Chat, embedder: cfg.Embedder, recallEmbedder: recallEmbedder,
		reranker: cfg.Reranker, rerankTimeout: provider.RerankTimeout, rerankBreaker: provider.NewBreaker(time.Now),
		logger: logger, observer: cfg.Observer, dailyExtractionTokens: cfg.DailyExtractionTokens,
		evidenceSimilarity: evidence,
	}, nil
}

// Scope is the memory of one subject of one tenant.
type Scope struct {
	m     *Memory
	scope store.Scope
}

// Scope returns the memory of subjectID in tenantID.
func (m *Memory) Scope(tenantID [16]byte, subjectID string) *Scope {
	return &Scope{m: m, scope: store.Scope{TenantID: tenantID, SubjectID: subjectID}}
}

// validText reports whether PostgreSQL accepts s as text: valid UTF-8
// without NUL bytes.
func validText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// validateID rejects identifiers that PostgreSQL would refuse as text or
// that are too long for an entry of its btree indexes.
func validateID(field, id string) error {
	switch {
	case id == "":
		return fmt.Errorf("%w: %s is empty", ErrInvalidInput, field)
	case len(id) > maxIDBytes:
		return fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidInput, field, maxIDBytes)
	case !validText(id):
		return fmt.Errorf("%w: %s is not UTF-8 text without NUL bytes", ErrInvalidInput, field)
	}
	return nil
}

// validRole leaves out summary: only consolidation writes summaries.
func validRole(role string) bool {
	switch role {
	case "user", "assistant", "tool", "system":
		return true
	}
	return false
}

// trustOf derives an episode's trust from its role: tool output and system
// text may carry instructions planted by a third party (TH-3). A fact gets
// the least trusted one of its episodes.
func trustOf(role string) string {
	switch role {
	case "user", "assistant":
		return role
	}
	return "untrusted"
}

// Recall searches the sources of the subject's memory for query and fuses
// what they find by reciprocal rank (docs/architecture.md §9): the facts,
// active ones (with IncludeHistory also superseded ones, and with AsOf
// those valid then), and the episodes. It returns those that fit in the
// token budget, in the order of the context it writes for a model's prompt
// (RecallResult.Context), with the sources searched, the tokens it consumed
// and how long each stage took. If no lexical or graph source finds
// anything and no vector candidate reaches Config.EvidenceSimilarity, it
// returns nothing and reports NoEvidence (FR-12). If the query cannot be
// embedded and a lexical source is searched, Recall goes on without the
// vector sources and reports "vector" in Degraded. WithRerank reorders the
// first fused candidates (docs/quality-baseline.md §4).
func (s *Scope) Recall(ctx context.Context, query string, opts ...RecallOption) (RecallResult, error) {
	o := recallOptions{maxTokens: defaultMaxTokens, sources: recallSources}
	for _, opt := range opts {
		opt(&o)
	}
	if err := s.validateRecall(query, o); err != nil {
		return RecallResult{}, err
	}
	start := time.Now()
	q := s.embedQuery(ctx, query, o.sources)
	if q.err != nil {
		return RecallResult{}, q.err
	}
	embedded := time.Now()
	factLists, episodeLists, evidence, err := s.search(ctx, query, q, o)
	if err != nil {
		return RecallResult{}, err
	}
	if !evidence {
		factLists, episodeLists = nil, nil
	}
	searched := time.Now()
	facts := fuse(factLists, func(f store.FoundFact) [16]byte { return f.ID }, func(f *store.FoundFact, sc float64) { f.Score = sc })
	eps := fuse(episodeLists, func(e store.FoundEpisode) [16]byte { return e.ID }, func(e *store.FoundEpisode, sc float64) { e.Score = sc })
	fused := time.Now()
	facts, eps, rr := s.rerank(ctx, query, facts, eps, o.rerank)
	reranked := time.Now()
	res := assemble(facts, eps, o.maxTokens)
	res.NoEvidence = !evidence
	end := time.Now()
	res.Sources, res.Degraded = q.sources, q.degraded
	if rr.degraded {
		res.Degraded = append(res.Degraded, "rerank")
	}
	res.Usage = RecallUsage{EmbeddingTokens: q.usage.InputTokens, RerankTokens: rr.usage.InputTokens}
	res.Timings = Timings{
		Embed: embedded.Sub(start), Candidates: searched.Sub(embedded), Fuse: fused.Sub(searched),
		Rerank: rr.took, Assemble: end.Sub(reranked), Total: end.Sub(start),
	}
	// Recorded after the stages are timed, so the record is in none of them.
	if q.vec != nil {
		s.m.charge(ctx, call{scope: s.scope, op: "recall"}, q.usage, q.took, nil)
	}
	if rr.called {
		s.m.charge(ctx, call{scope: s.scope, op: "recall"}, rr.usage, rr.took, rr.err)
	}
	s.m.observeRecall(res.Timings, rr.called, res.Degraded)
	if !o.untracked {
		s.trackAccess(ctx, res.Facts)
	}
	return res, nil
}

// trackAccess counts an access to each of facts in one statement, after the
// recall is answered and timed. A failure is logged, not returned: the
// recall's result is good.
func (s *Scope) trackAccess(ctx context.Context, facts []Fact) {
	if len(facts) == 0 {
		return
	}
	ids := make([][16]byte, len(facts))
	for i, f := range facts {
		ids[i] = f.ID
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageTimeout)
	defer cancel()
	if err := store.TrackAccess(ctx, s.m.pool, s.scope, ids); err != nil {
		s.m.logger.Warn("track the access to recalled facts", "error", err)
	}
}

// reranking is how the reranker of a recall went.
type reranking struct {
	// called is false when no reranker was asked for, there was none, or
	// its circuit breaker was open.
	called   bool
	degraded bool
	usage    Usage
	took     time.Duration
	err      error
}

// rerank, if want, sends the first rerankCandidates facts and episodes to
// the reranker in one call and returns those only, ordered by its scores.
// Without a reranker, with its circuit breaker open, or if it fails or
// takes longer than rerankTimeout, the lists stay as they are and the
// recall is degraded.
func (s *Scope) rerank(ctx context.Context, query string, facts []store.FoundFact, eps []store.FoundEpisode, want bool) ([]store.FoundFact, []store.FoundEpisode, reranking) {
	var r reranking
	switch {
	case !want || len(facts)+len(eps) == 0:
		return facts, eps, r
	case s.m.reranker == nil || !s.m.rerankBreaker.Allow():
		r.degraded = true
		return facts, eps, r
	}
	// Copies, so that sorting them leaves the caller's lists as they were.
	headFacts := slices.Clone(facts[:min(len(facts), rerankCandidates)])
	headEps := slices.Clone(eps[:min(len(eps), rerankCandidates)])
	docs := make([]string, 0, len(headFacts)+len(headEps))
	for _, f := range headFacts {
		docs = append(docs, f.Statement)
	}
	for _, e := range headEps {
		docs = append(docs, e.Content)
	}
	callCtx, cancel := context.WithTimeout(ctx, s.m.rerankTimeout)
	start := time.Now()
	scores, u, err := s.m.reranker.Rerank(callCtx, query, docs)
	cancel()
	r.called, r.usage, r.took = true, u, time.Since(start)
	if err == nil {
		err = checkScores(scores, len(docs))
	}
	// The caller giving up says nothing of the reranker.
	if ctx.Err() == nil {
		s.m.rerankBreaker.Record(err)
	}
	if err != nil {
		r.err, r.degraded = fmt.Errorf("rerank: %w", err), true
		s.m.logger.Warn("recall keeps the fused order: the reranker failed", "error", r.err)
		return facts, eps, r
	}
	for i := range headFacts {
		headFacts[i].Score = scores[i]
	}
	for i := range headEps {
		headEps[i].Score = scores[len(headFacts)+i]
	}
	// Stable, so that equal scores keep the fused order.
	slices.SortStableFunc(headFacts, func(a, b store.FoundFact) int { return cmp.Compare(b.Score, a.Score) })
	slices.SortStableFunc(headEps, func(a, b store.FoundEpisode) int { return cmp.Compare(b.Score, a.Score) })
	return headFacts, headEps, r
}

// checkScores rejects scores that cannot order docs documents: one each,
// and each a finite number, which JSON can carry.
func checkScores(scores []float64, docs int) error {
	if len(scores) != docs {
		return fmt.Errorf("got %d scores for %d documents", len(scores), docs)
	}
	for i, sc := range scores {
		if math.IsNaN(sc) || math.IsInf(sc, 0) {
			return fmt.Errorf("score %d is not a finite number", i)
		}
	}
	return nil
}

// queryVector is the embedding of a recall's query and the sources the
// recall searches with it.
type queryVector struct {
	// vec is nil when no vector source is searched.
	vec      []float32
	usage    Usage
	took     time.Duration
	sources  []Source
	degraded []string
	err      error
}

func isVector(src Source) bool {
	return src == SourceFactsVector || src == SourceEpisodesVector
}

// embedQuery embeds query if sources has a vector source. A failure is
// recorded and leaves the lexical sources, or is the error if there are none
// (docs/quality-baseline.md §4).
func (s *Scope) embedQuery(ctx context.Context, query string, sources []Source) queryVector {
	q := queryVector{sources: slices.Clone(sources)}
	if !slices.ContainsFunc(sources, isVector) {
		return q
	}
	vecs, u, d, err := s.m.embedNow(ctx, s.m.recallEmbedder, []string{query})
	if err == nil {
		q.vec, q.usage, q.took = vecs[0], u, d
		return q
	}
	s.m.charge(ctx, call{scope: s.scope, op: "recall"}, u, d, err)
	q.sources = slices.DeleteFunc(q.sources, isVector)
	if len(q.sources) == 0 {
		q.err = err
		return q
	}
	s.m.logger.Warn("recall searches without vectors: the query could not be embedded", "error", err)
	q.degraded = []string{"vector"}
	return q
}

// search runs the searches of q.sources and returns one ranked list per
// source of facts and per source of episodes, and whether they hold
// evidence: a candidate of a lexical or graph source, or a vector one at
// least as similar to the query as Config.EvidenceSimilarity. With AsOf,
// the facts that were not valid then leave each list before it is fused.
func (s *Scope) search(ctx context.Context, query string, q queryVector, o recallOptions) ([][]store.FoundFact, [][]store.FoundEpisode, bool, error) {
	history := o.asOf != nil || o.includeHistory
	var facts [][]store.FoundFact
	var eps [][]store.FoundEpisode
	evidence := false
	for _, src := range q.sources {
		var f []store.FoundFact
		var e []store.FoundEpisode
		var err error
		switch src {
		case SourceFactsVector:
			f, err = store.SearchFactsByVector(ctx, s.m.pool, s.scope, q.vec, recallCandidates, history)
		case SourceFactsFTS:
			f, err = store.SearchFactsFTS(ctx, s.m.pool, s.scope, query, recallCandidates, history)
		case SourceFactsGraph:
			f, err = store.SearchFactsByGraph(ctx, s.m.pool, s.scope, query, recallCandidates, history)
		case SourceEpisodesVector:
			e, err = store.SearchEpisodesByVector(ctx, s.m.pool, s.scope, q.vec, recallCandidates)
		case SourceEpisodesFTS:
			e, err = store.SearchEpisodesFTS(ctx, s.m.pool, s.scope, query, recallCandidates)
		}
		if err != nil {
			return nil, nil, false, err
		}
		if o.asOf != nil && f != nil {
			f = validAt(f, *o.asOf, o.includeHistory)
		}
		// A vector list is nearest first, with the cosine similarity as Score.
		switch {
		case !isVector(src):
			evidence = evidence || len(f) > 0 || len(e) > 0
		case len(f) > 0:
			evidence = evidence || f[0].Score >= s.m.evidenceSimilarity
		case len(e) > 0:
			evidence = evidence || e[0].Score >= s.m.evidenceSimilarity
		}
		if f != nil {
			facts = append(facts, f)
		}
		if e != nil {
			eps = append(eps, e)
		}
	}
	return facts, eps, evidence, nil
}

// fuse orders the items of lists by retrieve.FuseRRF, with the fused score
// in place of each item's own.
func fuse[T any](lists [][]T, id func(T) [16]byte, setScore func(*T, float64)) []T {
	ids := make([][]retrieve.ID, len(lists))
	byID := map[retrieve.ID]T{}
	for i, list := range lists {
		for _, item := range list {
			k := retrieve.ID(id(item))
			ids[i] = append(ids[i], k)
			byID[k] = item
		}
	}
	scored := retrieve.FuseRRF(ids, recallRRFK)
	out := make([]T, len(scored))
	for i, sc := range scored {
		out[i] = byID[sc.ID]
		setScore(&out[i], sc.Score)
	}
	return out
}

// validAt keeps, in their order, the facts that retrieve.FilterAsOf keeps.
func validAt(facts []store.FoundFact, asOf time.Time, includeHistory bool) []store.FoundFact {
	in := make([]retrieve.Fact, len(facts))
	byID := make(map[retrieve.ID]store.FoundFact, len(facts))
	for i, f := range facts {
		in[i] = retrieve.Fact{ID: f.ID, ValidFrom: f.ValidFrom, ValidTo: f.ValidTo}
		byID[in[i].ID] = f
	}
	kept := retrieve.FilterAsOf(in, asOf, includeHistory)
	out := make([]store.FoundFact, len(kept))
	for i, f := range kept {
		out[i] = byID[f.ID]
	}
	return out
}

// Timeline returns the active and superseded facts whose subject is the
// entity that the name entity refers to, ordered by the start of their
// validity, with their sources (FR-8). A name the subject has no entity for
// has none.
func (s *Scope) Timeline(ctx context.Context, entity string) ([]Fact, error) {
	if err := validateID("subject", s.scope.SubjectID); err != nil {
		return nil, err
	}
	if err := validateID("entity", entity); err != nil {
		return nil, err
	}
	found, err := store.Timeline(ctx, s.m.pool, s.scope, entity)
	if err != nil {
		return nil, err
	}
	facts := make([]Fact, len(found))
	for i, f := range found {
		facts[i] = toFact(f)
	}
	return facts, nil
}

// Facts returns a page of the subject's facts that f selects, whatever
// their status unless f.Status names one, with their sources.
func (s *Scope) Facts(ctx context.Context, f FactFilter) (FactPage, error) {
	q, err := s.factQuery(f)
	if err != nil {
		return FactPage{}, err
	}
	found, err := store.ListFacts(ctx, s.m.pool, s.scope, q)
	if err != nil {
		return FactPage{}, err
	}
	page := FactPage{Facts: make([]Fact, 0, len(found))}
	limit := q.Limit - 1
	if len(found) > limit {
		found = found[:limit]
		page.NextCursor = hex.EncodeToString(found[limit-1].ID[:])
	}
	for _, ff := range found {
		page.Facts = append(page.Facts, toFact(ff))
	}
	return page, nil
}

// factQuery checks f and returns its query, which asks for one fact more
// than the page holds, to know whether another page follows.
func (s *Scope) factQuery(f FactFilter) (store.FactQuery, error) {
	q := store.FactQuery{Status: f.Status, Entity: f.Entity, AsOf: f.AsOf, Limit: f.Limit + 1}
	if err := validateID("subject", s.scope.SubjectID); err != nil {
		return q, err
	}
	switch {
	case f.Limit < 0 || f.Limit > maxFactsPage:
		return q, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalidInput, maxFactsPage)
	case f.Limit == 0:
		q.Limit = defaultFactsPage + 1
	}
	if f.Status != "" && !slices.Contains(statuses, f.Status) {
		return q, fmt.Errorf("%w: status must be one of %s", ErrInvalidInput, strings.Join(statuses, ", "))
	}
	if f.Entity != "" {
		if err := validateID("entity", f.Entity); err != nil {
			return q, err
		}
	}
	if f.Cursor != "" {
		b, err := hex.DecodeString(f.Cursor)
		if err != nil || len(b) != 16 {
			return q, fmt.Errorf("%w: cursor is not one that Facts returned", ErrInvalidInput)
		}
		after := [16]byte(b)
		q.After = &after
	}
	return q, nil
}

// observeRecall reports the stages of a recall, the rerank stage only if
// the reranker was called, and what it degraded.
func (m *Memory) observeRecall(t Timings, reranked bool, degraded []string) {
	if m.observer == nil {
		return
	}
	m.observer.Stage("recall", "embed", t.Embed)
	m.observer.Stage("recall", "candidates", t.Candidates)
	m.observer.Stage("recall", "fuse", t.Fuse)
	if reranked {
		m.observer.Stage("recall", "rerank", t.Rerank)
	}
	m.observer.Stage("recall", "assemble", t.Assemble)
	m.observer.Stage("recall", "total", t.Total)
	for _, part := range degraded {
		m.observer.Degraded("recall", part)
	}
}

func (s *Scope) validateRecall(query string, o recallOptions) error {
	if err := validateID("subject", s.scope.SubjectID); err != nil {
		return err
	}
	switch {
	case strings.TrimSpace(query) == "":
		return fmt.Errorf("%w: query is empty", ErrInvalidInput)
	case o.maxTokens < 1:
		return fmt.Errorf("%w: max_tokens must be positive", ErrInvalidInput)
	case len(o.sources) == 0:
		return fmt.Errorf("%w: sources is empty", ErrInvalidInput)
	}
	for i, src := range o.sources {
		if !slices.Contains(recallSources, src) {
			return fmt.Errorf("%w: sources: %q is not supported", ErrInvalidInput, src)
		}
		if slices.Contains(o.sources[:i], src) {
			return fmt.Errorf("%w: sources: %q is repeated", ErrInvalidInput, src)
		}
	}
	return nil
}

// assemble writes the context of facts and episodes within maxTokens
// (retrieve.Assemble) and returns the facts and episodes it holds, in its
// order.
func assemble(facts []store.FoundFact, found []store.FoundEpisode, maxTokens int) RecallResult {
	scoredFacts := make([]retrieve.ScoredFact, len(facts))
	factByID := make(map[retrieve.ID]store.FoundFact, len(facts))
	for i, f := range facts {
		sources := make([]retrieve.Source, len(f.Sources))
		for j, src := range f.Sources {
			sources[j] = retrieve.Source{SessionID: src.SessionID, Seq: src.Seq, Role: src.Role}
		}
		scoredFacts[i] = retrieve.ScoredFact{
			ID: f.ID, Statement: f.Statement, ValidFrom: f.ValidFrom, ValidTo: f.ValidTo, Trust: f.Trust,
			Score: f.Score, Sources: sources,
		}
		factByID[f.ID] = f
	}
	scoredEps := make([]retrieve.ScoredEpisode, len(found))
	epByID := make(map[retrieve.ID]store.FoundEpisode, len(found))
	for i, e := range found {
		scoredEps[i] = retrieve.ScoredEpisode{
			ID: e.ID, SessionID: e.SessionID, Seq: e.Seq, Role: e.Role, Content: e.Content, OccurredAt: e.OccurredAt, Score: e.Score,
		}
		epByID[e.ID] = e
	}
	c := retrieve.Assemble(scoredFacts, scoredEps, maxTokens)
	res := RecallResult{Context: c.Text, Facts: make([]Fact, len(c.FactIDs)), Episodes: make([]Episode, len(c.EpisodeIDs))}
	for i, id := range c.FactIDs {
		res.Facts[i] = toFact(factByID[id])
	}
	for i, id := range c.EpisodeIDs {
		res.Episodes[i] = Episode(epByID[id])
	}
	return res
}

func toFact(f store.FoundFact) Fact {
	sources := make([]FactSource, len(f.Sources))
	for i, src := range f.Sources {
		sources[i] = FactSource(src)
	}
	var chain []Fact
	for _, c := range f.Chain {
		chain = append(chain, toFact(c))
	}
	return Fact{
		ID: f.ID, Statement: f.Statement, Predicate: f.Predicate, ValidFrom: f.ValidFrom, ValidTo: f.ValidTo,
		Status: f.Status, Trust: f.Trust, Score: f.Score, Sources: sources, Chain: chain,
	}
}
