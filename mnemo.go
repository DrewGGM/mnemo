// Package mnemo is long-term memory for LLM agents, stored in PostgreSQL:
// it keeps every message of a subject as an episode, extracts the facts the
// messages state, and recalls the facts and episodes closest to a query.
package mnemo

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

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
// with another role or content.
var ErrEpisodeConflict = store.ErrEpisodeConflict

// Config holds the models Memory uses.
type Config struct {
	// Chat extracts facts. Without it the memory keeps episodes only.
	Chat ChatModel
	// Embedder embeds episodes, facts and queries. Required; its Dim must
	// be 1024.
	Embedder Embedder
	// Logger records what a caller does not see: the failed attempts of
	// jobs, the writes stored without embeddings, the model calls whose
	// usage could not be stored and the daily cleanup. Nil discards it.
	Logger *slog.Logger
	// Observer, if not nil, receives the model calls, the stages of recall
	// and the jobs' attempts, for metrics.
	Observer Observer
	// DailyExtractionTokens caps the tokens that the extraction of one
	// tenant consumes in a UTC day (TH-12). Past it, writes are stored and
	// their extraction waits for the next day. Zero or less is no cap.
	DailyExtractionTokens int64
}

// Memory stores and recalls the memory of every tenant in one database.
type Memory struct {
	pool                  *pgxpool.Pool
	chat                  ChatModel
	embedder              Embedder
	logger                *slog.Logger
	observer              Observer
	dailyExtractionTokens int64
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
	if dim := cfg.Embedder.Dim(); dim != embedDim {
		return nil, fmt.Errorf("mnemo: embedder dimension is %d, the schema needs %d", dim, embedDim)
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Memory{
		pool: pool, chat: cfg.Chat, embedder: cfg.Embedder, logger: logger,
		observer: cfg.Observer, dailyExtractionTokens: cfg.DailyExtractionTokens,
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

// Recall returns the subject's active facts (with IncludeHistory also the
// superseded ones, and with AsOf those valid then) and its episodes, each ordered by cosine similarity to query, most
// similar first, up to the token budget, with the tokens it consumed and how
// long each stage took.
func (s *Scope) Recall(ctx context.Context, query string, opts ...RecallOption) (RecallResult, error) {
	o := recallOptions{maxTokens: defaultMaxTokens}
	for _, opt := range opts {
		opt(&o)
	}
	if err := s.validateRecall(query, o); err != nil {
		return RecallResult{}, err
	}
	c := call{scope: s.scope, op: "recall"}
	start := time.Now()
	vecs, u, d, err := s.m.embedNow(ctx, []string{query})
	if err != nil {
		s.m.charge(ctx, c, u, d, err)
		return RecallResult{}, err
	}
	embedded := time.Now()
	facts, eps, err := s.candidates(ctx, vecs[0], o)
	if err != nil {
		return RecallResult{}, err
	}
	searched := time.Now()
	res := withinBudget(facts, eps, o.maxTokens)
	end := time.Now()
	res.Usage = RecallUsage{EmbeddingTokens: u.InputTokens}
	res.Timings = Timings{Embed: embedded.Sub(start), Candidates: searched.Sub(embedded), Assemble: end.Sub(searched), Total: end.Sub(start)}
	// Recorded after the stages are timed, so the record is in none of them.
	s.m.charge(ctx, c, u, d, nil)
	s.m.observeRecall(res.Timings)
	return res, nil
}

// candidates searches the sources of o for the facts and episodes closest to
// vec.
func (s *Scope) candidates(ctx context.Context, vec []float32, o recallOptions) ([]store.FoundFact, []store.FoundEpisode, error) {
	var facts []store.FoundFact
	var eps []store.FoundEpisode
	var err error
	if o.searches(SourceFactsVector) {
		history := o.asOf != nil || o.includeHistory
		if facts, err = store.SearchFactsByVector(ctx, s.m.pool, s.scope, vec, recallCandidates, history); err != nil {
			return nil, nil, err
		}
		if o.asOf != nil {
			facts = validAt(facts, *o.asOf, o.includeHistory)
		}
	}
	if o.searches(SourceEpisodesVector) {
		if eps, err = store.SearchEpisodesByVector(ctx, s.m.pool, s.scope, vec, recallCandidates); err != nil {
			return nil, nil, err
		}
	}
	return facts, eps, nil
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

func (m *Memory) observeRecall(t Timings) {
	if m.observer == nil {
		return
	}
	m.observer.Stage("recall", "embed", t.Embed)
	m.observer.Stage("recall", "candidates", t.Candidates)
	m.observer.Stage("recall", "assemble", t.Assemble)
	m.observer.Stage("recall", "total", t.Total)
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
	case o.sourcesSet && len(o.sources) == 0:
		return fmt.Errorf("%w: sources is empty", ErrInvalidInput)
	}
	for _, src := range o.sources {
		if src != SourceFactsVector && src != SourceEpisodesVector {
			return fmt.Errorf("%w: sources: %q is not supported", ErrInvalidInput, src)
		}
	}
	return nil
}

func (o recallOptions) searches(src Source) bool {
	return !o.sourcesSet || slices.Contains(o.sources, src)
}

// withinBudget keeps facts and then episodes, in order, while their
// estimated tokens fit in maxTokens.
func withinBudget(facts []store.FoundFact, found []store.FoundEpisode, maxTokens int) RecallResult {
	res := RecallResult{Facts: make([]Fact, 0, len(facts)), Episodes: make([]Episode, 0, len(found))}
	used := 0
	for _, f := range facts {
		if used += estimateTokens(f.Statement); used > maxTokens {
			return res
		}
		res.Facts = append(res.Facts, toFact(f))
	}
	for _, f := range found {
		if used += estimateTokens(f.Content); used > maxTokens {
			return res
		}
		res.Episodes = append(res.Episodes, Episode(f))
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

// estimateTokens counts characters / 4, rounded up (AD-4).
func estimateTokens(text string) int {
	return (utf8.RuneCountInString(text) + 3) / 4
}
